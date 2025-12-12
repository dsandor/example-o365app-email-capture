# Microsoft Graph Webhook Solution for Email Archival

## Executive Summary

This document outlines a solution for automatically archiving emails as they arrive in Microsoft 365 mailboxes. The solution uses Microsoft Graph's change notifications (webhooks) to receive real-time alerts when new emails arrive, then fetches and archives the full email content to an external API.

**Why not an Outlook Add-in?**

Outlook Add-ins (Office.js) are event-driven and require user interaction. They cannot run in the background or process emails automatically without the user opening them. Microsoft Graph webhooks provide true automation without user intervention.

---

## Architecture Overview

This solution uses Microsoft Graph's change notifications (webhooks) to receive real-time alerts when new emails arrive in a mailbox, then fetches and archives the full email content.

### Sequence Diagram

```mermaid
sequenceDiagram
    participant User as User's Mailbox
    participant M365 as Microsoft 365
    participant Graph as Microsoft Graph API
    participant Webhook as Your Webhook Endpoint (API Gateway + Lambda)
    participant Archive as Archive API/Storage

    Note over Webhook,Graph: 1. Initial Setup (One-time)
    Webhook->>Graph: Create subscription (POST /subscriptions)
    Graph->>Webhook: Validation request (validationToken)
    Webhook->>Graph: Return validationToken (200 OK)
    Graph->>Webhook: Subscription confirmed

    Note over User,Archive: 2. Runtime Flow (Per Email)
    User->>M365: New email arrives
    M365->>Graph: Email created event
    Graph->>Webhook: POST notification (resourceId)
    Webhook->>Graph: GET /messages/{id} (fetch full email)
    Graph->>Webhook: Full email content + headers
    Webhook->>Archive: POST email to archive API
    Archive->>Webhook: 200 OK
    Webhook->>Graph: 202 Accepted
```

### Component Architecture

```mermaid
flowchart TB
    subgraph Microsoft365["Microsoft 365"]
        Mailbox["User Mailbox"]
        GraphAPI["Microsoft Graph API"]
    end

    subgraph Azure_AD["Azure AD"]
        AppReg["App Registration"]
        Permissions["API Permissions"]
    end

    subgraph AWS["AWS Infrastructure"]
        subgraph API["API Gateway"]
            WebhookEndpoint["/webhook POST"]
            SubscriptionEndpoint["/subscribe POST"]
        end

        subgraph Lambdas["Lambda Functions"]
            WebhookHandler["Webhook Handler"]
            SubscriptionManager["Subscription Manager"]
            EmailFetcher["Email Fetcher"]
        end

        subgraph Storage["Storage"]
            SQS["SQS Queue"]
            DynamoDB["DynamoDB\n(Subscriptions)"]
            S3["S3 Bucket\n(Email Archive)"]
        end

        EventBridge["EventBridge\n(Renewal Scheduler)"]
    end

    Mailbox -->|"new email"| GraphAPI
    GraphAPI -->|"notification"| WebhookEndpoint
    WebhookEndpoint --> WebhookHandler
    WebhookHandler -->|"queue message"| SQS
    SQS --> EmailFetcher
    EmailFetcher -->|"GET /messages/id"| GraphAPI
    EmailFetcher -->|"store email"| S3

    AppReg -->|"OAuth tokens"| Lambdas
    SubscriptionManager -->|"create/renew"| GraphAPI
    SubscriptionManager -->|"track"| DynamoDB
    EventBridge -->|"trigger renewal"| SubscriptionManager
```

---

## Key Components Explained

### 1. Azure AD App Registration

- **Purpose:** Authenticate your app with Microsoft Graph
- **Permissions needed:** `Mail.Read` (Application permission for daemon/background access)
- **Authentication:** Client credentials flow (no user sign-in required)

### 2. Webhook Endpoint (API Gateway + Lambda)

- **Purpose:** Receive notifications from Microsoft Graph
- **Requirements:**
  - Must be HTTPS with valid certificate
  - Must respond within 3 seconds
  - Must handle validation requests

### 3. Subscription Manager

- **Purpose:** Create and renew Graph subscriptions
- **Note:** Subscriptions expire (max 4230 minutes for mail) and must be renewed

### 4. Email Fetcher

- **Purpose:** Fetch full email content when notified
- **Note:** Notifications only contain resource ID, not the email itself

### 5. Archive Storage

- **Purpose:** Store the archived emails (S3, database, or forward to your archive API)

---

## Implementation Steps

### Phase 1: Azure AD Setup

#### Step 1.1: Create App Registration

