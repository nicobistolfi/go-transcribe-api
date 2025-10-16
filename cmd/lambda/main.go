package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/nicobistolfi/go-transcribe-api/internal/handlers"
	"github.com/nicobistolfi/go-transcribe-api/internal/logging"
	_ "github.com/nicobistolfi/go-transcribe-api/internal/models"
)

// @title						Go Lambda API
// @version					1.0
// @description				A serverless API built with AWS Lambda and Go
// @host						localhost:8080
// @BasePath					/
// @securityDefinitions.apikey	ApiKeyAuth
// @in							header
// @name						X-API-Key

// handleRequest handles both HTTP API Gateway requests and S3 events
func handleRequest(ctx context.Context, event interface{}) (interface{}, error) {
	// Try to unmarshal as S3 event first
	eventBytes, err := json.Marshal(event)
	if err == nil {
		var s3Event events.S3Event
		if err := json.Unmarshal(eventBytes, &s3Event); err == nil && len(s3Event.Records) > 0 {
			// Handle S3 event
			return handleS3Event(ctx, s3Event)
		}
	}

	// Try to handle as API Gateway request
	var apiRequest events.APIGatewayV2HTTPRequest
	if err := json.Unmarshal(eventBytes, &apiRequest); err == nil && apiRequest.RequestContext.HTTP.Method != "" {
		return handleAPIRequest(ctx, apiRequest)
	}

	slog.Error("Unknown event type", "event", event)
	return events.APIGatewayV2HTTPResponse{
		StatusCode: http.StatusBadRequest,
		Body:       `{"error":"Unknown event type"}`,
		Headers: map[string]string{
			"Content-Type": "application/json",
		},
	}, nil
}

// handleS3Event processes S3 events for both transcription and webhook notifications
func handleS3Event(ctx context.Context, s3Event events.S3Event) (string, error) {
	// Get bucket names from environment
	inputBucket := os.Getenv("INPUT_BUCKET")
	outputBucket := os.Getenv("OUTPUT_BUCKET")

	// Create AWS config and S3 client for webhook handler
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		slog.Error("Failed to load AWS config", "error", err)
		return "", fmt.Errorf("failed to load AWS config: %w", err)
	}
	s3Client := s3.NewFromConfig(cfg)

	for _, record := range s3Event.Records {
		bucketName := record.S3.Bucket.Name
		objectKey, err := url.QueryUnescape(record.S3.Object.Key)
		if err != nil {
			slog.Error("Failed to decode object key", "error", err, "raw_key", record.S3.Object.Key)
			objectKey = record.S3.Object.Key
		}

		slog.Info("Processing S3 event",
			"event_name", record.EventName,
			"bucket", bucketName,
			"object_key", objectKey,
			"region", record.AWSRegion)

		// Route based on bucket type
		if bucketName == inputBucket {
			// Input bucket: Process transcription
			s3Info := handlers.S3EventInfo{
				BucketName: bucketName,
				ObjectKey:  objectKey,
				Region:     record.AWSRegion,
			}

			result, err := handlers.TranscribeHandler(ctx, s3Info)
			if err != nil {
				slog.Error("Transcription failed", "error", err, "bucket", bucketName, "key", objectKey)
				return fmt.Sprintf("Failed to process %s: %v", objectKey, err), err
			}

			slog.Info("Transcription completed",
				"job_name", result.JobName,
				"status", result.Status,
				"success", result.Success)

		} else if bucketName == outputBucket {
			// Output bucket: Send webhook notification if it's an AWS Transcribe output
			if strings.HasPrefix(objectKey, "transcripts/transcribe-") && strings.HasSuffix(objectKey, ".json") {
				webhookEvent := handlers.S3WebhookEvent{
					BucketName: bucketName,
					ObjectKey:  objectKey,
					Region:     record.AWSRegion,
				}

				if err := handlers.WebhookHandler(ctx, webhookEvent, s3Client); err != nil {
					slog.Error("Webhook notification failed", "error", err, "bucket", bucketName, "key", objectKey)
					// Don't return error - webhook failure shouldn't fail the event processing
				} else {
					slog.Info("Webhook notification sent successfully",
						"bucket", bucketName,
						"key", objectKey)
				}
			} else {
				slog.Debug("Skipping non-transcribe output file",
					"bucket", bucketName,
					"key", objectKey)
			}
		} else {
			slog.Warn("Event from unknown bucket",
				"bucket", bucketName,
				"expected_input", inputBucket,
				"expected_output", outputBucket)
		}
	}

	return "S3 event(s) processed successfully", nil
}

