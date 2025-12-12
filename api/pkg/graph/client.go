package graph

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"go.uber.org/zap"
)

type Credentials struct {
	TenantID     string `json:"tenant_id"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	ClientState  string `json:"client_state"`
}

type Client struct {
	credentials *Credentials
	httpClient  *http.Client
	logger      *zap.Logger
	token       *accessToken
	tokenMu     sync.RWMutex
}

type accessToken struct {
	Token     string
	ExpiresAt time.Time
}

type tokenResponse struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	TokenType   string `json:"token_type"`
}

type Subscription struct {
	ID                 string    `json:"id,omitempty"`
	ChangeType         string    `json:"changeType"`
	NotificationURL    string    `json:"notificationUrl"`
	Resource           string    `json:"resource"`
	ExpirationDateTime time.Time `json:"expirationDateTime"`
	ClientState        string    `json:"clientState,omitempty"`
}

type Message struct {
	ID                      string                 `json:"id"`
	CreatedDateTime         time.Time              `json:"createdDateTime"`
	ReceivedDateTime        time.Time              `json:"receivedDateTime"`
	SentDateTime            time.Time              `json:"sentDateTime"`
	Subject                 string                 `json:"subject"`
	BodyPreview             string                 `json:"bodyPreview"`
	Body                    MessageBody            `json:"body"`
	From                    EmailRecipient         `json:"from"`
	ToRecipients            []EmailRecipient       `json:"toRecipients"`
	CcRecipients            []EmailRecipient       `json:"ccRecipients"`
	BccRecipients           []EmailRecipient       `json:"bccRecipients"`
	InternetMessageHeaders  []InternetMessageHeader `json:"internetMessageHeaders"`
	HasAttachments          bool                   `json:"hasAttachments"`
	InternetMessageId       string                 `json:"internetMessageId"`
	ConversationId          string                 `json:"conversationId"`
}

type MessageBody struct {
	ContentType string `json:"contentType"`
	Content     string `json:"content"`
}

type EmailRecipient struct {
	EmailAddress EmailAddress `json:"emailAddress"`
}

type EmailAddress struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

type InternetMessageHeader struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type User struct {
	ID                string `json:"id"`
	DisplayName       string `json:"displayName"`
	Mail              string `json:"mail"`
	UserPrincipalName string `json:"userPrincipalName"`
}

func NewClient(credentials *Credentials, logger *zap.Logger) *Client {
	return &Client{
		credentials: credentials,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		logger: logger,
	}
}

func (c *Client) getAccessToken(ctx context.Context) (string, error) {
	c.tokenMu.RLock()
	if c.token != nil && time.Now().Before(c.token.ExpiresAt) {
		token := c.token.Token
		c.tokenMu.RUnlock()
		return token, nil
	}
	c.tokenMu.RUnlock()

	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()

	// Double-check after acquiring write lock
	if c.token != nil && time.Now().Before(c.token.ExpiresAt) {
		return c.token.Token, nil
	}

	tokenURL := fmt.Sprintf("https://login.microsoftonline.com/%s/oauth2/v2.0/token", c.credentials.TenantID)

	data := url.Values{}
	data.Set("client_id", c.credentials.ClientID)
	data.Set("client_secret", c.credentials.ClientSecret)
	data.Set("scope", "https://graph.microsoft.com/.default")
	data.Set("grant_type", "client_credentials")

	c.logger.Debug("requesting access token",
		zap.String("token_url", tokenURL),
		zap.String("client_id", c.credentials.ClientID),
	)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewBufferString(data.Encode()))
	if err != nil {
		return "", fmt.Errorf("failed to create token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to request token: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		c.logger.Error("token request failed",
			zap.Int("status_code", resp.StatusCode),
			zap.String("response_body", string(body)),
		)
		return "", fmt.Errorf("token request failed with status %d: %s", resp.StatusCode, string(body))
	}

	var tokenResp tokenResponse
	if err := json.Unmarshal(body, &tokenResp); err != nil {
		return "", fmt.Errorf("failed to parse token response: %w", err)
	}

	c.token = &accessToken{
		Token:     tokenResp.AccessToken,
		ExpiresAt: time.Now().Add(time.Duration(tokenResp.ExpiresIn-60) * time.Second),
	}

	c.logger.Debug("access token acquired",
		zap.Time("expires_at", c.token.ExpiresAt),
	)

	return c.token.Token, nil
}

func (c *Client) doRequest(ctx context.Context, method, url string, body interface{}) ([]byte, int, error) {
	token, err := c.getAccessToken(ctx)
	if err != nil {
		return nil, 0, err
	}

	var reqBody io.Reader
	if body != nil {
		jsonBody, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("failed to marshal request body: %w", err)
		}
		reqBody = bytes.NewBuffer(jsonBody)

		c.logger.Debug("outbound request",
			zap.String("method", method),
			zap.String("url", url),
			zap.String("request_body", string(jsonBody)),
		)
	} else {
		c.logger.Debug("outbound request",
			zap.String("method", method),
			zap.String("url", url),
		)
	}

	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("failed to read response: %w", err)
	}

	c.logger.Debug("inbound response",
		zap.String("method", method),
		zap.String("url", url),
		zap.Int("status_code", resp.StatusCode),
		zap.String("response_body", string(respBody)),
	)

	return respBody, resp.StatusCode, nil
}

func (c *Client) CreateSubscription(ctx context.Context, sub *Subscription) (*Subscription, error) {
	url := "https://graph.microsoft.com/v1.0/subscriptions"

	if sub.ClientState == "" {
		sub.ClientState = c.credentials.ClientState
	}

	respBody, statusCode, err := c.doRequest(ctx, http.MethodPost, url, sub)
	if err != nil {
		return nil, err
	}

	if statusCode != http.StatusCreated {
		return nil, fmt.Errorf("failed to create subscription, status %d: %s", statusCode, string(respBody))
	}

	var createdSub Subscription
	if err := json.Unmarshal(respBody, &createdSub); err != nil {
		return nil, fmt.Errorf("failed to parse subscription response: %w", err)
	}

	return &createdSub, nil
}

func (c *Client) RenewSubscription(ctx context.Context, subscriptionID string, expirationDateTime time.Time) (*Subscription, error) {
	url := fmt.Sprintf("https://graph.microsoft.com/v1.0/subscriptions/%s", subscriptionID)

	body := map[string]interface{}{
		"expirationDateTime": expirationDateTime.Format(time.RFC3339),
	}

	respBody, statusCode, err := c.doRequest(ctx, http.MethodPatch, url, body)
	if err != nil {
		return nil, err
	}

	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to renew subscription, status %d: %s", statusCode, string(respBody))
	}

	var renewedSub Subscription
	if err := json.Unmarshal(respBody, &renewedSub); err != nil {
		return nil, fmt.Errorf("failed to parse subscription response: %w", err)
	}

	return &renewedSub, nil
}

func (c *Client) DeleteSubscription(ctx context.Context, subscriptionID string) error {
	url := fmt.Sprintf("https://graph.microsoft.com/v1.0/subscriptions/%s", subscriptionID)

	_, statusCode, err := c.doRequest(ctx, http.MethodDelete, url, nil)
	if err != nil {
		return err
	}

	if statusCode != http.StatusNoContent {
		return fmt.Errorf("failed to delete subscription, status %d", statusCode)
	}

	return nil
}

func (c *Client) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	url := fmt.Sprintf("https://graph.microsoft.com/v1.0/users/%s", email)

	respBody, statusCode, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get user, status %d: %s", statusCode, string(respBody))
	}

	var user User
	if err := json.Unmarshal(respBody, &user); err != nil {
		return nil, fmt.Errorf("failed to parse user response: %w", err)
	}

	return &user, nil
}

func (c *Client) GetMessage(ctx context.Context, userID, messageID string) (*Message, error) {
	// internetMessageHeaders must be requested via $select, not $expand
	url := fmt.Sprintf("https://graph.microsoft.com/v1.0/users/%s/messages/%s?$select=id,createdDateTime,receivedDateTime,sentDateTime,subject,bodyPreview,body,from,toRecipients,ccRecipients,bccRecipients,hasAttachments,internetMessageId,conversationId,internetMessageHeaders", userID, messageID)

	respBody, statusCode, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get message, status %d: %s", statusCode, string(respBody))
	}

	var message Message
	if err := json.Unmarshal(respBody, &message); err != nil {
		return nil, fmt.Errorf("failed to parse message response: %w", err)
	}

	return &message, nil
}

func (c *Client) GetMessageRaw(ctx context.Context, userID, messageID string) ([]byte, error) {
	url := fmt.Sprintf("https://graph.microsoft.com/v1.0/users/%s/messages/%s/$value", userID, messageID)

	respBody, statusCode, err := c.doRequest(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	if statusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to get raw message, status %d: %s", statusCode, string(respBody))
	}

	return respBody, nil
}
