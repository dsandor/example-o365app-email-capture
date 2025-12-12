package main

import (
	"context"
	"encoding/json"
	"os"
	"time"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/feature/dynamodb/attributevalue"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"go.uber.org/zap"

	"email-archive/pkg/graph"
	"email-archive/pkg/logger"
)

var (
	dynamoClient       *dynamodb.Client
	secretsClient      *secretsmanager.Client
	subscriptionsTable string
	azureSecretArn     string
	webhookURLEnv      string
	log                *zap.Logger
	graphClient        *graph.Client
)

type CreateSubscriptionRequest struct {
	UserEmail  string `json:"userEmail"`
	WebhookURL string `json:"webhookUrl"`
}

type SubscriptionRecord struct {
	SubscriptionID     string `json:"subscriptionId" dynamodbav:"subscriptionId"`
	UserEmail          string `json:"userEmail" dynamodbav:"userEmail"`
	UserID             string `json:"userId" dynamodbav:"userId"`
	Resource           string `json:"resource" dynamodbav:"resource"`
	WebhookURL         string `json:"webhookUrl" dynamodbav:"webhookUrl"`
	ExpirationDateTime string `json:"expirationDateTime" dynamodbav:"expirationDateTime"`
	CreatedAt          string `json:"createdAt" dynamodbav:"createdAt"`
	TTL                int64  `json:"ttl" dynamodbav:"ttl"`
}

type ListSubscriptionsResponse struct {
	Subscriptions []SubscriptionRecord `json:"subscriptions"`
}

func init() {
	log = logger.Log

	subscriptionsTable = os.Getenv("SUBSCRIPTIONS_TABLE")
	azureSecretArn = os.Getenv("AZURE_CREDENTIALS_SECRET")
	webhookURLEnv = os.Getenv("WEBHOOK_URL")

	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		log.Fatal("failed to load AWS config", zap.Error(err))
	}

	dynamoClient = dynamodb.NewFromConfig(cfg)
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

func handler(ctx context.Context, request events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	defer logger.Sync()

	log.Info("inbound request",
		zap.String("http_method", request.HTTPMethod),
		zap.String("path", request.Path),
		zap.Any("path_params", request.PathParameters),
		zap.Any("query_params", request.QueryStringParameters),
		zap.Any("headers", request.Headers),
		zap.String("body", request.Body),
		zap.String("request_id", request.RequestContext.RequestID),
	)

	var response events.APIGatewayProxyResponse

	switch request.HTTPMethod {
	case "POST":
		response = handleCreateSubscription(ctx, request)
	case "GET":
		response = handleListSubscriptions(ctx, request)
	case "DELETE":
		response = handleDeleteSubscription(ctx, request)
	default:
		response = events.APIGatewayProxyResponse{
			StatusCode: 405,
			Headers:    map[string]string{"Content-Type": "application/json"},
			Body:       `{"error": "method not allowed"}`,
		}
	}

	log.Info("outbound response",
		zap.Int("status_code", response.StatusCode),
		zap.String("body", response.Body),
	)

	return response, nil
}

