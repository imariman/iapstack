package auth_test

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/imariman/iapstack/internal/auth"
	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
)

// fakeMCPOAuthStore is an in-memory MCPOAuthStore mirroring PostgreSQL atomicity and replay rules.
type fakeMCPOAuthStore struct {
	clients  map[string]persistence.MCPOAuthClientRecord
	requests map[string]fakeOAuthRequest
	grants   map[string]fakeOAuthGrant
	codes    map[[32]byte]fakeOAuthCode
	projects map[core.ProjectID]bool
}

// fakeOAuthRequest stores one in-memory pending authorization request.
type fakeOAuthRequest struct {
	record     persistence.MCPOAuthRequestRecord
	consumedAt *time.Time
}

// fakeOAuthGrant stores one in-memory MCP OAuth grant and its active token hashes.
type fakeOAuthGrant struct {
	record              persistence.MCPOAuthGrantRecord
	accessHash          *[32]byte
	accessExpiresAt     *time.Time
	refreshHash         *[32]byte
	previousRefreshHash *[32]byte
	refreshExpiresAt    *time.Time
}

// fakeOAuthCode stores one in-memory single-use authorization code.
type fakeOAuthCode struct {
	grantID       string
	clientID      string
	redirectURI   string
	codeChallenge string
	resource      string
	expiresAt     time.Time
	usedAt        *time.Time
}

// newFakeMCPOAuthStore builds an in-memory store seeded with valid project IDs.
func newFakeMCPOAuthStore(projectIDs ...core.ProjectID) *fakeMCPOAuthStore {
	projects := make(map[core.ProjectID]bool, len(projectIDs))
	for _, id := range projectIDs {
		projects[id] = true
	}
	return &fakeMCPOAuthStore{
		clients:  make(map[string]persistence.MCPOAuthClientRecord),
		requests: make(map[string]fakeOAuthRequest),
		grants:   make(map[string]fakeOAuthGrant),
		codes:    make(map[[32]byte]fakeOAuthCode),
		projects: projects,
	}
}

// PutMCPOAuthClient saves one dynamic client in memory.
func (store *fakeMCPOAuthStore) PutMCPOAuthClient(_ context.Context, record persistence.MCPOAuthClientRecord) error {
	store.clients[record.ID] = record
	return nil
}

// MCPOAuthClient loads one dynamic client from memory.
func (store *fakeMCPOAuthStore) MCPOAuthClient(_ context.Context, clientID string) (persistence.MCPOAuthClientRecord, error) {
	client, ok := store.clients[clientID]
	if !ok {
		return persistence.MCPOAuthClientRecord{}, persistence.ErrNotFound
	}
	return client, nil
}

// PutMCPOAuthRequest saves one pending authorization request in memory.
func (store *fakeMCPOAuthStore) PutMCPOAuthRequest(_ context.Context, record persistence.MCPOAuthRequestRecord) error {
	store.requests[record.ID] = fakeOAuthRequest{record: record}
	return nil
}

// MCPOAuthRequest loads one pending authorization request with its client name.
func (store *fakeMCPOAuthStore) MCPOAuthRequest(_ context.Context, requestID string) (persistence.MCPOAuthRequestView, error) {
	entry, ok := store.requests[requestID]
	if !ok {
		return persistence.MCPOAuthRequestView{}, persistence.ErrNotFound
	}
	client := store.clients[entry.record.ClientID]
	return persistence.MCPOAuthRequestView{
		ID:             entry.record.ID,
		ClientID:       entry.record.ClientID,
		ClientName:     client.ClientName,
		RedirectURI:    entry.record.RedirectURI,
		RequestedWrite: entry.record.RequestedWrite,
		ExpiresAt:      entry.record.ExpiresAt,
		ConsumedAt:     entry.consumedAt,
		CreatedAt:      entry.record.CreatedAt,
	}, nil
}

