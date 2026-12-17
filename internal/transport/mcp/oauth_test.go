package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/imariman/iapstack/internal/auth"
	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
)

// memoryMCPOAuthStore provides an in-memory MCPOAuthStore for HTTP OAuth handler tests.
type memoryMCPOAuthStore struct {
	clients  map[string]persistence.MCPOAuthClientRecord
	requests map[string]memoryOAuthRequest
	grants   map[string]memoryOAuthGrant
	codes    map[[32]byte]memoryOAuthCode
}

// memoryOAuthRequest stores one pending consent request in memory.
type memoryOAuthRequest struct {
	record     persistence.MCPOAuthRequestRecord
	consumedAt *time.Time
}

// memoryOAuthGrant stores one OAuth grant and its active token hashes in memory.
type memoryOAuthGrant struct {
	record              persistence.MCPOAuthGrantRecord
	accessHash          *[32]byte
	accessExpiresAt     *time.Time
	refreshHash         *[32]byte
	previousRefreshHash *[32]byte
	refreshExpiresAt    *time.Time
}

// memoryOAuthCode stores one single-use authorization code in memory.
type memoryOAuthCode struct {
	grantID       string
	clientID      string
	redirectURI   string
	codeChallenge string
	resource      string
	expiresAt     time.Time
	usedAt        *time.Time
}

// newMemoryMCPOAuthStore builds an empty in-memory OAuth store.
func newMemoryMCPOAuthStore() *memoryMCPOAuthStore {
	return &memoryMCPOAuthStore{
		clients:  make(map[string]persistence.MCPOAuthClientRecord),
		requests: make(map[string]memoryOAuthRequest),
		grants:   make(map[string]memoryOAuthGrant),
		codes:    make(map[[32]byte]memoryOAuthCode),
	}
}

// PutMCPOAuthClient stores one registered client.
func (store *memoryMCPOAuthStore) PutMCPOAuthClient(_ context.Context, record persistence.MCPOAuthClientRecord) error {
	store.clients[record.ID] = record
	return nil
}

// MCPOAuthClient loads one registered client.
func (store *memoryMCPOAuthStore) MCPOAuthClient(_ context.Context, id string) (persistence.MCPOAuthClientRecord, error) {
	client, ok := store.clients[id]
	if !ok {
		return persistence.MCPOAuthClientRecord{}, persistence.ErrNotFound
	}
	return client, nil
}

// PutMCPOAuthRequest stores one pending authorization request.
func (store *memoryMCPOAuthStore) PutMCPOAuthRequest(_ context.Context, record persistence.MCPOAuthRequestRecord) error {
	store.requests[record.ID] = memoryOAuthRequest{record: record}
	return nil
}

// MCPOAuthRequest loads one pending request view.
func (store *memoryMCPOAuthStore) MCPOAuthRequest(_ context.Context, id string) (persistence.MCPOAuthRequestView, error) {
	req, ok := store.requests[id]
	if !ok {
		return persistence.MCPOAuthRequestView{}, persistence.ErrNotFound
	}
	return persistence.MCPOAuthRequestView{
		ID:             req.record.ID,
		ClientID:       req.record.ClientID,
		ClientName:     store.clients[req.record.ClientID].ClientName,
		RedirectURI:    req.record.RedirectURI,
		RequestedWrite: req.record.RequestedWrite,
		ExpiresAt:      req.record.ExpiresAt,
		ConsumedAt:     req.consumedAt,
		CreatedAt:      req.record.CreatedAt,
	}, nil
}

