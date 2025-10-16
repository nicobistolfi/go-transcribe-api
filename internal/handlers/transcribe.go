package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/transcribe"
	"github.com/aws/aws-sdk-go-v2/service/transcribe/types"
)

const (
	maxPollAttempts   = 120              // Max polling attempts (10 minutes with 5s intervals)
	pollInterval      = 5 * time.Second  // Polling interval
	transcribeTimeout = 10 * time.Minute // Max timeout for transcription
)

// TranscriptSegment represents a segment of transcribed text with timestamp
type TranscriptSegment struct {
	StartTime  float64 `json:"start_time,omitempty"`
	EndTime    float64 `json:"end_time,omitempty"`
	Text       string  `json:"text"`
	Confidence float64 `json:"confidence,omitempty"`
}

// TranscriptionResult represents the result for a single file
type TranscriptionResult struct {
	Filename      string              `json:"filename"`
	JobName       string              `json:"job_name"`
	Status        string              `json:"status"`
	Transcript    string              `json:"transcript,omitempty"`
	Segments      []TranscriptSegment `json:"segments,omitempty"`
	LanguageCode  string              `json:"language_code,omitempty"`
	Duration      float64             `json:"duration_seconds,omitempty"`
	OutputFileURL string              `json:"output_file_url,omitempty"`
	Success       bool                `json:"success"`
	Error         string              `json:"error,omitempty"`
}

// TranscribeResponse represents the API response
type TranscribeResponse struct {
	Result  TranscriptionResult `json:"result"`
	Success bool                `json:"success"`
}

// ErrorResponse represents an error response
type ErrorResponse struct {
	Error   string `json:"error"`
	Success bool   `json:"success"`
}

// S3EventInfo contains S3 event details
type S3EventInfo struct {
	BucketName string
	ObjectKey  string
	Region     string
}

// TranscribeHandler handles transcription from S3 events
func TranscribeHandler(ctx context.Context, s3Event S3EventInfo) (TranscriptionResult, error) {
	slog.Info("Transcription request started",
		"bucket", s3Event.BucketName,
		"object_key", s3Event.ObjectKey,
		"region", s3Event.Region)

	// Create AWS clients
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		slog.Error("Failed to load AWS config", "error", err)
		return TranscriptionResult{Success: false, Error: err.Error()}, err
	}

	transcribeClient := transcribe.NewFromConfig(cfg)
	s3Client := s3.NewFromConfig(cfg)

	// Get output bucket from environment
	outputBucket := os.Getenv("OUTPUT_BUCKET")
	if outputBucket == "" {
		err := fmt.Errorf("OUTPUT_BUCKET environment variable not set")
		slog.Error("Configuration error", "error", err)
		return TranscriptionResult{Success: false, Error: err.Error()}, err
	}

	// Determine media format from file extension
	mediaFormat, err := getMediaFormat(s3Event.ObjectKey)
	if err != nil {
		slog.Error("Unsupported file format", "error", err, "object_key", s3Event.ObjectKey)
		return TranscriptionResult{
			Filename: s3Event.ObjectKey,
			Success:  false,
			Error:    err.Error(),
		}, err
	}

	// Generate unique job name
	jobName := generateJobName(s3Event.ObjectKey)

	// Start transcription job
	_, err = startTranscriptionJob(ctx, transcribeClient, jobName, s3Event.BucketName, s3Event.ObjectKey, mediaFormat, outputBucket)
	if err != nil {
		slog.Error("Failed to start transcription job", "error", err)
		return TranscriptionResult{
			Filename: s3Event.ObjectKey,
			JobName:  jobName,
			Success:  false,
			Error:    err.Error(),
		}, err
	}

	// Poll for job completion
	transcriptionResult, err := pollTranscriptionJob(ctx, transcribeClient, jobName)
	if err != nil {
		slog.Error("Failed to complete transcription", "error", err, "job_name", jobName)
		return TranscriptionResult{
			Filename: s3Event.ObjectKey,
			JobName:  jobName,
			Success:  false,
			Error:    err.Error(),
		}, err
	}

	transcriptionResult.Filename = s3Event.ObjectKey

	// Download and parse transcription results
	if transcriptionResult.Status == "COMPLETED" {
		transcript, err := downloadTranscript(ctx, transcriptionResult.OutputFileURL)
		if err != nil {
			slog.Warn("Failed to download transcript", "error", err, "job_name", jobName)
		} else {
			transcriptionResult.Transcript = transcript
		}

		// Save result to output bucket
		if err := saveTranscriptionResult(ctx, s3Client, outputBucket, s3Event.ObjectKey, transcriptionResult); err != nil {
			slog.Warn("Failed to save transcription to output bucket", "error", err)
		}
	}

	slog.Info("Transcription completed",
		"job_name", jobName,
		"status", transcriptionResult.Status,
		"filename", s3Event.ObjectKey)

	return transcriptionResult, nil
}

