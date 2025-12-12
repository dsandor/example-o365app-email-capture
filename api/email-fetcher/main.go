package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"go.uber.org/zap"

	"email-archive/pkg/graph"
	"email-archive/pkg/logger"
)

var (
	secretsClient  *secretsmanager.Client
	azureSecretArn string
	log            *zap.Logger
	graphClient    *graph.Client
)

type QueueMessage struct {
	SubscriptionID string `json:"subscriptionId"`
	Resource       string `json:"resource"`
	ChangeType     string `json:"changeType"`
	MessageID      string `json:"messageId"`
	TenantID       string `json:"tenantId"`
}

func init() {
	log = logger.Log

	azureSecretArn = os.Getenv("AZURE_CREDENTIALS_SECRET")

	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatal("failed to load AWS config", zap.Error(err))
	}

	secretsClient = secretsmanager.NewFromConfig(cfg)
}

func getGraphClient(ctx context.Context) (*graph.Client, error) {
	if graphClient != nil {
		return graphClient, nil
	}

	log.Info("fetching Azure credentials from Secrets Manager",
		zap.String("secret_arn", azureSecretArn),
	)

	result, err := secretsClient.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{
		SecretId: &azureSecretArn,
	})
	if err != nil {
		return nil, err
	}

	var creds graph.Credentials
	if err := json.Unmarshal([]byte(*result.SecretString), &creds); err != nil {
		return nil, err
	}

	log.Info("Azure credentials loaded",
		zap.String("tenant_id", creds.TenantID),
		zap.String("client_id", creds.ClientID),
	)

	graphClient = graph.NewClient(&creds, log)
	return graphClient, nil
}

func handler(ctx context.Context, sqsEvent events.SQSEvent) error {
	defer logger.Sync()

	log.Info("received SQS event",
		zap.Int("record_count", len(sqsEvent.Records)),
	)

	client, err := getGraphClient(ctx)
	if err != nil {
		log.Error("failed to get graph client", zap.Error(err))
		return err
	}

	for _, record := range sqsEvent.Records {
		log.Info("processing SQS record",
			zap.String("message_id", record.MessageId),
			zap.String("body", record.Body),
			zap.Any("attributes", record.Attributes),
			zap.Any("message_attributes", record.MessageAttributes),
		)

		var msg QueueMessage
		if err := json.Unmarshal([]byte(record.Body), &msg); err != nil {
			log.Error("failed to parse queue message",
				zap.Error(err),
				zap.String("body", record.Body),
			)
			continue
		}

		log.Info("parsed queue message",
			zap.String("subscription_id", msg.SubscriptionID),
			zap.String("resource", msg.Resource),
			zap.String("change_type", msg.ChangeType),
			zap.String("message_id", msg.MessageID),
			zap.String("tenant_id", msg.TenantID),
		)

		// Extract user ID from resource path
		// Resource format: /users/{user-id}/messages
		userID := extractUserID(msg.Resource)
		if userID == "" {
			log.Error("failed to extract user ID from resource",
				zap.String("resource", msg.Resource),
			)
			continue
		}

		log.Info("fetching email from Graph API",
			zap.String("user_id", userID),
			zap.String("message_id", msg.MessageID),
		)

		// Fetch the email
		message, err := client.GetMessage(ctx, userID, msg.MessageID)
		if err != nil {
			log.Error("failed to fetch email",
				zap.Error(err),
				zap.String("user_id", userID),
				zap.String("message_id", msg.MessageID),
			)
			continue
		}

		// Log the full email details (this is where you would send to archive API)
		log.Info("EMAIL_RECEIVED",
			zap.String("email_id", message.ID),
			zap.String("internet_message_id", message.InternetMessageId),
			zap.String("conversation_id", message.ConversationId),
			zap.Time("received_date_time", message.ReceivedDateTime),
			zap.Time("sent_date_time", message.SentDateTime),
			zap.String("subject", message.Subject),
			zap.String("from_name", message.From.EmailAddress.Name),
			zap.String("from_address", message.From.EmailAddress.Address),
			zap.Any("to_recipients", formatRecipients(message.ToRecipients)),
			zap.Any("cc_recipients", formatRecipients(message.CcRecipients)),
			zap.Any("bcc_recipients", formatRecipients(message.BccRecipients)),
			zap.String("body_preview", message.BodyPreview),
			zap.String("body_content_type", message.Body.ContentType),
			zap.Int("body_content_length", len(message.Body.Content)),
			zap.Bool("has_attachments", message.HasAttachments),
			zap.Int("header_count", len(message.InternetMessageHeaders)),
		)

		// Log headers separately for visibility
		if len(message.InternetMessageHeaders) > 0 {
			headers := make(map[string]string)
			for _, h := range message.InternetMessageHeaders {
				headers[h.Name] = h.Value
			}
			log.Info("EMAIL_HEADERS",
				zap.String("email_id", message.ID),
				zap.Any("headers", headers),
			)
		}

		// Log the full body content
		log.Info("EMAIL_BODY",
			zap.String("email_id", message.ID),
			zap.String("content_type", message.Body.ContentType),
			zap.String("content", message.Body.Content),
		)

		log.Info("email processed successfully",
			zap.String("email_id", message.ID),
			zap.String("subject", message.Subject),
		)
	}

	return nil
}

func extractUserID(resource string) string {
	// Resource format: /users/{user-id}/messages or Users/{user-id}/Messages/{message-id}
	parts := strings.Split(resource, "/")
	for i, part := range parts {
		if strings.EqualFold(part, "users") && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

func formatRecipients(recipients []graph.EmailRecipient) []map[string]string {
	result := make([]map[string]string, len(recipients))
	for i, r := range recipients {
		result[i] = map[string]string{
			"name":    r.EmailAddress.Name,
			"address": r.EmailAddress.Address,
		}
	}
	return result
}

func main() {
	lambda.Start(handler)
}