//	@Summary		Health check endpoint
//	@Description	Check if the API is running
//	@Tags			health
//	@Accept			json
//	@Produce		json
//	@Success		200	{object}	handlers.HealthResponse
//	@Router			/health [get]

// handleAPIRequest handles API Gateway HTTP requests
func handleAPIRequest(ctx context.Context, request events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	slog.Info("Lambda API request received",
		"method", request.RequestContext.HTTP.Method,
		"path", request.RawPath,
		"source_ip", request.RequestContext.HTTP.SourceIP,
		"user_agent", request.RequestContext.HTTP.UserAgent)

	// Handle health endpoint
	if request.RawPath == "/health" {
		slog.Info("Processing health check request")
		response := handlers.HealthResponse{
			Status: "ok",
		}

		body, err := json.Marshal(response)
		if err != nil {
			slog.Error("Failed to marshal health response", "error", err)
			return events.APIGatewayV2HTTPResponse{
				StatusCode: http.StatusInternalServerError,
				Body:       `{"error":"Internal server error"}`,
				Headers: map[string]string{
					"Content-Type": "application/json",
				},
			}, nil
		}

		slog.Info("Health check completed successfully")
		return events.APIGatewayV2HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       string(body),
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
		}, nil
	}

	// For other endpoints, check authentication first
	apiKey, exists := request.Headers["x-api-key"]
	if !exists {
		slog.Warn("Missing API key in request",
			"path", request.RawPath,
			"source_ip", request.RequestContext.HTTP.SourceIP)
		return events.APIGatewayV2HTTPResponse{
			StatusCode: http.StatusUnauthorized,
			Body:       `{"error":"Missing API key"}`,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
		}, nil
	}

	// Validate API key
	expectedAPIKey := os.Getenv("API_KEY")
	if expectedAPIKey == "" {
		slog.Error("API key not configured in environment")
		return events.APIGatewayV2HTTPResponse{
			StatusCode: http.StatusUnauthorized,
			Body:       `{"error":"API key not configured"}`,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
		}, nil
	}

	if apiKey != expectedAPIKey {
		slog.Warn("Invalid API key provided",
			"path", request.RawPath,
			"source_ip", request.RequestContext.HTTP.SourceIP)
		return events.APIGatewayV2HTTPResponse{
			StatusCode: http.StatusUnauthorized,
			Body:       `{"error":"Invalid API key"}`,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
		}, nil
	}

	// Handle transcribe status endpoint (optional - for checking job status)
	if request.RawPath == "/transcribe/status" && request.RequestContext.HTTP.Method == "GET" {
		slog.Info("Processing transcribe status request")
		return events.APIGatewayV2HTTPResponse{
			StatusCode: http.StatusOK,
			Body:       `{"message":"Use S3 upload to trigger transcription"}`,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
		}, nil
	}

	// Handle other routes here in the future
	slog.Warn("Route not found",
		"path", request.RawPath,
		"method", request.RequestContext.HTTP.Method,
		"source_ip", request.RequestContext.HTTP.SourceIP)

	return events.APIGatewayV2HTTPResponse{
		StatusCode: http.StatusNotFound,
		Body:       `{"error":"Not found"}`,
		Headers: map[string]string{
			"Content-Type": "application/json",
		},
	}, nil
}


func main() {
	// Initialize structured logging for Lambda
	logging.InitLogger()

	slog.Info("Lambda function starting")
	lambda.Start(handleRequest)
}