func handleCreateSubscription(ctx context.Context, request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	var req CreateSubscriptionRequest
	if err := json.Unmarshal([]byte(request.Body), &req); err != nil {
		log.Error("failed to parse request body", zap.Error(err))
		return errorResponse(400, "invalid request body")
	}

	if req.UserEmail == "" {
		return errorResponse(400, "userEmail is required")
	}

	if req.WebhookURL == "" {
		return errorResponse(400, "webhookUrl is required")
	}

	log.Info("creating subscription for user",
		zap.String("user_email", req.UserEmail),
		zap.String("webhook_url", req.WebhookURL),
	)

	client, err := getGraphClient(ctx)
	if err != nil {
		log.Error("failed to get graph client", zap.Error(err))
		return errorResponse(500, "failed to initialize graph client")
	}

	// Get user ID from email
	user, err := client.GetUserByEmail(ctx, req.UserEmail)
	if err != nil {
		log.Error("failed to get user", zap.Error(err), zap.String("email", req.UserEmail))
		return errorResponse(404, "user not found")
	}

	log.Info("found user",
		zap.String("user_id", user.ID),
		zap.String("display_name", user.DisplayName),
		zap.String("mail", user.Mail),
	)

	// Create subscription - max expiration is 4230 minutes (about 3 days)
	expirationTime := time.Now().Add(4230 * time.Minute)

	sub := &graph.Subscription{
		ChangeType:         "created",
		NotificationURL:    req.WebhookURL,
		Resource:           "/users/" + user.ID + "/messages",
		ExpirationDateTime: expirationTime,
	}

	log.Info("creating Graph subscription",
		zap.String("notification_url", sub.NotificationURL),
		zap.String("resource", sub.Resource),
		zap.Time("expiration", sub.ExpirationDateTime),
	)

	createdSub, err := client.CreateSubscription(ctx, sub)
	if err != nil {
		log.Error("failed to create subscription", zap.Error(err))
		return errorResponse(500, "failed to create subscription: "+err.Error())
	}

	log.Info("subscription created in Graph",
		zap.String("subscription_id", createdSub.ID),
		zap.Time("expiration", createdSub.ExpirationDateTime),
	)

	// Save to DynamoDB
	record := SubscriptionRecord{
		SubscriptionID:     createdSub.ID,
		UserEmail:          req.UserEmail,
		UserID:             user.ID,
		Resource:           createdSub.Resource,
		WebhookURL:         req.WebhookURL,
		ExpirationDateTime: createdSub.ExpirationDateTime.Format(time.RFC3339),
		CreatedAt:          time.Now().Format(time.RFC3339),
		TTL:                createdSub.ExpirationDateTime.Add(24 * time.Hour).Unix(),
	}

	av, err := attributevalue.MarshalMap(record)
	if err != nil {
		log.Error("failed to marshal subscription record", zap.Error(err))
		return errorResponse(500, "failed to save subscription")
	}

	log.Info("saving subscription to DynamoDB",
		zap.String("table", subscriptionsTable),
		zap.Any("record", record),
	)

	_, err = dynamoClient.PutItem(ctx, &dynamodb.PutItemInput{
		TableName: &subscriptionsTable,
		Item:      av,
	})
	if err != nil {
		log.Error("failed to save subscription to DynamoDB", zap.Error(err))
		return errorResponse(500, "failed to save subscription")
	}

	log.Info("subscription saved to DynamoDB",
		zap.String("subscription_id", record.SubscriptionID),
	)

	body, _ := json.Marshal(record)
	return events.APIGatewayProxyResponse{
		StatusCode: 201,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       string(body),
	}
}

func handleListSubscriptions(ctx context.Context, request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	log.Info("listing subscriptions",
		zap.String("table", subscriptionsTable),
	)

	result, err := dynamoClient.Scan(ctx, &dynamodb.ScanInput{
		TableName: &subscriptionsTable,
	})
	if err != nil {
		log.Error("failed to scan subscriptions", zap.Error(err))
		return errorResponse(500, "failed to list subscriptions")
	}

	var subscriptions []SubscriptionRecord
	if err := attributevalue.UnmarshalListOfMaps(result.Items, &subscriptions); err != nil {
		log.Error("failed to unmarshal subscriptions", zap.Error(err))
		return errorResponse(500, "failed to parse subscriptions")
	}

	log.Info("subscriptions retrieved",
		zap.Int("count", len(subscriptions)),
	)

	response := ListSubscriptionsResponse{Subscriptions: subscriptions}
	body, _ := json.Marshal(response)

	return events.APIGatewayProxyResponse{
		StatusCode: 200,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       string(body),
	}
}

func handleDeleteSubscription(ctx context.Context, request events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	subscriptionID := request.PathParameters["subscriptionId"]
	if subscriptionID == "" {
		return errorResponse(400, "subscriptionId is required")
	}

	log.Info("deleting subscription",
		zap.String("subscription_id", subscriptionID),
	)

	client, err := getGraphClient(ctx)
	if err != nil {
		log.Error("failed to get graph client", zap.Error(err))
		return errorResponse(500, "failed to initialize graph client")
	}

	// Delete from Graph
	if err := client.DeleteSubscription(ctx, subscriptionID); err != nil {
		log.Warn("failed to delete subscription from Graph (may already be deleted)",
			zap.Error(err),
			zap.String("subscription_id", subscriptionID),
		)
	} else {
		log.Info("subscription deleted from Graph",
			zap.String("subscription_id", subscriptionID),
		)
	}

	// Delete from DynamoDB
	log.Info("deleting subscription from DynamoDB",
		zap.String("table", subscriptionsTable),
		zap.String("subscription_id", subscriptionID),
	)

	_, err = dynamoClient.DeleteItem(ctx, &dynamodb.DeleteItemInput{
		TableName: &subscriptionsTable,
		Key: map[string]types.AttributeValue{
			"subscriptionId": &types.AttributeValueMemberS{Value: subscriptionID},
		},
	})
	if err != nil {
		log.Error("failed to delete subscription from DynamoDB", zap.Error(err))
		return errorResponse(500, "failed to delete subscription")
	}

	log.Info("subscription deleted from DynamoDB",
		zap.String("subscription_id", subscriptionID),
	)

	return events.APIGatewayProxyResponse{
		StatusCode: 204,
		Headers:    map[string]string{"Content-Type": "application/json"},
	}
}