// ApproveMCPOAuthRequest creates one grant and single-use code.
func (store *memoryMCPOAuthStore) ApproveMCPOAuthRequest(_ context.Context, write persistence.MCPOAuthApprovalWrite) (persistence.MCPOAuthApprovalResult, error) {
	req, ok := store.requests[write.RequestID]
	if !ok {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrNotFound
	}
	now := write.Now
	req.consumedAt = &now
	store.requests[write.RequestID] = req
	store.grants[write.GrantID] = memoryOAuthGrant{
		record: persistence.MCPOAuthGrantRecord{
			ID:                write.GrantID,
			ClientID:          req.record.ClientID,
			ClientName:        store.clients[req.record.ClientID].ClientName,
			ProjectID:         write.ProjectID,
			AllowWrites:       write.AllowWrites,
			ApprovedByActorID: write.ApprovedByActorID,
			CreatedAt:         now,
		},
	}
	store.codes[write.CodeHash] = memoryOAuthCode{
		grantID:       write.GrantID,
		clientID:      req.record.ClientID,
		redirectURI:   req.record.RedirectURI,
		codeChallenge: req.record.CodeChallenge,
		resource:      req.record.Resource,
		expiresAt:     write.CodeExpiresAt,
	}
	return persistence.MCPOAuthApprovalResult{
		GrantID:     write.GrantID,
		RedirectURI: req.record.RedirectURI,
		State:       req.record.State,
	}, nil
}

// DenyMCPOAuthRequest consumes one request without creating a grant.
func (store *memoryMCPOAuthStore) DenyMCPOAuthRequest(_ context.Context, id string, now time.Time) (persistence.MCPOAuthDenyResult, error) {
	req, ok := store.requests[id]
	if !ok {
		return persistence.MCPOAuthDenyResult{}, persistence.ErrNotFound
	}
	req.consumedAt = &now
	store.requests[id] = req
	return persistence.MCPOAuthDenyResult{RedirectURI: req.record.RedirectURI, State: req.record.State}, nil
}