// getMediaFormat determines the media format from file extension
func getMediaFormat(filename string) (types.MediaFormat, error) {
	ext := strings.ToLower(filename[strings.LastIndex(filename, ".")+1:])

	switch ext {
	case "mp3":
		return types.MediaFormatMp3, nil
	case "mp4":
		return types.MediaFormatMp4, nil
	case "wav":
		return types.MediaFormatWav, nil
	case "flac":
		return types.MediaFormatFlac, nil
	case "ogg":
		return types.MediaFormatOgg, nil
	case "amr":
		return types.MediaFormatAmr, nil
	case "webm":
		return types.MediaFormatWebm, nil
	default:
		return "", fmt.Errorf("unsupported file format: %s", ext)
	}
}

// generateJobName creates a unique job name from object key and timestamp
func generateJobName(objectKey string) string {
	// Remove extension and replace invalid characters
	name := strings.TrimSuffix(objectKey, getFileExt(objectKey))
	name = strings.ReplaceAll(name, "/", "-")
	name = strings.ReplaceAll(name, " ", "_")
	name = strings.ReplaceAll(name, ".", "_")

	// Add timestamp to ensure uniqueness
	timestamp := time.Now().Unix()
	return fmt.Sprintf("transcribe-%s-%d", name, timestamp)
}

// startTranscriptionJob starts an AWS Transcribe job
func startTranscriptionJob(ctx context.Context, client *transcribe.Client, jobName, bucket, key string, mediaFormat types.MediaFormat, outputBucket string) (*TranscriptionResult, error) {
	mediaURI := fmt.Sprintf("s3://%s/%s", bucket, key)

	input := &transcribe.StartTranscriptionJobInput{
		TranscriptionJobName: aws.String(jobName),
		Media: &types.Media{
			MediaFileUri: aws.String(mediaURI),
		},
		MediaFormat:          mediaFormat,
		LanguageCode:         types.LanguageCodeEnUs, // Auto-detect or configure as needed
		OutputBucketName:     aws.String(outputBucket),
		OutputKey:            aws.String(fmt.Sprintf("transcripts/%s.json", jobName)),
		IdentifyLanguage:     aws.Bool(false), // Set to true for auto language detection
		IdentifyMultipleLanguages: aws.Bool(false),
	}

	slog.Info("Starting transcription job",
		"job_name", jobName,
		"media_uri", mediaURI,
		"format", mediaFormat)

	_, err := client.StartTranscriptionJob(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("failed to start transcription job: %w", err)
	}

	return &TranscriptionResult{
		JobName: jobName,
		Status:  "IN_PROGRESS",
		Success: false,
	}, nil
}

