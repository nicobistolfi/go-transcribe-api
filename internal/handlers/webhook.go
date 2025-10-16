package handlers

import (
	"bytes"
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
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// WebhookPayload represents the payload sent to the webhook endpoint
type WebhookPayload struct {
	Event            EventMetadata   `json:"event"`
	TranscribeOutput json.RawMessage `json:"transcribe_output"`
	ProcessedResult  json.RawMessage `json:"processed_result"`
}

// EventMetadata contains S3 event information
type EventMetadata struct {
	Bucket    string `json:"bucket"`
	Key       string `json:"key"`
	Timestamp string `json:"timestamp"`
	Region    string `json:"region"`
}

// S3WebhookEvent represents the S3 event information needed for webhook
type S3WebhookEvent struct {
	BucketName string
	ObjectKey  string
	Region     string
}

// WebhookHandler handles S3 events from the output bucket and sends webhook notifications
func WebhookHandler(ctx context.Context, s3Event S3WebhookEvent, s3Client *s3.Client) error {
	slog.Info("Webhook handler triggered",
		"bucket", s3Event.BucketName,
		"key", s3Event.ObjectKey,
		"region", s3Event.Region)

	// Check if webhook URL is configured
	webhookURL := os.Getenv("WEBHOOK_URL")
	if webhookURL == "" {
		slog.Info("WEBHOOK_URL not configured, skipping webhook notification",
			"bucket", s3Event.BucketName,
			"key", s3Event.ObjectKey)
		return nil
	}

	// Verify this is an AWS Transcribe output file (contains "transcripts/transcribe-" and ends with ".json")
	if !strings.Contains(s3Event.ObjectKey, "transcripts/transcribe-") || !strings.HasSuffix(s3Event.ObjectKey, ".json") {
		slog.Info("File filtered out, not a transcribe output file, skipping webhook",
			"bucket", s3Event.BucketName,
			"key", s3Event.ObjectKey,
			"has_transcripts_prefix", strings.Contains(s3Event.ObjectKey, "transcripts/transcribe-"),
			"has_json_suffix", strings.HasSuffix(s3Event.ObjectKey, ".json"))
		return nil
	}

	// Download AWS Transcribe JSON output
	transcribeOutput, err := downloadS3Object(ctx, s3Client, s3Event.BucketName, s3Event.ObjectKey)
	if err != nil {
		return fmt.Errorf("failed to download transcribe output: %w", err)
	}

	// Extract the original filename from the job name to find the processed result
	// AWS Transcribe output key format: transcribe-{jobname}.json
	// We need to find the corresponding results/{original-filename}.json
	processedKey, err := findProcessedResultKey(s3Event.ObjectKey)
	if err != nil {
		slog.Warn("Could not determine processed result key", "error", err, "transcribe_key", s3Event.ObjectKey)
	}

	var processedResult []byte
	if processedKey != "" {
		// Download processed result from results/ folder
		processedResult, err = downloadS3Object(ctx, s3Client, s3Event.BucketName, processedKey)
		if err != nil {
			slog.Warn("Failed to download processed result", "error", err, "key", processedKey)
			processedResult = []byte("{}")
		}
	} else {
		processedResult = []byte("{}")
	}

	// Construct webhook payload
	payload := WebhookPayload{
		Event: EventMetadata{
			Bucket:    s3Event.BucketName,
			Key:       s3Event.ObjectKey,
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Region:    s3Event.Region,
		},
		TranscribeOutput: json.RawMessage(transcribeOutput),
		ProcessedResult:  json.RawMessage(processedResult),
	}

	// Send webhook notification
	if err := sendWebhook(ctx, webhookURL, payload); err != nil {
		return fmt.Errorf("failed to send webhook: %w", err)
	}

	slog.Info("Webhook sent successfully",
		"webhook_url", webhookURL,
		"transcribe_key", s3Event.ObjectKey,
		"processed_key", processedKey)

	return nil
}

// downloadS3Object downloads an object from S3 and returns its content
func downloadS3Object(ctx context.Context, s3Client *s3.Client, bucket, key string) ([]byte, error) {
	result, err := s3Client.GetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(bucket),
		Key:    aws.String(key),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get object: %w", err)
	}
	defer result.Body.Close()

	data, err := io.ReadAll(result.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read object body: %w", err)
	}

	return data, nil
}

// findProcessedResultKey determines the results/ key from the transcribe output key
// Example: transcripts/transcribe-6__An_Introduction_to_RAG-1760587588.json -> results/6__An_Introduction_to_RAG.json
func findProcessedResultKey(transcribeKey string) (string, error) {
	// Remove "transcripts/transcribe-" prefix and ".json" suffix
	name := strings.TrimPrefix(transcribeKey, "transcripts/transcribe-")
	name = strings.TrimSuffix(name, ".json")

	// Remove timestamp suffix (usually last part after final dash followed by numbers)
	// Example: "6__An_Introduction_to_RAG-1760587588" -> "6__An_Introduction_to_RAG"
	parts := strings.Split(name, "-")
	if len(parts) > 1 {
		// Check if last part is a timestamp (all digits)
		lastPart := parts[len(parts)-1]
		isTimestamp := true
		for _, ch := range lastPart {
			if ch < '0' || ch > '9' {
				isTimestamp = false
				break
			}
		}
		if isTimestamp && len(lastPart) >= 10 {
			// Remove timestamp
			name = strings.Join(parts[:len(parts)-1], "-")
		}
	}

	return fmt.Sprintf("results/%s.json", name), nil
}

// sendWebhook sends the webhook payload to the configured URL
func sendWebhook(ctx context.Context, webhookURL string, payload WebhookPayload) error {
	jsonData, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("failed to marshal payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", webhookURL, bytes.NewReader(jsonData))
	if err != nil {
		return fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "go-transcribe-api/1.0")

	// Add API key for webhook authentication
	apiKey := os.Getenv("API_KEY")
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}

	client := &http.Client{
		Timeout: 30 * time.Second,
	}

	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("webhook returned non-2xx status: %d, body: %s", resp.StatusCode, string(body))
	}

	slog.Info("Webhook request completed",
		"status_code", resp.StatusCode,
		"url", webhookURL)

	return nil
}