// ApproveMCPOAuthRequest consumes a request and creates a grant and single-use code.
func (store *fakeMCPOAuthStore) ApproveMCPOAuthRequest(_ context.Context, write persistence.MCPOAuthApprovalWrite) (persistence.MCPOAuthApprovalResult, error) {
	entry, ok := store.requests[write.RequestID]
	if !ok {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrNotFound
	}
	if entry.consumedAt != nil {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrMCPOAuthConsumed
	}
	if !entry.record.ExpiresAt.After(write.Now) {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrMCPOAuthExpired
	}
	if !store.projects[write.ProjectID] {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrNotFound
	}
	now := write.Now
	entry.consumedAt = &now
	store.requests[write.RequestID] = entry
	client := store.clients[entry.record.ClientID]
	store.grants[write.GrantID] = fakeOAuthGrant{
		record: persistence.MCPOAuthGrantRecord{
			ID:                write.GrantID,
			ClientID:          entry.record.ClientID,
			ClientName:        client.ClientName,
			ProjectID:         write.ProjectID,
			AllowWrites:       write.AllowWrites,
			ApprovedByActorID: write.ApprovedByActorID,
			CreatedAt:         now,
		},
	}
	store.codes[write.CodeHash] = fakeOAuthCode{
		grantID:       write.GrantID,
		clientID:      entry.record.ClientID,
		redirectURI:   entry.record.RedirectURI,
		codeChallenge: entry.record.CodeChallenge,
		resource:      entry.record.Resource,
		expiresAt:     write.CodeExpiresAt,
	}
	return persistence.MCPOAuthApprovalResult{
		GrantID:     write.GrantID,
		RedirectURI: entry.record.RedirectURI,
		State:       entry.record.State,
	}, nil
}

// DenyMCPOAuthRequest marks a request denied without creating a grant.
func (store *fakeMCPOAuthStore) DenyMCPOAuthRequest(_ context.Context, requestID string, now time.Time) (persistence.MCPOAuthDenyResult, error) {
	entry, ok := store.requests[requestID]
	if !ok {
		return persistence.MCPOAuthDenyResult{}, persistence.ErrNotFound
	}
	if entry.consumedAt != nil {
		return persistence.MCPOAuthDenyResult{}, persistence.ErrMCPOAuthConsumed
	}
	if !entry.record.ExpiresAt.After(now) {
		return persistence.MCPOAuthDenyResult{}, persistence.ErrMCPOAuthExpired
	}
	entry.consumedAt = &now
	store.requests[requestID] = entry
	return persistence.MCPOAuthDenyResult{RedirectURI: entry.record.RedirectURI, State: entry.record.State}, nil
}