// pollTranscriptionJob polls until transcription job completes or fails
func pollTranscriptionJob(ctx context.Context, client *transcribe.Client, jobName string) (TranscriptionResult, error) {
	for i := 0; i < maxPollAttempts; i++ {
		time.Sleep(pollInterval)

		output, err := client.GetTranscriptionJob(ctx, &transcribe.GetTranscriptionJobInput{
			TranscriptionJobName: aws.String(jobName),
		})
		if err != nil {
			return TranscriptionResult{}, fmt.Errorf("failed to get transcription job status: %w", err)
		}

		if output.TranscriptionJob == nil {
			return TranscriptionResult{}, fmt.Errorf("transcription job not found")
		}

		job := output.TranscriptionJob
		status := string(job.TranscriptionJobStatus)

		slog.Info("Transcription job status",
			"job_name", jobName,
			"status", status,
			"attempt", i+1)

		switch job.TranscriptionJobStatus {
		case types.TranscriptionJobStatusCompleted:
			result := TranscriptionResult{
				JobName:      jobName,
				Status:       "COMPLETED",
				Success:      true,
				LanguageCode: string(job.LanguageCode),
			}

			if job.Transcript != nil && job.Transcript.TranscriptFileUri != nil {
				result.OutputFileURL = *job.Transcript.TranscriptFileUri
			}

			return result, nil

		case types.TranscriptionJobStatusFailed:
			failureReason := ""
			if job.FailureReason != nil {
				failureReason = *job.FailureReason
			}
			return TranscriptionResult{
				JobName: jobName,
				Status:  "FAILED",
				Success: false,
				Error:   failureReason,
			}, fmt.Errorf("transcription job failed: %s", failureReason)

		case types.TranscriptionJobStatusInProgress:
			continue

		default:
			slog.Warn("Unknown transcription job status", "status", status)
			continue
		}
	}

	return TranscriptionResult{
		JobName: jobName,
		Status:  "TIMEOUT",
		Success: false,
		Error:   "transcription job timed out",
	}, fmt.Errorf("transcription job timed out after %d attempts", maxPollAttempts)
}

// downloadTranscript downloads and extracts text from transcript URL
func downloadTranscript(ctx context.Context, transcriptURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", transcriptURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to download transcript: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download transcript, status: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read transcript body: %w", err)
	}

	// Parse AWS Transcribe JSON output
	var transcriptData struct {
		Results struct {
			Transcripts []struct {
				Transcript string `json:"transcript"`
			} `json:"transcripts"`
		} `json:"results"`
	}

	if err := json.Unmarshal(body, &transcriptData); err != nil {
		return "", fmt.Errorf("failed to parse transcript JSON: %w", err)
	}

	if len(transcriptData.Results.Transcripts) > 0 {
		transcript := transcriptData.Results.Transcripts[0].Transcript
		slog.Info("Downloaded transcript",
			"url", transcriptURL,
			"transcript_length", len(transcript))
		return transcript, nil
	}

	return "", fmt.Errorf("no transcript found in response")
}

// saveTranscriptionResult saves the transcription result to S3 output bucket
func saveTranscriptionResult(ctx context.Context, s3Client *s3.Client, outputBucket, originalKey string, result TranscriptionResult) error {
	baseFilename := strings.TrimSuffix(originalKey, getFileExt(originalKey))

	// Save JSON result
	jsonKey := fmt.Sprintf("results/%s.json", baseFilename)
	jsonData, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal result: %w", err)
	}

	_, err = s3Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket:      aws.String(outputBucket),
		Key:         aws.String(jsonKey),
		Body:        strings.NewReader(string(jsonData)),
		ContentType: aws.String("application/json"),
	})
	if err != nil {
		return fmt.Errorf("failed to upload JSON to S3: %w", err)
	}

	slog.Info("Saved transcription result to S3",
		"bucket", outputBucket,
		"key", jsonKey)

	// Save transcript text only if it's not empty
	if result.Transcript != "" {
		textKey := fmt.Sprintf("transcripts/%s.txt", baseFilename)
		_, err = s3Client.PutObject(ctx, &s3.PutObjectInput{
			Bucket:      aws.String(outputBucket),
			Key:         aws.String(textKey),
			Body:        strings.NewReader(result.Transcript),
			ContentType: aws.String("text/plain"),
		})
		if err != nil {
			return fmt.Errorf("failed to upload transcript text to S3: %w", err)
		}

		slog.Info("Saved transcript text to S3",
			"bucket", outputBucket,
			"key", textKey,
			"transcript_length", len(result.Transcript))
	} else {
		slog.Warn("Transcript is empty, skipping text file save",
			"bucket", outputBucket,
			"filename", baseFilename)
	}

	return nil
}

// respondWithError sends an error response
func respondWithError(w http.ResponseWriter, statusCode int, message string) {
	response := ErrorResponse{
		Error:   message,
		Success: false,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	if err := json.NewEncoder(w).Encode(response); err != nil {
		slog.Error("Failed to encode error response", "error", err)
	}
}

// Helper for filepath.Ext equivalent
func getFileExt(path string) string {
	for i := len(path) - 1; i >= 0 && path[i] != '/'; i-- {
		if path[i] == '.' {
			return path[i:]
		}
	}
	return ""
}
