package postgres_test

import (
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
	"github.com/imariman/iapstack/internal/persistence/postgres"
)

// sha256Array returns the fixed-size SHA-256 digest of value for OAuth persistence fixtures.
func sha256Array(value string) [32]byte {
	return sha256.Sum256([]byte(value))
}

// TestMCPOAuthStoreLifecycle verifies DCR client persistence, consent approve and deny,
// single-use authorization code exchange and replay revocation, refresh token rotation
// and replay revocation, access token verification, and idempotent grant revocation.
func TestMCPOAuthStoreLifecycle(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	store := openRepositoryStore(t, database.ctx)
	now := time.Now().UTC().Truncate(time.Microsecond)

	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		return repository.PutProject(database.ctx, core.ProjectID("proj-oauth"))
	}); err != nil {
		t.Fatalf("PutProject() error = %v", err)
	}

	client := persistence.MCPOAuthClientRecord{
		ID:           "client-01",
		ClientName:   "Claude Web",
		RedirectURIs: []string{"https://claude.ai/api/mcp/auth_callback"},
		CreatedAt:    now,
	}
	if err := store.PutMCPOAuthClient(database.ctx, client); err != nil {
		t.Fatalf("PutMCPOAuthClient() error = %v", err)
	}
	loadedClient, err := store.MCPOAuthClient(database.ctx, client.ID)
	if err != nil {
		t.Fatalf("MCPOAuthClient() error = %v", err)
	}
	if loadedClient.ClientName != client.ClientName || len(loadedClient.RedirectURIs) != 1 || loadedClient.RedirectURIs[0] != client.RedirectURIs[0] {
		t.Fatalf("MCPOAuthClient() = %#v, want %#v", loadedClient, client)
	}

	// Verify deny path consumes a pending request without creating a grant.
	denyRequest := persistence.MCPOAuthRequestRecord{
		ID:             "aaaaaaaaaaaaaaaaaaaaaaaa",
		ClientID:       client.ID,
		RedirectURI:    client.RedirectURIs[0],
		CodeChallenge:  "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		RequestedWrite: false,
		State:          "deny-state",
		Resource:       "https://iap.example.com/mcp",
		ExpiresAt:      now.Add(10 * time.Minute),
		CreatedAt:      now,
	}
	if err := store.PutMCPOAuthRequest(database.ctx, denyRequest); err != nil {
		t.Fatalf("PutMCPOAuthRequest(deny) error = %v", err)
	}
	denyResult, err := store.DenyMCPOAuthRequest(database.ctx, denyRequest.ID, now.Add(time.Second))
	if err != nil {
		t.Fatalf("DenyMCPOAuthRequest() error = %v", err)
	}
	if denyResult.RedirectURI != denyRequest.RedirectURI || denyResult.State != denyRequest.State {
		t.Fatalf("DenyMCPOAuthRequest() = %#v", denyResult)
	}
	if _, err := store.DenyMCPOAuthRequest(database.ctx, denyRequest.ID, now.Add(2*time.Second)); !errors.Is(err, persistence.ErrMCPOAuthConsumed) {
		t.Fatalf("second DenyMCPOAuthRequest() error = %v, want ErrMCPOAuthConsumed", err)
	}

	// Verify approve -> consume code -> authenticate -> rotate refresh -> replay revocation.
	requestRecord := persistence.MCPOAuthRequestRecord{
		ID:             "0123456789abcdef01234567",
		ClientID:       client.ID,
		RedirectURI:    client.RedirectURIs[0],
		CodeChallenge:  "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM",
		RequestedWrite: true,
		State:          "state-1",
		Resource:       "https://iap.example.com/mcp",
		ExpiresAt:      now.Add(10 * time.Minute),
		CreatedAt:      now,
	}
	if err := store.PutMCPOAuthRequest(database.ctx, requestRecord); err != nil {
		t.Fatalf("PutMCPOAuthRequest() error = %v", err)
	}
	loadedRequest, err := store.MCPOAuthRequest(database.ctx, requestRecord.ID)
	if err != nil {
		t.Fatalf("MCPOAuthRequest() error = %v", err)
	}
	if loadedRequest.ClientName != client.ClientName || !loadedRequest.RequestedWrite {
		t.Fatalf("MCPOAuthRequest() = %#v", loadedRequest)
	}

	codeHash := sha256Array("code-1")
	approvalWrite := persistence.MCPOAuthApprovalWrite{
		RequestID:         requestRecord.ID,
		GrantID:           "grant001",
		ProjectID:         core.ProjectID("proj-oauth"),
		AllowWrites:       true,
		ApprovedByActorID: "account:acc-1:alice",
		CodeHash:          codeHash,
		CodeExpiresAt:     now.Add(2 * time.Minute),
		Now:               now,
	}
	approvalResult, err := store.ApproveMCPOAuthRequest(database.ctx, approvalWrite)
	if err != nil {
		t.Fatalf("ApproveMCPOAuthRequest() error = %v", err)
	}
	if approvalResult.GrantID != approvalWrite.GrantID || approvalResult.State != requestRecord.State {
		t.Fatalf("ApproveMCPOAuthRequest() = %#v", approvalResult)
	}
	if _, err := store.ApproveMCPOAuthRequest(database.ctx, approvalWrite); !errors.Is(err, persistence.ErrMCPOAuthConsumed) {
		t.Fatalf("second ApproveMCPOAuthRequest() error = %v, want ErrMCPOAuthConsumed", err)
	}

	consumedGrant, err := store.ConsumeMCPOAuthCode(database.ctx, persistence.MCPOAuthCodeExchange{
		CodeHash:             codeHash,
		ClientID:             client.ID,
		RedirectURI:          requestRecord.RedirectURI,
		CodeChallenge:        requestRecord.CodeChallenge,
		Resource:             requestRecord.Resource,
		AccessTokenHash:      sha256Array("access-1"),
		AccessTokenExpiresAt: now.Add(time.Hour),
		RefreshTokenHash:     sha256Array("refresh-1"),
		RefreshTokenExpires:  now.Add(30 * 24 * time.Hour),
		Now:                  now.Add(time.Second),
	})
	if err != nil {
		t.Fatalf("ConsumeMCPOAuthCode() error = %v", err)
	}
	if consumedGrant.ID != approvalWrite.GrantID || !consumedGrant.AllowWrites {
		t.Fatalf("ConsumeMCPOAuthCode() grant = %#v", consumedGrant)
	}

	authenticated, err := store.AuthenticateMCPOAuthAccessToken(database.ctx, approvalWrite.GrantID, sha256Array("access-1"), now.Add(6*time.Minute))
	if err != nil {
		t.Fatalf("AuthenticateMCPOAuthAccessToken() error = %v", err)
	}
	if authenticated.ProjectID != core.ProjectID("proj-oauth") || !authenticated.AllowWrites {
		t.Fatalf("AuthenticateMCPOAuthAccessToken() = %#v", authenticated)
	}

	rotated, err := store.RotateMCPOAuthRefreshToken(database.ctx, persistence.MCPOAuthRefreshWrite{
		GrantID:                 approvalWrite.GrantID,
		ClientID:                client.ID,
		PresentedRefreshHash:    sha256Array("refresh-1"),
		NewAccessTokenHash:      sha256Array("access-2"),
		NewAccessTokenExpiresAt: now.Add(70 * time.Minute),
		NewRefreshTokenHash:     sha256Array("refresh-2"),
		NewRefreshTokenExpires:  now.Add(30 * 24 * time.Hour),
		Now:                     now.Add(10 * time.Minute),
	})
	if err != nil {
		t.Fatalf("RotateMCPOAuthRefreshToken() error = %v", err)
	}
	if rotated.ID != approvalWrite.GrantID {
		t.Fatalf("RotateMCPOAuthRefreshToken() = %#v", rotated)
	}

	// Replaying the superseded refresh token must revoke the grant immediately.
	if _, err := store.RotateMCPOAuthRefreshToken(database.ctx, persistence.MCPOAuthRefreshWrite{
		GrantID:                 approvalWrite.GrantID,
		ClientID:                client.ID,
		PresentedRefreshHash:    sha256Array("refresh-1"),
		NewAccessTokenHash:      sha256Array("access-3"),
		NewAccessTokenExpiresAt: now.Add(71 * time.Minute),
		NewRefreshTokenHash:     sha256Array("refresh-3"),
		NewRefreshTokenExpires:  now.Add(30 * 24 * time.Hour),
		Now:                     now.Add(11 * time.Minute),
	}); !errors.Is(err, persistence.ErrMCPOAuthReplayed) {
		t.Fatalf("replayed RotateMCPOAuthRefreshToken() error = %v, want ErrMCPOAuthReplayed", err)
	}
	if _, err := store.AuthenticateMCPOAuthAccessToken(database.ctx, approvalWrite.GrantID, sha256Array("access-2"), now.Add(12*time.Minute)); !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("AuthenticateMCPOAuthAccessToken() after replay revocation error = %v, want ErrNotFound", err)
	}

	page, err := store.MCPOAuthGrants(database.ctx, "")
	if err != nil {
		t.Fatalf("MCPOAuthGrants() error = %v", err)
	}
	if len(page.Grants) != 1 || page.Grants[0].ID != approvalWrite.GrantID || page.Grants[0].RevokedAt == nil {
		t.Fatalf("MCPOAuthGrants() = %#v", page.Grants)
	}
	revokedSummary, err := store.RevokeMCPOAuthGrant(database.ctx, approvalWrite.GrantID, now.Add(15*time.Minute))
	if err != nil {
		t.Fatalf("RevokeMCPOAuthGrant() idempotent error = %v", err)
	}
	if revokedSummary.RevokedAt == nil {
		t.Fatalf("RevokeMCPOAuthGrant() RevokedAt = nil")
	}

	// Verify opportunistic pruning deletes abandoned clients older than 30 days while keeping clients with grants.
	staleClient := persistence.MCPOAuthClientRecord{
		ID:           "client-stale",
		ClientName:   "Abandoned Client",
		RedirectURIs: []string{"https://example.com/cb"},
		CreatedAt:    now.Add(-31 * 24 * time.Hour),
	}
	if err := store.PutMCPOAuthClient(database.ctx, staleClient); err != nil {
		t.Fatalf("PutMCPOAuthClient(stale) error = %v", err)
	}
	freshClient := persistence.MCPOAuthClientRecord{
		ID:           "client-fresh",
		ClientName:   "Fresh Client",
		RedirectURIs: []string{"https://example.com/cb"},
		CreatedAt:    now.Add(20 * time.Minute),
	}
	if err := store.PutMCPOAuthClient(database.ctx, freshClient); err != nil {
		t.Fatalf("PutMCPOAuthClient(fresh) error = %v", err)
	}
	if _, err := store.MCPOAuthClient(database.ctx, staleClient.ID); !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("MCPOAuthClient(stale) error = %v, want ErrNotFound after pruning", err)
	}
	if _, err := store.MCPOAuthClient(database.ctx, client.ID); err != nil {
		t.Fatalf("MCPOAuthClient(active grant client) error = %v", err)
	}
}