// ConsumeMCPOAuthCode validates PKCE and consumes one authorization code, revoking the grant on replay.
func (store *fakeMCPOAuthStore) ConsumeMCPOAuthCode(_ context.Context, exchange persistence.MCPOAuthCodeExchange) (persistence.MCPOAuthGrantRecord, error) {
	code, ok := store.codes[exchange.CodeHash]
	if !ok {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if code.usedAt != nil {
		store.revokeInMemory(code.grantID, exchange.Now)
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthReplayed
	}
	if !code.expiresAt.After(exchange.Now) {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthExpired
	}
	if code.clientID != exchange.ClientID || code.redirectURI != exchange.RedirectURI ||
		subtle.ConstantTimeCompare([]byte(code.codeChallenge), []byte(exchange.CodeChallenge)) != 1 {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if code.resource != "" && exchange.Resource != "" && code.resource != exchange.Resource {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	now := exchange.Now
	code.usedAt = &now
	store.codes[exchange.CodeHash] = code

	grant, ok := store.grants[code.grantID]
	if !ok || grant.record.RevokedAt != nil {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	accessHash := exchange.AccessTokenHash
	accessExp := exchange.AccessTokenExpiresAt
	refreshHash := exchange.RefreshTokenHash
	refreshExp := exchange.RefreshTokenExpires
	grant.accessHash = &accessHash
	grant.accessExpiresAt = &accessExp
	grant.refreshHash = &refreshHash
	grant.previousRefreshHash = nil
	grant.refreshExpiresAt = &refreshExp
	grant.record.LastUsedAt = &now
	store.grants[code.grantID] = grant
	return grant.record, nil
}

// RotateMCPOAuthRefreshToken rotates one refresh token and revokes the grant on replay.
func (store *fakeMCPOAuthStore) RotateMCPOAuthRefreshToken(_ context.Context, write persistence.MCPOAuthRefreshWrite) (persistence.MCPOAuthGrantRecord, error) {
	grant, ok := store.grants[write.GrantID]
	if !ok || grant.record.ClientID != write.ClientID || grant.record.RevokedAt != nil {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if grant.previousRefreshHash != nil &&
		subtle.ConstantTimeCompare(grant.previousRefreshHash[:], write.PresentedRefreshHash[:]) == 1 {
		store.revokeInMemory(write.GrantID, write.Now)
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthReplayed
	}
	if grant.refreshHash == nil ||
		subtle.ConstantTimeCompare(grant.refreshHash[:], write.PresentedRefreshHash[:]) != 1 {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if grant.refreshExpiresAt == nil || !grant.refreshExpiresAt.After(write.Now) {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthExpired
	}
	prev := *grant.refreshHash
	newAccess := write.NewAccessTokenHash
	newAccessExp := write.NewAccessTokenExpiresAt
	newRefresh := write.NewRefreshTokenHash
	newRefreshExp := write.NewRefreshTokenExpires
	now := write.Now
	grant.previousRefreshHash = &prev
	grant.accessHash = &newAccess
	grant.accessExpiresAt = &newAccessExp
	grant.refreshHash = &newRefresh
	grant.refreshExpiresAt = &newRefreshExp
	grant.record.LastUsedAt = &now
	store.grants[write.GrantID] = grant
	return grant.record, nil
}

// AuthenticateMCPOAuthAccessToken validates one access token hash in memory.
func (store *fakeMCPOAuthStore) AuthenticateMCPOAuthAccessToken(_ context.Context, grantID string, hash [32]byte, now time.Time) (persistence.MCPOAuthGrantRecord, error) {
	grant, ok := store.grants[grantID]
	if !ok || grant.record.RevokedAt != nil || grant.accessHash == nil {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if subtle.ConstantTimeCompare(grant.accessHash[:], hash[:]) != 1 {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if grant.accessExpiresAt == nil || !grant.accessExpiresAt.After(now) {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthExpired
	}
	return grant.record, nil
}

// RevokeMCPOAuthGrantByToken revokes the matching grant if the presented token belongs to clientID.
func (store *fakeMCPOAuthStore) RevokeMCPOAuthGrantByToken(_ context.Context, grantID, clientID string, hash [32]byte, now time.Time) error {
	grant, ok := store.grants[grantID]
	if !ok || grant.record.RevokedAt != nil || grant.record.ClientID != clientID {
		return nil
	}
	matchesAccess := grant.accessHash != nil && subtle.ConstantTimeCompare(grant.accessHash[:], hash[:]) == 1
	matchesRefresh := grant.refreshHash != nil && subtle.ConstantTimeCompare(grant.refreshHash[:], hash[:]) == 1
	if matchesAccess || matchesRefresh {
		store.revokeInMemory(grantID, now)
	}
	return nil
}

// MCPOAuthGrants returns all in-memory grants.
func (store *fakeMCPOAuthStore) MCPOAuthGrants(_ context.Context, _ string) (persistence.MCPOAuthGrantPage, error) {
	grants := make([]persistence.MCPOAuthGrantSummary, 0, len(store.grants))
	for _, entry := range store.grants {
		grants = append(grants, persistence.MCPOAuthGrantSummary{
			ID:                entry.record.ID,
			ClientID:          entry.record.ClientID,
			ClientName:        entry.record.ClientName,
			ProjectID:         entry.record.ProjectID,
			AllowWrites:       entry.record.AllowWrites,
			ApprovedByActorID: entry.record.ApprovedByActorID,
			CreatedAt:         entry.record.CreatedAt,
			LastUsedAt:        entry.record.LastUsedAt,
			RevokedAt:         entry.record.RevokedAt,
		})
	}
	return persistence.MCPOAuthGrantPage{Grants: grants}, nil
}

// RevokeMCPOAuthGrant revokes one grant by ID.
func (store *fakeMCPOAuthStore) RevokeMCPOAuthGrant(_ context.Context, grantID string, now time.Time) (persistence.MCPOAuthGrantSummary, error) {
	if _, ok := store.grants[grantID]; !ok {
		return persistence.MCPOAuthGrantSummary{}, persistence.ErrNotFound
	}
	store.revokeInMemory(grantID, now)
	entry := store.grants[grantID]
	return persistence.MCPOAuthGrantSummary{
		ID:                entry.record.ID,
		ClientID:          entry.record.ClientID,
		ClientName:        entry.record.ClientName,
		ProjectID:         entry.record.ProjectID,
		AllowWrites:       entry.record.AllowWrites,
		ApprovedByActorID: entry.record.ApprovedByActorID,
		CreatedAt:         entry.record.CreatedAt,
		LastUsedAt:        entry.record.LastUsedAt,
		RevokedAt:         entry.record.RevokedAt,
	}, nil
}

// revokeInMemory clears token hashes and marks a grant revoked.
func (store *fakeMCPOAuthStore) revokeInMemory(grantID string, now time.Time) {
	grant, ok := store.grants[grantID]
	if !ok {
		return
	}
	if grant.record.RevokedAt == nil {
		t := now
		grant.record.RevokedAt = &t
	}
	grant.accessHash = nil
	grant.accessExpiresAt = nil
	grant.refreshHash = nil
	grant.previousRefreshHash = nil
	grant.refreshExpiresAt = nil
	store.grants[grantID] = grant
}

// pkcePair generates one deterministic S256 verifier and challenge pair for tests.
func pkcePair(verifier string) (string, string) {
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

// TestMCPOAuthFullLifecycleAndReplayProtection verifies DCR, PKCE S256, token rotation, replay revocation, and audit identity.
func TestMCPOAuthFullLifecycleAndReplayProtection(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	now := time.Date(2026, 12, 17, 19, 0, 0, 0, time.UTC)
	store := newFakeMCPOAuthStore("proj-alpha")
	service, err := auth.NewMCPOAuthService(store, "https://iap.example.com")
	if err != nil {
		t.Fatalf("NewMCPOAuthService() error = %v", err)
	}
	service.SetClock(func() time.Time { return now })

	client, err := service.RegisterClient(ctx, auth.MCPOAuthClientRegistration{
		ClientName:   "Claude Desktop",
		RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback", "http://127.0.0.1/callback"},
	})
	if err != nil {
		t.Fatalf("RegisterClient() error = %v", err)
	}

	verifier, challenge := pkcePair("test-pkce-verifier-with-more-than-forty-three-characters-012345")
	requestID, err := service.StartAuthorization(ctx, auth.MCPOAuthAuthorizeInput{
		ResponseType:        "code",
		ClientID:            client.ClientID,
		RedirectURI:         "http://127.0.0.1:54321/callback",
		Scope:               "mcp:read mcp:write",
		State:               "opaque-state-1",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		Resource:            "https://iap.example.com/mcp",
	})
	if err != nil {
		t.Fatalf("StartAuthorization() error = %v", err)
	}

	decision, err := service.ApproveRequest(ctx, requestID, "proj-alpha", true, "account:u1:alice")
	if err != nil {
		t.Fatalf("ApproveRequest() error = %v", err)
	}
	parsedRedirect, err := url.Parse(decision.RedirectURL)
	if err != nil {
		t.Fatalf("url.Parse(redirect) error = %v", err)
	}
	code := parsedRedirect.Query().Get("code")
	if code == "" || parsedRedirect.Query().Get("state") != "opaque-state-1" {
		t.Fatalf("unexpected callback query = %q", parsedRedirect.RawQuery)
	}

	// Wrong verifier must fail without consuming the grant.
	if _, err := service.ExchangeCode(ctx, auth.MCPOAuthCodeExchangeInput{
		ClientID:     client.ClientID,
		Code:         code,
		RedirectURI:  "http://127.0.0.1:54321/callback",
		CodeVerifier: "wrong-pkce-verifier-with-more-than-forty-three-characters-99999",
		Resource:     "https://iap.example.com/mcp",
	}); err == nil {
		t.Fatal("ExchangeCode(wrong verifier) error = nil, want invalid_grant")
	}

	tokens, err := service.ExchangeCode(ctx, auth.MCPOAuthCodeExchangeInput{
		ClientID:     client.ClientID,
		Code:         code,
		RedirectURI:  "http://127.0.0.1:54321/callback",
		CodeVerifier: verifier,
		Resource:     "https://iap.example.com/mcp",
	})
	if err != nil {
		t.Fatalf("ExchangeCode() error = %v", err)
	}
	if !strings.HasPrefix(tokens.AccessToken, auth.MCPOAuthAccessTokenPrefix) ||
		!strings.HasPrefix(tokens.RefreshToken, auth.MCPOAuthRefreshTokenPrefix) {
		t.Fatalf("unexpected token prefixes: %+v", tokens)
	}
	if tokens.Scope != "mcp:read mcp:write" {
		t.Fatalf("scope = %q, want mcp:read mcp:write", tokens.Scope)
	}

	principal, err := service.AuthenticateAccessToken(ctx, tokens.AccessToken)
	if err != nil {
		t.Fatalf("AuthenticateAccessToken() error = %v", err)
	}
	if principal.Role != persistence.APIKeyRoleAgent || principal.ProjectID != "proj-alpha" || !principal.AllowWrites {
		t.Fatalf("unexpected principal = %+v", principal)
	}
	if want := "oauth:" + decision.GrantID; principal.ActorID() != want {
		t.Fatalf("ActorID() = %q, want %q", principal.ActorID(), want)
	}

	// Rotate refresh token.
	now = now.Add(30 * time.Minute)
	rotated, err := service.RefreshToken(ctx, auth.MCPOAuthRefreshInput{
		ClientID:     client.ClientID,
		RefreshToken: tokens.RefreshToken,
		Resource:     "https://iap.example.com/mcp",
	})
	if err != nil {
		t.Fatalf("RefreshToken() error = %v", err)
	}
	if rotated.AccessToken == tokens.AccessToken || rotated.RefreshToken == tokens.RefreshToken {
		t.Fatal("RefreshToken() did not rotate tokens")
	}

	// Replaying the previous refresh token must revoke the grant immediately.
	if _, err := service.RefreshToken(ctx, auth.MCPOAuthRefreshInput{
		ClientID:     client.ClientID,
		RefreshToken: tokens.RefreshToken,
	}); err == nil {
		t.Fatal("RefreshToken(replayed) error = nil, want invalid_grant")
	}
	if _, err := service.AuthenticateAccessToken(ctx, rotated.AccessToken); !errors.Is(err, auth.ErrUnauthorized) {
		t.Fatalf("AuthenticateAccessToken(after replay revocation) = %v, want ErrUnauthorized", err)
	}
}

// TestMCPOAuthRejectsUnsafeRedirectURIsAndPlainPKCE verifies RFC 7591 and OAuth 2.1 security checks.
func TestMCPOAuthRejectsUnsafeRedirectURIsAndPlainPKCE(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	store := newFakeMCPOAuthStore("proj-alpha")
	service, err := auth.NewMCPOAuthService(store, "https://iap.example.com")
	if err != nil {
		t.Fatalf("NewMCPOAuthService() error = %v", err)
	}

	for _, badURI := range []string{
		"http://example.com/callback",
		"https://10.0.0.5/callback",
		"https://169.254.169.254/latest",
		"javascript:alert(1)",
		"https://claude.ai/cb#frag",
		"https://user:pass@claude.ai/cb",
	} {
		if _, err := service.RegisterClient(ctx, auth.MCPOAuthClientRegistration{
			ClientName:   "Bad Client",
			RedirectURIs: []string{badURI},
		}); err == nil {
			t.Errorf("RegisterClient(%q) error = nil, want rejection", badURI)
		}
	}

	client, err := service.RegisterClient(ctx, auth.MCPOAuthClientRegistration{
		ClientName:   "Valid Client",
		RedirectURIs: []string{"https://claude.ai/cb"},
		GrantTypes:   []string{"authorization_code"},
	})
	if err != nil {
		t.Fatalf("RegisterClient(valid) error = %v", err)
	}
	if len(client.GrantTypes) != 2 || client.GrantTypes[0] != "authorization_code" || client.GrantTypes[1] != "refresh_token" {
		t.Fatalf("RegisterClient() normalized GrantTypes = %v, want [authorization_code refresh_token]", client.GrantTypes)
	}
	if _, err := service.RegisterClient(ctx, auth.MCPOAuthClientRegistration{
		ClientName:   "No Auth Code",
		RedirectURIs: []string{"https://claude.ai/cb"},
		GrantTypes:   []string{"refresh_token"},
	}); err == nil {
		t.Fatal("RegisterClient(refresh_token only) error = nil, want rejection")
	}
	_, challenge := pkcePair("test-pkce-verifier-with-more-than-forty-three-characters-012345")
	if _, err := service.StartAuthorization(ctx, auth.MCPOAuthAuthorizeInput{
		ResponseType:        "code",
		ClientID:            client.ClientID,
		RedirectURI:         "https://claude.ai/cb",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "plain",
	}); err == nil {
		t.Fatal("StartAuthorization(plain PKCE) error = nil, want rejection")
	}
	if _, err := service.StartAuthorization(ctx, auth.MCPOAuthAuthorizeInput{
		ResponseType:        "code",
		ClientID:            client.ClientID,
		RedirectURI:         "https://claude.ai/cb",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
		Resource:            "https://evil.example.com/mcp",
	}); err == nil {
		t.Fatal("StartAuthorization(wrong resource) error = nil, want rejection")
	}
}