func handleRenewal(ctx context.Context) error {
	log.Info("starting subscription renewal check")

	// Scan for subscriptions expiring in the next 2 hours
	result, err := dynamoClient.Scan(ctx, &dynamodb.ScanInput{
		TableName: &subscriptionsTable,
	})
	if err != nil {
		log.Error("failed to scan subscriptions for renewal", zap.Error(err))
		return err
	}

	var subscriptions []SubscriptionRecord
	if err := attributevalue.UnmarshalListOfMaps(result.Items, &subscriptions); err != nil {
		log.Error("failed to unmarshal subscriptions", zap.Error(err))
		return err
	}

	client, err := getGraphClient(ctx)
	if err != nil {
		log.Error("failed to get graph client for renewal", zap.Error(err))
		return err
	}

	renewalThreshold := time.Now().Add(2 * time.Hour)

	for _, sub := range subscriptions {
		expiration, err := time.Parse(time.RFC3339, sub.ExpirationDateTime)
		if err != nil {
			log.Error("failed to parse expiration time",
				zap.Error(err),
				zap.String("subscription_id", sub.SubscriptionID),
			)
			continue
		}

		if expiration.Before(renewalThreshold) {
			log.Info("renewing subscription",
				zap.String("subscription_id", sub.SubscriptionID),
				zap.Time("current_expiration", expiration),
			)

			newExpiration := time.Now().Add(4230 * time.Minute)
			renewed, err := client.RenewSubscription(ctx, sub.SubscriptionID, newExpiration)
			if err != nil {
				log.Error("failed to renew subscription",
					zap.Error(err),
					zap.String("subscription_id", sub.SubscriptionID),
				)
				continue
			}

			// Update DynamoDB
			_, err = dynamoClient.UpdateItem(ctx, &dynamodb.UpdateItemInput{
				TableName: &subscriptionsTable,
				Key: map[string]types.AttributeValue{
					"subscriptionId": &types.AttributeValueMemberS{Value: sub.SubscriptionID},
				},
				UpdateExpression: aws.String("SET expirationDateTime = :exp, #ttl = :ttl"),
				ExpressionAttributeNames: map[string]string{
					"#ttl": "ttl",
				},
				ExpressionAttributeValues: map[string]types.AttributeValue{
					":exp": &types.AttributeValueMemberS{Value: renewed.ExpirationDateTime.Format(time.RFC3339)},
					":ttl": &types.AttributeValueMemberN{Value: string(renewed.ExpirationDateTime.Add(24 * time.Hour).Unix())},
				},
			})
			if err != nil {
				log.Error("failed to update subscription in DynamoDB",
					zap.Error(err),
					zap.String("subscription_id", sub.SubscriptionID),
				)
				continue
			}

			log.Info("subscription renewed successfully",
				zap.String("subscription_id", sub.SubscriptionID),
				zap.Time("new_expiration", renewed.ExpirationDateTime),
			)
		}
	}

	log.Info("subscription renewal check complete")
	return nil
}

func errorResponse(statusCode int, message string) events.APIGatewayProxyResponse {
	body, _ := json.Marshal(map[string]string{"error": message})
	return events.APIGatewayProxyResponse{
		StatusCode: statusCode,
		Headers:    map[string]string{"Content-Type": "application/json"},
		Body:       string(body),
	}
}

func main() {
	lambda.Start(func(ctx context.Context, event json.RawMessage) (interface{}, error) {
		defer logger.Sync()

		// Check if this is a scheduled event (for renewal)
		var scheduleEvent events.CloudWatchEvent
		if err := json.Unmarshal(event, &scheduleEvent); err == nil && scheduleEvent.Source == "aws.events" {
			log.Info("received scheduled event for subscription renewal")
			return nil, handleRenewal(ctx)
		}

		// Otherwise, treat as API Gateway event
		var apiEvent events.APIGatewayProxyRequest
		if err := json.Unmarshal(event, &apiEvent); err != nil {
			log.Error("failed to unmarshal event", zap.Error(err), zap.String("event", string(event)))
			return nil, err
		}

		return handler(ctx, apiEvent)
	})
}
