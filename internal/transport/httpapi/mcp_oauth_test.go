package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/imariman/iapstack/internal/auth"
	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
)

// apiMCPOAuthStore is a minimal in-memory MCPOAuthStore for admin HTTP handler tests.
type apiMCPOAuthStore struct {
	clients  map[string]persistence.MCPOAuthClientRecord
	requests map[string]apiOAuthReq
	grants   map[string]persistence.MCPOAuthGrantSummary
	projects map[core.ProjectID]bool
}

// apiOAuthReq holds one pending request for HTTP handler tests.
type apiOAuthReq struct {
	record     persistence.MCPOAuthRequestRecord
	consumedAt *time.Time
}

// PutMCPOAuthClient stores one client.
func (store *apiMCPOAuthStore) PutMCPOAuthClient(_ context.Context, record persistence.MCPOAuthClientRecord) error {
	store.clients[record.ID] = record
	return nil
}

// MCPOAuthClient loads one client.
func (store *apiMCPOAuthStore) MCPOAuthClient(_ context.Context, id string) (persistence.MCPOAuthClientRecord, error) {
	c, ok := store.clients[id]
	if !ok {
		return persistence.MCPOAuthClientRecord{}, persistence.ErrNotFound
	}
	return c, nil
}

// PutMCPOAuthRequest stores one request.
func (store *apiMCPOAuthStore) PutMCPOAuthRequest(_ context.Context, record persistence.MCPOAuthRequestRecord) error {
	store.requests[record.ID] = apiOAuthReq{record: record}
	return nil
}

// MCPOAuthRequest loads one request view.
func (store *apiMCPOAuthStore) MCPOAuthRequest(_ context.Context, id string) (persistence.MCPOAuthRequestView, error) {
	entry, ok := store.requests[id]
	if !ok {
		return persistence.MCPOAuthRequestView{}, persistence.ErrNotFound
	}
	return persistence.MCPOAuthRequestView{
		ID:             entry.record.ID,
		ClientID:       entry.record.ClientID,
		ClientName:     store.clients[entry.record.ClientID].ClientName,
		RedirectURI:    entry.record.RedirectURI,
		RequestedWrite: entry.record.RequestedWrite,
		ExpiresAt:      entry.record.ExpiresAt,
		ConsumedAt:     entry.consumedAt,
		CreatedAt:      entry.record.CreatedAt,
	}, nil
}

// ApproveMCPOAuthRequest approves one request and records one grant summary.
func (store *apiMCPOAuthStore) ApproveMCPOAuthRequest(_ context.Context, write persistence.MCPOAuthApprovalWrite) (persistence.MCPOAuthApprovalResult, error) {
	entry, ok := store.requests[write.RequestID]
	if !ok {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrNotFound
	}
	if entry.consumedAt != nil {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrMCPOAuthConsumed
	}
	if !store.projects[write.ProjectID] {
		return persistence.MCPOAuthApprovalResult{}, persistence.ErrNotFound
	}
	now := write.Now
	entry.consumedAt = &now
	store.requests[write.RequestID] = entry
	store.grants[write.GrantID] = persistence.MCPOAuthGrantSummary{
		ID:                write.GrantID,
		ClientID:          entry.record.ClientID,
		ClientName:        store.clients[entry.record.ClientID].ClientName,
		ProjectID:         write.ProjectID,
		AllowWrites:       write.AllowWrites,
		ApprovedByActorID: write.ApprovedByActorID,
		CreatedAt:         now,
	}
	return persistence.MCPOAuthApprovalResult{
		GrantID:     write.GrantID,
		RedirectURI: entry.record.RedirectURI,
		State:       entry.record.State,
	}, nil
}

// DenyMCPOAuthRequest marks one request denied.
func (store *apiMCPOAuthStore) DenyMCPOAuthRequest(_ context.Context, id string, now time.Time) (persistence.MCPOAuthDenyResult, error) {
	entry, ok := store.requests[id]
	if !ok {
		return persistence.MCPOAuthDenyResult{}, persistence.ErrNotFound
	}
	if entry.consumedAt != nil {
		return persistence.MCPOAuthDenyResult{}, persistence.ErrMCPOAuthConsumed
	}
	entry.consumedAt = &now
	store.requests[id] = entry
	return persistence.MCPOAuthDenyResult{RedirectURI: entry.record.RedirectURI, State: entry.record.State}, nil
}

// ConsumeMCPOAuthCode is unused by admin HTTP handlers.
func (store *apiMCPOAuthStore) ConsumeMCPOAuthCode(_ context.Context, _ persistence.MCPOAuthCodeExchange) (persistence.MCPOAuthGrantRecord, error) {
	return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
}