1. Go to [Azure Portal](https://portal.azure.com) → Azure Active Directory → App registrations
2. Click "New registration"
3. Name: `Email Archive Service`
4. Supported account types: "Accounts in this organizational directory only"
5. No redirect URI needed (daemon app)

#### Step 1.2: Configure API Permissions

1. Go to "API permissions" → "Add a permission"
2. Select "Microsoft Graph" → "Application permissions"
3. Add:
   - `Mail.Read` - Read mail in all mailboxes
   - `User.Read.All` - Read all users (to get mailbox IDs)
4. Click "Grant admin consent"

#### Step 1.3: Create Client Secret

1. Go to "Certificates & secrets"
2. Create new client secret
3. **Save the secret value** (shown only once)

#### Step 1.4: Note Required Values

```
TENANT_ID=b5fb836d-3d02-496c-90ae-705773956e13
CLIENT_ID=27c24ac5-4175-4013-987e-c40832e8775a
CLIENT_SECRET=r4X8Q~eNgoXvRFsppMgxj4IG1b46UyWsZGZ3-b1M
```

---

### Phase 2: AWS Infrastructure

#### Step 2.1: Project Structure

```
outlook-addin/
├── api/
│   ├── template.yaml
│   ├── webhook/
│   │   └── main.go
│   ├── subscription/
│   │   └── main.go
│   └── email-fetcher/
│       └── main.go
```

#### Step 2.2: SAM Template Overview

The template will include:

- **API Gateway:** HTTPS endpoints for webhook and management
- **Lambda Functions:**
  - Webhook handler (receives notifications)
  - Subscription manager (creates/renews subscriptions)
  - Email fetcher (retrieves full emails from Graph)
- **SQS Queue:** Decouples notification receipt from processing
- **DynamoDB Table:** Tracks active subscriptions
- **S3 Bucket:** Stores archived emails
- **EventBridge Rule:** Triggers subscription renewal before expiry
- **Secrets Manager:** Stores Azure AD credentials

#### Step 2.3: API Endpoints

| Endpoint              | Method | Purpose                              |
| --------------------- | ------ | ------------------------------------ |
| `/webhook`            | POST   | Receive Graph notifications          |
| `/subscribe`          | POST   | Create new subscription for a mailbox|
| `/subscriptions`      | GET    | List active subscriptions            |
| `/subscriptions/{id}` | DELETE | Remove a subscription                |

---

### Phase 3: Implementation Details

#### Step 3.1: Webhook Handler Logic

```
1. Receive POST request
2. Check for validationToken query param
   - If present: Return token as plain text (subscription validation)
   - If absent: Process notification
3. For notifications:
   - Verify clientState matches expected value
   - Extract resource ID from notification
   - Push to SQS queue
   - Return 202 Accepted within 3 seconds
```

#### Step 3.2: Subscription Creation

```http
POST https://graph.microsoft.com/v1.0/subscriptions
Content-Type: application/json

{
    "changeType": "created",
    "notificationUrl": "https://your-api.amazonaws.com/webhook",
    "resource": "/users/{user-id}/messages",
    "expirationDateTime": "2024-01-15T00:00:00Z",
    "clientState": "your-secret-validation-string"
}
```

#### Step 3.3: Email Fetching

Standard email fetch (JSON format):

```http
GET https://graph.microsoft.com/v1.0/users/{user-id}/messages/{message-id}
Authorization: Bearer {access-token}
Prefer: outlook.body-content-type="text"
```

Full MIME content with headers:

```http
GET https://graph.microsoft.com/v1.0/users/{user-id}/messages/{message-id}/$value
Authorization: Bearer {access-token}
```

---

### Phase 4: Deployment Steps

#### Step 4.1: Prerequisites

- AWS CLI configured
- SAM CLI installed
- Azure AD app registration complete

#### Step 4.2: Store Secrets

```bash
aws secretsmanager create-secret \
    --name outlook-addin/azure-credentials \
    --secret-string '{"tenant_id":"...","client_id":"...","client_secret":"..."}'
```

#### Step 4.3: Build and Deploy

```bash
cd api
sam build
sam deploy --guided
```

#### Step 4.4: Create Initial Subscription

```bash
curl -X POST https://your-api.execute-api.region.amazonaws.com/subscribe \
  -H "Content-Type: application/json" \
  -d '{"userEmail": "user@yourdomain.com"}'
```

---

## Important Considerations

### Security

- Store Azure credentials in AWS Secrets Manager
- Validate `clientState` on all webhook requests
- Use API Gateway authorizers for management endpoints
- Enable CloudWatch logging for audit trail

### Reliability

- Subscriptions expire - must renew before expiration
- Microsoft may send duplicate notifications - implement idempotency
- Graph API has rate limits (10,000 requests per 10 minutes per app)

### Costs

| Service              | Expected Cost                          |
| -------------------- | -------------------------------------- |
| Microsoft 365        | Required license for mailboxes         |
| Azure AD             | Free for this use case                 |
| AWS Lambda           | Minimal (per invocation)               |
| AWS API Gateway      | Minimal (per request)                  |
| AWS S3               | Based on storage volume                |
| AWS DynamoDB         | Minimal (on-demand pricing)            |
| AWS SQS              | Minimal (per message)                  |

### Limitations

| Limitation                    | Details                                      |
| ----------------------------- | -------------------------------------------- |
| Subscription max lifetime     | 4230 minutes (~3 days) for mail              |
| Renewal requirement           | Must renew subscriptions before expiry       |
| Notification delivery         | "At least once" (handle duplicates)          |
| Response time                 | Webhook must respond within 3 seconds        |

---

## Notification Payload Example

When a new email arrives, Microsoft Graph sends a notification like this:

```json
{
    "value": [
        {
            "subscriptionId": "subscription-id",
            "subscriptionExpirationDateTime": "2024-01-15T00:00:00Z",
            "changeType": "created",
            "resource": "Users/{user-id}/Messages/{message-id}",
            "resourceData": {
                "@odata.type": "#Microsoft.Graph.Message",
                "@odata.id": "Users/{user-id}/Messages/{message-id}",
                "@odata.etag": "W/\"CQAAAA==\"",
                "id": "{message-id}"
            },
            "clientState": "your-secret-validation-string",
            "tenantId": "tenant-id"
        }
    ]
}
```

---

## Email Data Retrieved

When fetching the full email via `GET /messages/{id}`, you receive:

```json
{
    "id": "message-id",
    "createdDateTime": "2024-01-10T12:00:00Z",
    "receivedDateTime": "2024-01-10T12:00:00Z",
    "sentDateTime": "2024-01-10T11:59:00Z",
    "subject": "Email Subject",
    "bodyPreview": "Preview text...",
    "body": {
        "contentType": "html",
        "content": "<html>...</html>"
    },
    "from": {
        "emailAddress": {
            "name": "Sender Name",
            "address": "sender@example.com"
        }
    },
    "toRecipients": [...],
    "ccRecipients": [...],
    "bccRecipients": [...],
    "internetMessageHeaders": [
        {"name": "header-name", "value": "header-value"}
    ],
    "hasAttachments": true,
    "attachments": [...]
}
```

For raw MIME format (via `/$value` endpoint), you receive the complete RFC 822 message including all headers.

---

## Alternative: Polling Approach

If webhooks prove problematic, a polling approach can be used as fallback:

```mermaid
flowchart LR
    EventBridge["EventBridge\n(every 1 min)"] --> Poller["Poller Lambda"]
    Poller -->|"GET /messages?filter=receivedDateTime gt {lastCheck}"| Graph["Microsoft Graph"]
    Graph --> Poller
    Poller --> S3["S3 Archive"]
```

**Trade-offs:**
- Simpler to implement
- No subscription management
- Higher latency (1+ minute delay)
- More API calls (counts against rate limits)

---

## Next Steps

1. **Azure AD Setup:** Create app registration and grant permissions
2. **AWS Infrastructure:** Deploy SAM template with Lambda functions
3. **Testing:** Create subscription for test mailbox
4. **Production:** Add monitoring, alerting, and error handling

----

# Post Deployment

```CloudFormation outputs from deployed stack
------------------------------------------------------------------------------------------------------------------------
Outputs                                                                                                                
------------------------------------------------------------------------------------------------------------------------
Key                 WebhookUrl                                                                                         
Description         Webhook URL for Microsoft Graph subscriptions                                                      
Value               https://r90gyb4qel.execute-api.us-east-1.amazonaws.com/dev/webhook                                 

Key                 SubscriptionsTableName                                                                             
Description         DynamoDB table for subscriptions                                                                   
Value               email-archive-subscriptions                                                                        

Key                 EmailNotificationQueueUrl                                                                          
Description         SQS queue URL for email notifications                                                              
Value               https://sqs.us-east-1.amazonaws.com/973435562475/email-archive-email-notifications                 

Key                 ApiEndpoint                                                                                        
Description         API Gateway endpoint URL                                                                           
Value               https://r90gyb4qel.execute-api.us-east-1.amazonaws.com/dev                                         

Key                 AzureCredentialsSecretArn                                                                          
Description         ARN of the Azure credentials secret                                                                
Value               arn:aws:secretsmanager:us-east-1:973435562475:secret:email-archive/azure-credentials-YR1jGn        
------------------------------------------------------------------------------------------------------------------------
```

Create a subscription:

```
curl -X POST https://r90gyb4qel.execute-api.us-east-1.amazonaws.com/dev/subscriptions \
    -H "Content-Type: application/json" \
    -d '{"userEmail": "dsandor@devsql.com", "webhookUrl": 
  "https://r90gyb4qel.execute-api.us-east-1.amazonaws.com/dev/webhook"}'
```

