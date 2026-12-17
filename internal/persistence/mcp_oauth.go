package persistence

import (
	"context"
	"errors"
	"time"

	"github.com/imariman/iapstack/internal/core"
)

// MCPOAuthClientRecord stores one dynamically registered public OAuth 2.1 MCP client.
type MCPOAuthClientRecord struct {
	ID           string
	ClientName   string
	RedirectURIs []string
	CreatedAt    time.Time
}

// MCPOAuthRequestRecord stores one short-lived authorization request awaiting dashboard consent.
type MCPOAuthRequestRecord struct {
	ID             string
	ClientID       string
	RedirectURI    string
	CodeChallenge  string
	RequestedWrite bool
	State          string
	Resource       string
	ExpiresAt      time.Time
	CreatedAt      time.Time
}

// MCPOAuthRequestView returns non-sensitive pending request details for the dashboard consent UI.
type MCPOAuthRequestView struct {
	ID             string
	ClientID       string
	ClientName     string
	RedirectURI    string
	RequestedWrite bool
	ExpiresAt      time.Time
	ConsumedAt     *time.Time
	CreatedAt      time.Time
}

// MCPOAuthApprovalWrite atomically approves a pending request, creating a grant and single-use code.
type MCPOAuthApprovalWrite struct {
	RequestID         string
	GrantID           string
	ProjectID         core.ProjectID
	AllowWrites       bool
	ApprovedByActorID string
	CodeHash          [32]byte
	CodeExpiresAt     time.Time
	Now               time.Time
}

// MCPOAuthApprovalResult carries the redirect target and durable grant id created on consent approval.
type MCPOAuthApprovalResult struct {
	GrantID     string
	RedirectURI string
	State       string
}

// MCPOAuthDenyResult carries the redirect target for a denied authorization request.
type MCPOAuthDenyResult struct {
	RedirectURI string
	State       string
}

// MCPOAuthCodeExchange validates and consumes one single-use authorization code and mints initial tokens.
type MCPOAuthCodeExchange struct {
	CodeHash             [32]byte
	ClientID             string
	RedirectURI          string
	CodeChallenge        string
	Resource             string
	AccessTokenHash      [32]byte
	AccessTokenExpiresAt time.Time
	RefreshTokenHash     [32]byte
	RefreshTokenExpires  time.Time
	Now                  time.Time
}

// MCPOAuthRefreshWrite validates a refresh token, rotates it atomically, and issues a fresh access token.
type MCPOAuthRefreshWrite struct {
	GrantID                 string
	ClientID                string
	PresentedRefreshHash    [32]byte
	NewAccessTokenHash      [32]byte
	NewAccessTokenExpiresAt time.Time
	NewRefreshTokenHash     [32]byte
	NewRefreshTokenExpires  time.Time
	Now                     time.Time
}

// MCPOAuthGrantRecord holds the active authorization scope of one MCP OAuth grant.
type MCPOAuthGrantRecord struct {
	ID                string
	ClientID          string
	ClientName        string
	ProjectID         core.ProjectID
	AllowWrites       bool
	ApprovedByActorID string
	CreatedAt         time.Time
	LastUsedAt        *time.Time
	RevokedAt         *time.Time
}

// MCPOAuthGrantSummary describes one secret-free MCP OAuth grant for dashboard listing and revocation.
type MCPOAuthGrantSummary struct {
	ID                string
	ClientID          string
	ClientName        string
	ProjectID         core.ProjectID
	AllowWrites       bool
	ApprovedByActorID string
	CreatedAt         time.Time
	LastUsedAt        *time.Time
	RevokedAt         *time.Time
}

// MCPOAuthGrantPage returns one bounded page of MCP OAuth grant summaries.
type MCPOAuthGrantPage struct {
	Grants        []MCPOAuthGrantSummary
	NextPageToken string
}

// MCPOAuthStore manages durable OAuth 2.1 clients, pending consent requests, codes, and grants for /mcp.
type MCPOAuthStore interface {
	// PutMCPOAuthClient persists one newly registered public MCP OAuth client.
	PutMCPOAuthClient(context.Context, MCPOAuthClientRecord) error
	// MCPOAuthClient loads one registered MCP OAuth client by its client_id.
	MCPOAuthClient(context.Context, string) (MCPOAuthClientRecord, error)
	// PutMCPOAuthRequest persists one pending authorization request awaiting administrator consent.
	PutMCPOAuthRequest(context.Context, MCPOAuthRequestRecord) error
	// MCPOAuthRequest loads one pending authorization request with its registered client name.
	MCPOAuthRequest(context.Context, string) (MCPOAuthRequestView, error)
	// ApproveMCPOAuthRequest consumes a pending request and creates a durable grant and authorization code.
	ApproveMCPOAuthRequest(context.Context, MCPOAuthApprovalWrite) (MCPOAuthApprovalResult, error)
	// DenyMCPOAuthRequest consumes a pending request without creating a grant.
	DenyMCPOAuthRequest(context.Context, string, time.Time) (MCPOAuthDenyResult, error)
	// ConsumeMCPOAuthCode exchanges one valid authorization code for initial access and refresh token hashes.
	ConsumeMCPOAuthCode(context.Context, MCPOAuthCodeExchange) (MCPOAuthGrantRecord, error)
	// RotateMCPOAuthRefreshToken validates and rotates a refresh token, revoking the grant on replay.
	RotateMCPOAuthRefreshToken(context.Context, MCPOAuthRefreshWrite) (MCPOAuthGrantRecord, error)
	// AuthenticateMCPOAuthAccessToken verifies one active access token hash and returns its grant scope.
	AuthenticateMCPOAuthAccessToken(context.Context, string, [32]byte, time.Time) (MCPOAuthGrantRecord, error)
	// RevokeMCPOAuthGrantByToken revokes the matching grant when a client submits an access or refresh token.
	RevokeMCPOAuthGrantByToken(context.Context, string, string, [32]byte, time.Time) error
	// MCPOAuthGrants lists secret-free MCP OAuth grants newest first.
	MCPOAuthGrants(context.Context, string) (MCPOAuthGrantPage, error)
	// RevokeMCPOAuthGrant idempotently revokes one grant and clears its active token hashes.
	RevokeMCPOAuthGrant(context.Context, string, time.Time) (MCPOAuthGrantSummary, error)
}

var (
	// ErrMCPOAuthExpired indicates that an authorization request, code, or token has expired.
	ErrMCPOAuthExpired = errors.New("mcp oauth credential has expired")
	// ErrMCPOAuthConsumed indicates that an authorization request was already approved or denied.
	ErrMCPOAuthConsumed = errors.New("mcp oauth request was already consumed")
	// ErrMCPOAuthReplayed indicates that an already-used code or rotated refresh token was presented again.
	ErrMCPOAuthReplayed = errors.New("mcp oauth credential replay detected; grant revoked")
)