// RotateMCPOAuthRefreshToken is unused by admin HTTP handlers.
func (store *apiMCPOAuthStore) RotateMCPOAuthRefreshToken(_ context.Context, _ persistence.MCPOAuthRefreshWrite) (persistence.MCPOAuthGrantRecord, error) {
	return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
}

// AuthenticateMCPOAuthAccessToken is unused by admin HTTP handlers.
func (store *apiMCPOAuthStore) AuthenticateMCPOAuthAccessToken(_ context.Context, _ string, _ [32]byte, _ time.Time) (persistence.MCPOAuthGrantRecord, error) {
	return persistence.MCPOAuthGrantRecord{}, persistence.ErrNotFound
}

// RevokeMCPOAuthGrantByToken is unused by admin HTTP handlers.
func (store *apiMCPOAuthStore) RevokeMCPOAuthGrantByToken(_ context.Context, _, _ string, _ [32]byte, _ time.Time) error {
	return nil
}

// MCPOAuthGrants lists all grants in memory.
func (store *apiMCPOAuthStore) MCPOAuthGrants(_ context.Context, _ string) (persistence.MCPOAuthGrantPage, error) {
	grants := make([]persistence.MCPOAuthGrantSummary, 0, len(store.grants))
	for _, g := range store.grants {
		grants = append(grants, g)
	}
	return persistence.MCPOAuthGrantPage{Grants: grants}, nil
}

// RevokeMCPOAuthGrant idempotently revokes one grant.
func (store *apiMCPOAuthStore) RevokeMCPOAuthGrant(_ context.Context, id string, now time.Time) (persistence.MCPOAuthGrantSummary, error) {
	g, ok := store.grants[id]
	if !ok {
		return persistence.MCPOAuthGrantSummary{}, persistence.ErrNotFound
	}
	if g.RevokedAt == nil {
		t := now
		g.RevokedAt = &t
		store.grants[id] = g
	}
	return g, nil
}