// ConsumeMCPOAuthCode consumes a code and persists initial token hashes.
func (store *memoryMCPOAuthStore) ConsumeMCPOAuthCode(_ context.Context, exchange persistence.MCPOAuthCodeExchange) (persistence.MCPOAuthGrantRecord, error) {
	code, ok := store.codes[exchange.CodeHash]
	if !ok {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if code.usedAt != nil {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthReplayed
	}
	if code.clientID != exchange.ClientID || code.redirectURI != exchange.RedirectURI ||
		subtle.ConstantTimeCompare([]byte(code.codeChallenge), []byte(exchange.CodeChallenge)) != 1 {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	now := exchange.Now
	code.usedAt = &now
	store.codes[exchange.CodeHash] = code
	grant := store.grants[code.grantID]
	ah := exchange.AccessTokenHash
	ae := exchange.AccessTokenExpiresAt
	rh := exchange.RefreshTokenHash
	re := exchange.RefreshTokenExpires
	grant.accessHash = &ah
	grant.accessExpiresAt = &ae
	grant.refreshHash = &rh
	grant.refreshExpiresAt = &re
	store.grants[code.grantID] = grant
	return grant.record, nil
}

// RotateMCPOAuthRefreshToken rotates one refresh token.
func (store *memoryMCPOAuthStore) RotateMCPOAuthRefreshToken(_ context.Context, write persistence.MCPOAuthRefreshWrite) (persistence.MCPOAuthGrantRecord, error) {
	grant, ok := store.grants[write.GrantID]
	if !ok || grant.record.RevokedAt != nil || grant.refreshHash == nil || grant.record.ClientID != write.ClientID {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if subtle.ConstantTimeCompare(grant.refreshHash[:], write.PresentedRefreshHash[:]) != 1 {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	prev := *grant.refreshHash
	ah := write.NewAccessTokenHash
	ae := write.NewAccessTokenExpiresAt
	rh := write.NewRefreshTokenHash
	re := write.NewRefreshTokenExpires
	grant.previousRefreshHash = &prev
	grant.accessHash = &ah
	grant.accessExpiresAt = &ae
	grant.refreshHash = &rh
	grant.refreshExpiresAt = &re
	store.grants[write.GrantID] = grant
	return grant.record, nil
}

// AuthenticateMCPOAuthAccessToken validates one access token hash.
func (store *memoryMCPOAuthStore) AuthenticateMCPOAuthAccessToken(_ context.Context, grantID string, hash [32]byte, now time.Time) (persistence.MCPOAuthGrantRecord, error) {
	grant, ok := store.grants[grantID]
	if !ok || grant.record.RevokedAt != nil || grant.accessHash == nil {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	if subtle.ConstantTimeCompare(grant.accessHash[:], hash[:]) != 1 || !grant.accessExpiresAt.After(now) {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
	}
	return grant.record, nil
}

// RevokeMCPOAuthGrantByToken revokes the matching grant.
func (store *memoryMCPOAuthStore) RevokeMCPOAuthGrantByToken(_ context.Context, grantID, clientID string, hash [32]byte, now time.Time) error {
	grant, ok := store.grants[grantID]
	if !ok || grant.record.ClientID != clientID {
		return nil
	}
	if (grant.accessHash != nil && subtle.ConstantTimeCompare(grant.accessHash[:], hash[:]) == 1) ||
		(grant.refreshHash != nil && subtle.ConstantTimeCompare(grant.refreshHash[:], hash[:]) == 1) {
		grant.record.RevokedAt = &now
		grant.accessHash = nil
		grant.refreshHash = nil
		store.grants[grantID] = grant
	}
	return nil
}

// MCPOAuthGrants returns stored grants.
func (store *memoryMCPOAuthStore) MCPOAuthGrants(_ context.Context, _ string) (persistence.MCPOAuthGrantPage, error) {
	return persistence.MCPOAuthGrantPage{}, nil
}

// RevokeMCPOAuthGrant revokes one grant by ID.
func (store *memoryMCPOAuthStore) RevokeMCPOAuthGrant(_ context.Context, grantID string, now time.Time) (persistence.MCPOAuthGrantSummary, error) {
	grant, ok := store.grants[grantID]
	if !ok {
		return persistence.MCPOAuthGrantSummary{}, persistence.ErrNotFound
	}
	grant.record.RevokedAt = &now
	grant.accessHash = nil
	grant.refreshHash = nil
	store.grants[grantID] = grant
	return persistence.MCPOAuthGrantSummary{ID: grant.record.ID, RevokedAt: &now}, nil
}

// TestMCPOAuthEndToEndFlow verifies discovery, WWW-Authenticate challenge, DCR, PKCE exchange, /mcp tool calls, and revocation.
func TestMCPOAuthEndToEndFlow(t *testing.T) {
	t.Parallel()

	oauthStore := newMemoryMCPOAuthStore()
	oauthService, err := auth.NewMCPOAuthService(oauthStore, "https://iap.example.com")
	if err != nil {
		t.Fatalf("NewMCPOAuthService() error = %v", err)
	}
	oauthHandler, err := NewOAuthHandler(OAuthOptions{
		Service:   oauthService,
		PublicURL: "https://iap.example.com",
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewOAuthHandler() error = %v", err)
	}

	mcpHandler, err := NewHandler(Options{
		Authentication:           fakeAuthenticator{},
		OAuthAuthentication:      oauthService,
		OAuthResourceMetadataURL: oauthHandler.ResourceMetadataURL(),
		ControlPlane:             newTestControlPlane(&fakeOperationsStore{}),
		BodyLimit:                1 << 20,
		Version:                  "test",
		Logger:                   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	// 1. Unauthenticated /mcp returns WWW-Authenticate with resource_metadata.
	unauthRec := httptest.NewRecorder()
	mcpHandler.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodPost, Path, strings.NewReader(`{}`)))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /mcp status = %d, want 401", unauthRec.Code)
	}
	wantChallenge := `Bearer realm="iapstack-mcp", resource_metadata="https://iap.example.com/.well-known/oauth-protected-resource"`
	if got := unauthRec.Header().Get("WWW-Authenticate"); got != wantChallenge {
		t.Fatalf("WWW-Authenticate = %q, want %q", got, wantChallenge)
	}

	// 2. Discovery endpoints advertise issuer and endpoints derived solely from IAPSTACK_PUBLIC_URL.
	prmRec := httptest.NewRecorder()
	oauthHandler.ServeHTTP(prmRec, httptest.NewRequest(http.MethodGet, OAuthProtectedResourcePath, nil))
	if prmRec.Code != http.StatusOK || !strings.Contains(prmRec.Body.String(), `"resource":"https://iap.example.com/mcp"`) {
		t.Fatalf("protected resource metadata = %d %s", prmRec.Code, prmRec.Body.String())
	}
	asRec := httptest.NewRecorder()
	oauthHandler.ServeHTTP(asRec, httptest.NewRequest(http.MethodGet, OAuthAuthorizationServerPath, nil))
	if asRec.Code != http.StatusOK || !strings.Contains(asRec.Body.String(), `"registration_endpoint":"https://iap.example.com/oauth/register"`) {
		t.Fatalf("authorization server metadata = %d %s", asRec.Code, asRec.Body.String())
	}

	// 3. Dynamic Client Registration.
	regBody := `{"client_name":"Hosted Chat","redirect_uris":["https://chat.example.com/oauth/cb"]}`
	regRec := httptest.NewRecorder()
	regReq := httptest.NewRequest(http.MethodPost, OAuthRegisterPath, strings.NewReader(regBody))
	regReq.RemoteAddr = "203.0.113.10:12345"
	oauthHandler.ServeHTTP(regRec, regReq)
	if regRec.Code != http.StatusCreated {
		t.Fatalf("register status = %d %s", regRec.Code, regRec.Body.String())
	}
	var regResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(regRec.Body.Bytes(), &regResp); err != nil || regResp.ClientID == "" {
		t.Fatalf("register decode = %v %s", err, regRec.Body.String())
	}

	// 4. Authorize redirects to dashboard consent.
	verifier := "mcp-oauth-pkce-verifier-with-more-than-forty-three-characters-001"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	authQuery := url.Values{
		"response_type":         {"code"},
		"client_id":             {regResp.ClientID},
		"redirect_uri":          {"https://chat.example.com/oauth/cb"},
		"scope":                 {"mcp:read"},
		"state":                 {"state-xyz"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {"https://iap.example.com/mcp"},
	}
	authRec := httptest.NewRecorder()
	oauthHandler.ServeHTTP(authRec, httptest.NewRequest(http.MethodGet, OAuthAuthorizePath+"?"+authQuery.Encode(), nil))
	if authRec.Code != http.StatusSeeOther {
		t.Fatalf("authorize status = %d %s", authRec.Code, authRec.Body.String())
	}
	consentLocation := authRec.Header().Get("Location")
	if !strings.HasPrefix(consentLocation, "/dashboard/?oauth_request=") {
		t.Fatalf("authorize Location = %q", consentLocation)
	}
	requestID := strings.TrimPrefix(consentLocation, "/dashboard/?oauth_request=")

	// 5. Administrator approves in dashboard for project-1 (read-only).
	decision, err := oauthService.ApproveRequest(context.Background(), requestID, core.ProjectID("project-1"), false, "account:u1:admin")
	if err != nil {
		t.Fatalf("ApproveRequest() error = %v", err)
	}
	callbackURL, err := url.Parse(decision.RedirectURL)
	if err != nil {
		t.Fatalf("url.Parse(callback) error = %v", err)
	}
	code := callbackURL.Query().Get("code")

	// 6. Exchange authorization code for access and refresh tokens.
	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {regResp.ClientID},
		"code":          {code},
		"redirect_uri":  {"https://chat.example.com/oauth/cb"},
		"code_verifier": {verifier},
		"resource":      {"https://iap.example.com/mcp"},
	}
	tokRec := httptest.NewRecorder()
	tokReq := httptest.NewRequest(http.MethodPost, OAuthTokenPath, strings.NewReader(tokenForm.Encode()))
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokReq.RemoteAddr = "203.0.113.10:12346"
	oauthHandler.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("token status = %d %s", tokRec.Code, tokRec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokResp); err != nil || tokResp.AccessToken == "" {
		t.Fatalf("token decode = %v %s", err, tokRec.Body.String())
	}

	// 7. Call /mcp with the OAuth access token: tools/list should succeed and hide write tools.
	listReqBody := []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	mcpRec := httptest.NewRecorder()
	mcpReq := httptest.NewRequest(http.MethodPost, Path, bytes.NewReader(listReqBody))
	mcpReq.Header.Set("Content-Type", "application/json")
	mcpReq.Header.Set("Accept", "application/json, text/event-stream")
	mcpReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpHandler.ServeHTTP(mcpRec, mcpReq)
	if mcpRec.Code != http.StatusOK {
		t.Fatalf("MCP tools/list with OAuth token = %d %s", mcpRec.Code, mcpRec.Body.String())
	}
	if !strings.Contains(mcpRec.Body.String(), "list_projects") || strings.Contains(mcpRec.Body.String(), "create_manual_grant") {
		t.Fatalf("read-only OAuth grant saw unexpected tools: %s", mcpRec.Body.String())
	}

	// 8. Revoke via RFC 7009 and confirm immediate 401 on /mcp.
	revokeForm := url.Values{
		"client_id": {regResp.ClientID},
		"token":     {tokResp.AccessToken},
	}
	revRec := httptest.NewRecorder()
	revReq := httptest.NewRequest(http.MethodPost, OAuthRevokePath, strings.NewReader(revokeForm.Encode()))
	revReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	revReq.RemoteAddr = "203.0.113.10:12347"
	oauthHandler.ServeHTTP(revRec, revReq)
	if revRec.Code != http.StatusOK {
		t.Fatalf("revoke status = %d %s", revRec.Code, revRec.Body.String())
	}
	afterRevokeRec := httptest.NewRecorder()
	afterRevokeReq := httptest.NewRequest(http.MethodPost, Path, bytes.NewReader(listReqBody))
	afterRevokeReq.Header.Set("Content-Type", "application/json")
	afterRevokeReq.Header.Set("Accept", "application/json, text/event-stream")
	afterRevokeReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	mcpHandler.ServeHTTP(afterRevokeRec, afterRevokeReq)
	if afterRevokeRec.Code != http.StatusUnauthorized {
		t.Fatalf("MCP after revoke = %d, want 401", afterRevokeRec.Code)
	}
}

// TestMCPOAuthAuthorizeRateLimit verifies /oauth/authorize enforces per-caller rate limits with 429 and Retry-After.
func TestMCPOAuthAuthorizeRateLimit(t *testing.T) {
	t.Parallel()

	oauthStore := newMemoryMCPOAuthStore()
	oauthService, err := auth.NewMCPOAuthService(oauthStore, "https://iap.example.com")
	if err != nil {
		t.Fatalf("NewMCPOAuthService() error = %v", err)
	}
	oauthHandler, err := NewOAuthHandler(OAuthOptions{
		Service:   oauthService,
		PublicURL: "https://iap.example.com",
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("NewOAuthHandler() error = %v", err)
	}

	for attempt := 0; attempt < oauthAuthorizePerIPLimit; attempt++ {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, OAuthAuthorizePath+"?response_type=code", nil)
		req.RemoteAddr = "203.0.113.55:12345"
		oauthHandler.ServeHTTP(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d unexpectedly rate-limited", attempt+1)
		}
	}

	limitedRec := httptest.NewRecorder()
	limitedReq := httptest.NewRequest(http.MethodGet, OAuthAuthorizePath+"?response_type=code", nil)
	limitedReq.RemoteAddr = "203.0.113.55:12346"
	oauthHandler.ServeHTTP(limitedRec, limitedReq)
	if limitedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("rate-limited /oauth/authorize status = %d, want 429", limitedRec.Code)
	}
	if limitedRec.Header().Get("Retry-After") != "60" {
		t.Fatalf("Retry-After = %q, want 60", limitedRec.Header().Get("Retry-After"))
	}
}
