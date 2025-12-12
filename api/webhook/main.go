package main

import (
	"context"
	"encoding/json"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/sqs"
	"go.uber.org/zap"

	"email-archive/pkg/logger"
)

var (
	sqsClient         *sqs.Client
	secretsClient     *secretsmanager.Client
	sqsQueueURL       string
	azureSecretArn    string
	clientStateSecret string
	log               *zap.Logger
)

type AzureCredentials struct {
	TenantID     string `json:"tenant_id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	ClientState  string `json:"client_state"`
}

type GraphNotification struct {
	Value []NotificationItem `json:"value"`
}

type NotificationItem struct {
	SubscriptionID             string       `json:"subscriptionId"`
	SubscriptionExpirationDateTime string   `json:"subscriptionExpirationDateTime"`
	ChangeType                 string       `json:"changeType"`
	Resource                   string       `json:"resource"`
	ResourceData               ResourceData `json:"resourceData"`
	ClientState                string       `json:"clientState"`
	TenantID                   string       `json:"tenantId"`
}

type ResourceData struct {
	ODataType string `json:"@odata.type"`
	ODataID   string `json:"@odata.id"`
	ODataEtag string `json:"@odata.etag"`
	ID        string `json:"id"`
}

type QueueMessage struct {
	SubscriptionID string `json:"subscriptionId"`
	Resource       string `json:"resource"`
	ChangeType     string `json:"changeType"`
	MessageID      string `json:"messageId"`
	TenantID       string `json:"tenantId"`
}

func init() {
	log = logger.Log

	sqsQueueURL = os.Getenv("SQS_QUEUE_URL")
	azureSecretArn = os.Getenv("AZURE_CREDENTIALS_SECRET")

	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatal("failed to load AWS config", zap.Error(err))
	}

	sqsClient = sqs.NewFromConfig(cfg)
	secretsClient = secretsmanager.NewFromConfig(cfg)

	// Fetch client_state from Secrets Manager at startup
	if azureSecretArn != "" {
		log.Info("fetching Azure credentials from Secrets Manager",
			zap.String("secret_arn", azureSecretArn),
		)

		result, err := secretsClient.GetSecretValue(context.Background(), &secretsmanager.GetSecretValueInput{
			SecretId: &azureSecretArn,
		})
		if err != nil {
			log.Fatal("failed to fetch Azure credentials from Secrets Manager", zap.Error(err))
		}

		var creds AzureCredentials
		if err := json.Unmarshal([]byte(*result.SecretString), &creds); err != nil {
			log.Fatal("failed to parse Azure credentials", zap.Error(err))
		}

		clientStateSecret = creds.ClientState
		log.Info("client_state loaded from Secrets Manager")
	}
}

func handler(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	defer logger.Sync()

	// Log inbound request
	log.Info("inbound webhook request",
		zap.String("http_method", request.HTTPMethod),
		zap.String("path", request.Path),
		zap.Any("query_params", request.QueryStringParameters),
		zap.Any("headers", request.Headers),
		zap.String("body", request.Body),
		zap.String("request_id", request.RequestContext.RequestID),
	)

	// Handle subscription validation
	if validationToken, ok := request.QueryStringParameters["validationToken"]; ok {
		log.Info("subscription validation request",
			zap.String("validation_token", validationToken),
		)

		response := events.APIGatewayProxyResponse{
			StatusCode: 200,
			Headers: map[string]string{
				"Content-Type": "text/plain",
			},
			Body: validationToken,
		}

		log.Info("outbound validation response",
			zap.Int("status_code", response.StatusCode),
			zap.String("body", response.Body),
		)

		return response, nil
	}

	// Parse notification
	var notification GraphNotification
	if err := json.Unmarshal([]byte(request.Body), &notification); err != nil {
		log.Error("failed to parse notification",
			zap.Error(err),
			zap.String("body", request.Body),
		)

		response := events.APIGatewayProxyResponse{
			StatusCode: 400,
			Headers: map[string]string{
				"Content-Type": "application/json",
			},
			Body: `{"error": "invalid request body"}`,
		}

		log.Info("outbound error response",
			zap.Int("status_code", response.StatusCode),
			zap.String("body", response.Body),
		)

		return response, nil
	}

	// Process each notification
	for _, item := range notification.Value {
		log.Info("processing notification item",
			zap.String("subscription_id", item.SubscriptionID),
			zap.String("change_type", item.ChangeType),
			zap.String("resource", item.Resource),
			zap.String("message_id", item.ResourceData.ID),
			zap.String("tenant_id", item.TenantID),
			zap.String("client_state", item.ClientState),
		)

		// Validate client state if configured
		if clientStateSecret != "" && item.ClientState != clientStateSecret {
			log.Warn("client state mismatch",
				zap.String("expected", clientStateSecret),
				zap.String("received", item.ClientState),
			)
			continue
		}

		// Create queue message
		queueMsg := QueueMessage{
			SubscriptionID: item.SubscriptionID,
			Resource:       item.Resource,
			ChangeType:     item.ChangeType,
			MessageID:      item.ResourceData.ID,
			TenantID:       item.TenantID,
		}

		msgBody, err := json.Marshal(queueMsg)
		if err != nil {
			log.Error("failed to marshal queue message",
				zap.Error(err),
			)
			continue
		}

		// Send to SQS
		log.Info("sending message to SQS",
			zap.String("queue_url", sqsQueueURL),
			zap.String("message_body", string(msgBody)),
		)

		_, err = sqsClient.SendMessage(ctx, &sqs.SendMessageInput{
			QueueUrl:    &sqsQueueURL,
			MessageBody: stringPtr(string(msgBody)),
		})

		if err != nil {
			log.Error("failed to send message to SQS",
				zap.Error(err),
				zap.String("message_body", string(msgBody)),
			)
			continue
		}

		log.Info("message sent to SQS successfully",
			zap.String("message_id", item.ResourceData.ID),
		)
	}

	response := events.APIGatewayProxyResponse{
		StatusCode: 202,
		Headers: map[string]string{
			"Content-Type": "application/json",
		},
		Body: `{"status": "accepted"}`,
	}

	log.Info("outbound success response",
		zap.Int("status_code", response.StatusCode),
		zap.String("body", response.Body),
	)

	return response, nil
}

func stringPtr(s string) *string {
	return &s
}

func main() {
	lambda.Start(handler)
}