// TestAdminMCPOAuthConsentAndGrants verifies admin consent inspection, approval, listing, and revocation.
func TestAdminMCPOAuthConsentAndGrants(t *testing.T) {
	t.Parallel()

	keyStore := &keyLifecycleStore{
		records:   make(map[string]persistence.APIKeyRecord),
		revokedAt: make(map[string]time.Time),
	}
	authentication, err := auth.NewService(keyStore, testBootstrapAdminKey, 4)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	keyring := newCustomerSessionTestKeyring(t)
	adminSessions, err := auth.NewAdminSessions(keyStore, keyring)
	if err != nil {
		t.Fatalf("NewAdminSessions() error = %v", err)
	}
	oauthStore := &apiMCPOAuthStore{
		clients:  make(map[string]persistence.MCPOAuthClientRecord),
		requests: make(map[string]apiOAuthReq),
		grants:   make(map[string]persistence.MCPOAuthGrantSummary),
		projects: map[core.ProjectID]bool{"proj-1": true},
	}
	oauthService, err := auth.NewMCPOAuthService(oauthStore, "https://iap.example.com")
	if err != nil {
		t.Fatalf("NewMCPOAuthService() error = %v", err)
	}
	api := &API{
		authentication: authentication,
		adminSessions:  adminSessions,
		mcpOAuth:       oauthService,
		bodyLimit:      1 << 20,
	}
	mux := http.NewServeMux()
	for _, route := range api.v1Routes() {
		mux.HandleFunc(route.Method+" "+serveMuxPath(route.Path), route.Handler)
	}

	client, err := oauthService.RegisterClient(context.Background(), auth.MCPOAuthClientRegistration{
		ClientName:   "Claude",
		RedirectURIs: []string{"https://claude.ai/cb"},
	})
	if err != nil {
		t.Fatalf("RegisterClient() error = %v", err)
	}
	sum := sha256.Sum256([]byte("verifier-that-is-at-least-forty-three-characters-long-123456"))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	requestID, err := oauthService.StartAuthorization(context.Background(), auth.MCPOAuthAuthorizeInput{
		ResponseType:        "code",
		ClientID:            client.ClientID,
		RedirectURI:         "https://claude.ai/cb",
		Scope:               "mcp:read mcp:write",
		State:               "s1",
		CodeChallenge:       challenge,
		CodeChallengeMethod: "S256",
	})
	if err != nil {
		t.Fatalf("StartAuthorization() error = %v", err)
	}

	// Bootstrap admin must be rejected on approve (no durable actor ID).
	bootReq := httptest.NewRequest(http.MethodPost, "/v1/admin/mcp-oauth/requests/"+requestID+"/approve",
		bytes.NewBufferString(`{"project_id":"proj-1","allow_writes":false}`))
	bootReq.Header.Set("Authorization", "Bearer "+testBootstrapAdminKey)
	bootRec := httptest.NewRecorder()
	mux.ServeHTTP(bootRec, bootReq)
	if bootRec.Code != http.StatusForbidden {
		t.Fatalf("bootstrap approve status = %d %s, want 403", bootRec.Code, bootRec.Body.String())
	}

	// Create stored admin key and approve the request.
	adminBearer, err := authentication.Create(context.Background(), auth.Principal{Role: persistence.APIKeyRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin) error = %v", err)
	}

	inspectReq := httptest.NewRequest(http.MethodGet, "/v1/admin/mcp-oauth/requests/"+requestID, nil)
	inspectReq.Header.Set("Authorization", "Bearer "+adminBearer)
	inspectRec := httptest.NewRecorder()
	mux.ServeHTTP(inspectRec, inspectReq)
	if inspectRec.Code != http.StatusOK || !strings.Contains(inspectRec.Body.String(), `"redirect_host":"claude.ai"`) {
		t.Fatalf("inspect request = %d %s", inspectRec.Code, inspectRec.Body.String())
	}

	approveReq := httptest.NewRequest(http.MethodPost, "/v1/admin/mcp-oauth/requests/"+requestID+"/approve",
		bytes.NewBufferString(`{"project_id":"proj-1","allow_writes":true}`))
	approveReq.Header.Set("Authorization", "Bearer "+adminBearer)
	approveReq.Header.Set("Content-Type", "application/json")
	approveRec := httptest.NewRecorder()
	mux.ServeHTTP(approveRec, approveReq)
	if approveRec.Code != http.StatusOK {
		t.Fatalf("approve status = %d %s", approveRec.Code, approveRec.Body.String())
	}
	var decision mcpOAuthDecisionResponse
	if err := json.Unmarshal(approveRec.Body.Bytes(), &decision); err != nil || decision.GrantID == "" || !strings.Contains(decision.RedirectURL, "code=") {
		t.Fatalf("approve body = %s", approveRec.Body.String())
	}

	// Second approve on the same request must return 409 conflict.
	dupReq := httptest.NewRequest(http.MethodPost, "/v1/admin/mcp-oauth/requests/"+requestID+"/approve",
		bytes.NewBufferString(`{"project_id":"proj-1","allow_writes":true}`))
	dupReq.Header.Set("Authorization", "Bearer "+adminBearer)
	dupReq.Header.Set("Content-Type", "application/json")
	dupRec := httptest.NewRecorder()
	mux.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusConflict {
		t.Fatalf("duplicate approve status = %d, want 409", dupRec.Code)
	}

	// List and revoke the grant.
	listReq := httptest.NewRequest(http.MethodGet, "/v1/admin/mcp-oauth/grants", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminBearer)
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), decision.GrantID) {
		t.Fatalf("list grants = %d %s", listRec.Code, listRec.Body.String())
	}

	revokeReq := httptest.NewRequest(http.MethodDelete, "/v1/admin/mcp-oauth/grants/"+decision.GrantID, nil)
	revokeReq.Header.Set("Authorization", "Bearer "+adminBearer)
	revokeRec := httptest.NewRecorder()
	mux.ServeHTTP(revokeRec, revokeReq)
	if revokeRec.Code != http.StatusOK || !strings.Contains(revokeRec.Body.String(), `"revoked_at"`) {
		t.Fatalf("revoke grant = %d %s", revokeRec.Code, revokeRec.Body.String())
	}
}

// TestAdminMCPOAuthGrantsReturnsNotFoundWhenDisabled verifies listAdminMCPOAuthGrants returns 404 when OAuth is off.
func TestAdminMCPOAuthGrantsReturnsNotFoundWhenDisabled(t *testing.T) {
	t.Parallel()

	keyStore := &keyLifecycleStore{
		records:   make(map[string]persistence.APIKeyRecord),
		revokedAt: make(map[string]time.Time),
	}
	authentication, err := auth.NewService(keyStore, testBootstrapAdminKey, 4)
	if err != nil {
		t.Fatalf("NewService() error = %v", err)
	}
	adminBearer, err := authentication.Create(context.Background(), auth.Principal{Role: persistence.APIKeyRoleAdmin})
	if err != nil {
		t.Fatalf("Create(admin) error = %v", err)
	}
	api := &API{
		authentication: authentication,
		bodyLimit:      1 << 20,
	}
	mux := http.NewServeMux()
	for _, route := range api.v1Routes() {
		mux.HandleFunc(route.Method+" "+serveMuxPath(route.Path), route.Handler)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/admin/mcp-oauth/grants", nil)
	req.Header.Set("Authorization", "Bearer "+adminBearer)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
		t.Fatalf("disabled list grants = %d %s, want 404 not_found", rec.Code, rec.Body.String())
	}
}
