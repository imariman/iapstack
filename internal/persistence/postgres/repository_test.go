package postgres_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
	"github.com/imariman/iapstack/internal/persistence/postgres"
	"github.com/imariman/iapstack/internal/protection"
	"github.com/imariman/iapstack/internal/validation"
)

const (
	// purchaseEvidenceKind identifies client purchase submissions in repository tests.
	purchaseEvidenceKind = "purchase_submission"
	// providerArtifactKind identifies authoritative provider responses in repository tests.
	providerArtifactKind = "provider_response"
	// repositoryContentType is the canonical JSON media type used by repository tests.
	repositoryContentType = "application/json"
	// repositoryEncryptionKeyID identifies the deterministic test protector key.
	repositoryEncryptionKeyID = "test-key"
	// repositoryCredentialKind identifies the logical application credential package.
	repositoryCredentialKind = "server_api"
	// repositoryCredentialSchemaVersion identifies the test provider credential format.
	repositoryCredentialSchemaVersion = 1
)

// purchaseWrites groups one coherent verification persistence graph for tests.
type purchaseWrites struct {
	evidence    persistence.EvidenceWrite
	artifact    persistence.ArtifactWrite
	observation persistence.ObservationWrite
	projection  persistence.EntitlementProjection
	outbox      persistence.OutboxEvent
}

// apiKeyRecord creates one deterministic valid verifier record for lifecycle tests.
func apiKeyRecord(
	id string,
	role persistence.APIKeyRole,
	projectID core.ProjectID,
	applicationID core.ApplicationID,
	createdAt time.Time,
) persistence.APIKeyRecord {
	var salt [16]byte
	var hash [32]byte
	salt[0] = 1
	hash[0] = 1
	return persistence.APIKeyRecord{
		ID: id, Role: role, ProjectID: projectID, ApplicationID: applicationID,
		SecretSalt: salt, SecretHash: hash, CreatedAt: createdAt,
	}
}

// TestCredentialRepositoryOptimisticRotation verifies scoped reads, retries, and stale conflicts.
func TestCredentialRepositoryOptimisticRotation(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	created := putCredential(t, database.ctx, store, credentialWrite(fixture, "credential-v1", 0))
	if created.Revision != 1 {
		t.Fatalf("created credential revision = %d, want 1", created.Revision)
	}

	retried := putCredential(t, database.ctx, store, credentialWrite(fixture, "credential-v1", 0))
	if retried.Revision != created.Revision {
		t.Fatalf("retried credential revision = %d, want %d", retried.Revision, created.Revision)
	}
	conflictingCreate := credentialWrite(fixture, "credential-conflict", 0)
	err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		_, err := repository.PutCredential(database.ctx, conflictingCreate)
		return err
	})
	if !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("conflicting PutCredential() error = %v, want ErrConflict", err)
	}

	rotatedWrite := credentialWrite(fixture, "credential-v2", created.Revision)
	rotated := putCredential(t, database.ctx, store, rotatedWrite)
	if rotated.Revision != 2 || !rotated.UpdatedAt.After(rotated.CreatedAt) {
		t.Fatalf("rotated credential = %#v, want revision 2 with a later update", rotated)
	}
	retryWrite := rotatedWrite
	retryWrite.Payload.Ciphertext = []byte("different-randomized-ciphertext")
	retriedRotation := putCredential(t, database.ctx, store, retryWrite)
	if retriedRotation.Revision != rotated.Revision ||
		string(retriedRotation.Payload.Ciphertext) == string(retryWrite.Payload.Ciphertext) {
		t.Fatalf("retried rotated credential = %#v, want existing logical revision", retriedRotation)
	}

	staleWrite := credentialWrite(fixture, "credential-v3", created.Revision)
	err = store.Transact(database.ctx, func(repository persistence.Transaction) error {
		_, err := repository.PutCredential(database.ctx, staleWrite)
		return err
	})
	if !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("stale PutCredential() error = %v, want ErrConflict", err)
	}

	loaded := loadCredential(t, database.ctx, store, rotated.CredentialKey)
	if loaded.Revision != rotated.Revision || loaded.Payload.Fingerprint != rotated.Payload.Fingerprint {
		t.Fatalf("Credential() = %#v, want rotated revision", loaded)
	}
	crossProjectKey := rotated.CredentialKey
	crossProjectKey.ProjectID = "other-project"
	err = store.Transact(database.ctx, func(repository persistence.Transaction) error {
		_, err := repository.Credential(database.ctx, crossProjectKey)
		return err
	})
	if !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("cross-project Credential() error = %v, want ErrNotFound", err)
	}
	assertTableCount(t, database, "application_credentials", 1)
}

// TestAPIKeyLifecycleListsAndRevokesWithoutLosingFinalAdmin verifies secret-free metadata and lifecycle invariants.
func TestAPIKeyLifecycleListsAndRevokesWithoutLosingFinalAdmin(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	createdAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	records := []persistence.APIKeyRecord{
		apiKeyRecord("admin-key-1", persistence.APIKeyRoleAdmin, "", "", createdAt),
		apiKeyRecord("admin-key-2", persistence.APIKeyRoleAdmin, "", "", createdAt.Add(time.Minute)),
		apiKeyRecord("application-key-1", persistence.APIKeyRoleApplication,
			core.ProjectID(fixture.projectID), core.ApplicationID(fixture.applicationID), createdAt.Add(2*time.Minute)),
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		for _, record := range records {
			if err := repository.PutAPIKey(database.ctx, record); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("PutAPIKey() error = %v", err)
	}

	var listed persistence.APIKeyPage
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var err error
		listed, err = repository.APIKeys(database.ctx, "")
		return err
	}); err != nil {
		t.Fatalf("APIKeys() error = %v", err)
	}
	if len(listed.Keys) != len(records) || listed.Keys[0].ID != "application-key-1" || listed.NextPageToken != "" {
		t.Fatalf("APIKeys() = %#v, want three newest-first summaries", listed)
	}

	revokedAt := time.Now().UTC().Truncate(time.Microsecond)
	var revoked persistence.APIKeySummary
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var err error
		revoked, err = repository.RevokeAPIKey(database.ctx, "application-key-1", revokedAt)
		return err
	}); err != nil {
		t.Fatalf("RevokeAPIKey() application error = %v", err)
	}
	if revoked.RevokedAt == nil || !revoked.RevokedAt.Equal(revokedAt) {
		t.Fatalf("revoked application key = %#v, want revocation time %v", revoked, revokedAt)
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		_, err := repository.APIKey(database.ctx, "application-key-1")
		return err
	}); !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("revoked APIKey() error = %v, want ErrNotFound", err)
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		retried, err := repository.RevokeAPIKey(database.ctx, "application-key-1", revokedAt.Add(time.Hour))
		if err == nil && (retried.RevokedAt == nil || !retried.RevokedAt.Equal(revokedAt)) {
			t.Fatalf("retried RevokeAPIKey() = %#v, want original lifecycle", retried)
		}
		return err
	}); err != nil {
		t.Fatalf("retried RevokeAPIKey() error = %v", err)
	}

	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		_, err := repository.RevokeAPIKey(database.ctx, "admin-key-1", revokedAt)
		return err
	}); err != nil {
		t.Fatalf("RevokeAPIKey() first admin error = %v", err)
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		_, err := repository.RevokeAPIKey(database.ctx, "admin-key-2", revokedAt)
		return err
	}); !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("RevokeAPIKey() final admin error = %v, want ErrConflict", err)
	}
}

// TestAgentAPIKeyRoundTripsProjectScopeAndWriteFlag verifies agent keys store their project and write flag,
// require an existing project, and never count as administrators.
func TestAgentAPIKeyRoundTripsProjectScopeAndWriteFlag(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	createdAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	readOnly := apiKeyRecord("agent-key-1", persistence.APIKeyRoleAgent, core.ProjectID(fixture.projectID), "", createdAt)
	writer := apiKeyRecord("agent-key-2", persistence.APIKeyRoleAgent, core.ProjectID(fixture.projectID), "", createdAt.Add(time.Minute))
	writer.AllowWrites = true
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		if err := repository.PutAPIKey(database.ctx, readOnly); err != nil {
			return err
		}
		return repository.PutAPIKey(database.ctx, writer)
	}); err != nil {
		t.Fatalf("PutAPIKey() agent error = %v", err)
	}

	for _, expected := range []persistence.APIKeyRecord{readOnly, writer} {
		var loaded persistence.APIKeyRecord
		if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
			var err error
			loaded, err = repository.APIKey(database.ctx, expected.ID)
			return err
		}); err != nil {
			t.Fatalf("APIKey(%s) error = %v", expected.ID, err)
		}
		if loaded.Role != persistence.APIKeyRoleAgent || loaded.ProjectID != expected.ProjectID ||
			loaded.ApplicationID != "" || loaded.AllowWrites != expected.AllowWrites {
			t.Fatalf("APIKey(%s) = %#v, want agent scope with allow_writes %t", expected.ID, loaded, expected.AllowWrites)
		}
	}
	var listed persistence.APIKeyPage
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var err error
		listed, err = repository.APIKeys(database.ctx, "")
		return err
	}); err != nil {
		t.Fatalf("APIKeys() error = %v", err)
	}
	if len(listed.Keys) != 2 || listed.Keys[0].ID != writer.ID || !listed.Keys[0].AllowWrites ||
		listed.Keys[1].AllowWrites || listed.Keys[1].ProjectID != core.ProjectID(fixture.projectID) {
		t.Fatalf("APIKeys() = %#v, want both agent keys with their write flags", listed.Keys)
	}
	var hasAdmin bool
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var err error
		hasAdmin, err = repository.HasActiveAdminAPIKey(database.ctx)
		return err
	}); err != nil || hasAdmin {
		t.Fatalf("HasActiveAdminAPIKey() = %t, %v, want false with only agent keys", hasAdmin, err)
	}

	missingProject := apiKeyRecord("agent-key-3", persistence.APIKeyRoleAgent, "missing-project", "", createdAt)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		return repository.PutAPIKey(database.ctx, missingProject)
	}); !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("PutAPIKey() missing project error = %v, want ErrConflict", err)
	}
}

// TestHasActiveAdminAPIKeyIgnoresApplicationAndRevokedKeys verifies the predicate that retires bootstrap credentials.
func TestHasActiveAdminAPIKeyIgnoresApplicationAndRevokedKeys(t *testing.T) {
	// breakGlassRevokeAdministratorsSQL mirrors the documented recovery in docs/operations.md.
	const breakGlassRevokeAdministratorsSQL = `
BEGIN;
SELECT pg_advisory_xact_lock(5278588522471178564);
UPDATE api_keys
SET revoked_at = now()
WHERE role = 'admin'
  AND revoked_at IS NULL
RETURNING id, revoked_at;
COMMIT;
`
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	hasActiveAdmin := func() bool {
		t.Helper()
		var active bool
		if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
			var err error
			active, err = repository.HasActiveAdminAPIKey(database.ctx)
			return err
		}); err != nil {
			t.Fatalf("HasActiveAdminAPIKey() error = %v", err)
		}
		return active
	}
	putKey := func(record persistence.APIKeyRecord) {
		t.Helper()
		if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
			return repository.PutAPIKey(database.ctx, record)
		}); err != nil {
			t.Fatalf("PutAPIKey(%s) error = %v", record.ID, err)
		}
	}
	createdAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)

	if hasActiveAdmin() {
		t.Fatal("HasActiveAdminAPIKey() = true for an empty key table")
	}
	putKey(apiKeyRecord("application-key-1", persistence.APIKeyRoleApplication,
		core.ProjectID(fixture.projectID), core.ApplicationID(fixture.applicationID), createdAt))
	if hasActiveAdmin() {
		t.Fatal("HasActiveAdminAPIKey() = true with only an application key")
	}
	putKey(apiKeyRecord("admin-key-1", persistence.APIKeyRoleAdmin, "", "", createdAt.Add(time.Minute)))
	putKey(apiKeyRecord("admin-key-2", persistence.APIKeyRoleAdmin, "", "", createdAt.Add(2*time.Minute)))
	if !hasActiveAdmin() {
		t.Fatal("HasActiveAdminAPIKey() = false with two active administrator keys")
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		_, err := repository.RevokeAPIKey(database.ctx, "admin-key-1", time.Now().UTC())
		return err
	}); err != nil {
		t.Fatalf("RevokeAPIKey() first admin error = %v", err)
	}
	if !hasActiveAdmin() {
		t.Fatal("HasActiveAdminAPIKey() = false while one administrator key is still active")
	}

	if _, err := database.conn.Exec(database.ctx, breakGlassRevokeAdministratorsSQL); err != nil {
		t.Fatalf("documented break-glass revocation error = %v", err)
	}
	if hasActiveAdmin() {
		t.Fatal("HasActiveAdminAPIKey() = true after every administrator key was revoked")
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		_, err := repository.APIKey(database.ctx, "application-key-1")
		return err
	}); err != nil {
		t.Fatalf("break-glass revocation changed the application key: %v", err)
	}
}

// TestConcurrentAPIKeyRevocationPreservesOneAdmin verifies advisory locking across competing requests.
func TestConcurrentAPIKeyRevocationPreservesOneAdmin(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	store := openRepositoryStore(t, database.ctx)
	createdAt := time.Now().UTC().Add(-time.Hour)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		for _, id := range []string{"admin-key-1", "admin-key-2"} {
			if err := repository.PutAPIKey(database.ctx, apiKeyRecord(
				id, persistence.APIKeyRoleAdmin, "", "", createdAt,
			)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("PutAPIKey() error = %v", err)
	}

	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, id := range []string{"admin-key-1", "admin-key-2"} {
		workers.Add(1)
		go func(keyID string) {
			defer workers.Done()
			<-start
			results <- store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
				_, err := repository.RevokeAPIKey(database.ctx, keyID, time.Now().UTC())
				return err
			})
		}(id)
	}
	close(start)
	workers.Wait()
	close(results)
	successes, conflicts := 0, 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, persistence.ErrConflict):
			conflicts++
		default:
			t.Fatalf("concurrent RevokeAPIKey() error = %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent revocation outcomes = (%d success, %d conflict), want (1, 1)", successes, conflicts)
	}
	var activeAdministrators int
	if err := database.conn.QueryRow(database.ctx, `
		SELECT count(*) FROM api_keys WHERE role = 'admin' AND revoked_at IS NULL
	`).Scan(&activeAdministrators); err != nil {
		t.Fatalf("count active administrators: %v", err)
	}
	if activeAdministrators != 1 {
		t.Fatalf("active administrator count = %d, want 1", activeAdministrators)
	}
}

// TestOpenStoreValidatesURL verifies fail-fast pool configuration errors.
func TestOpenStoreValidatesURL(t *testing.T) {
	t.Parallel()

	if _, err := postgres.OpenStore(context.Background(), ""); !errors.Is(err, postgres.ErrDatabaseURLRequired) {
		t.Fatalf("OpenStore() error = %v, want ErrDatabaseURLRequired", err)
	}
	if _, err := postgres.OpenStore(context.Background(), "postgres://%zz"); !errors.Is(err, postgres.ErrInvalidDatabaseURL) {
		t.Fatalf("OpenStore() error = %v, want ErrInvalidDatabaseURL", err)
	}
}

// TestStorePingRejectsOutdatedSchema verifies readiness follows the exact embedded migration version.
func TestStorePingRejectsOutdatedSchema(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	store := openRepositoryStore(t, database.ctx)
	mustMigrateTo(t, database, postgres.LatestVersion-1)

	err := store.Ping(database.ctx)
	if !errors.Is(err, postgres.ErrSchemaVersionMismatch) {
		t.Fatalf("Ping() error = %v, want ErrSchemaVersionMismatch", err)
	}
}

// TestOpenStoreRejectsMissingRiverSchema verifies startup validates River migrations while
// ongoing readiness pings skip catalog-heavy River schema checks.
func TestOpenStoreRejectsMissingRiverSchema(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	store := openRepositoryStore(t, database.ctx)
	databaseURL := os.Getenv(testDatabaseURLKey)
	if err := postgres.RemoveRiver(database.ctx, databaseURL); err != nil {
		t.Fatalf("RemoveRiver() error = %v", err)
	}

	if err := store.Ping(database.ctx); err != nil {
		t.Fatalf("Ping() error = %v, want nil when PostgreSQL and schema_version are healthy", err)
	}
	if _, err := postgres.OpenStore(database.ctx, databaseURL); !errors.Is(err, postgres.ErrRiverSchemaVersionMismatch) {
		t.Fatalf("OpenStore() error = %v, want ErrRiverSchemaVersionMismatch", err)
	}
}

// TestCatalogRepositories verifies scoped application, customer, and product graph lookups.
func TestCatalogRepositories(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)

	err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		application, err := repository.Application(
			database.ctx,
			core.ProjectID(fixture.projectID),
			core.ApplicationID(fixture.applicationID),
		)
		if err != nil {
			return err
		}
		if application.Store.Provider != core.ProviderHuaweiAppGallery {
			t.Fatalf("application provider = %q, want %q", application.Store.Provider, core.ProviderHuaweiAppGallery)
		}

		customer, err := repository.CustomerByExternalID(
			database.ctx,
			core.ProjectID(fixture.projectID),
			"customer-external",
		)
		if err != nil {
			return err
		}
		if customer.ID != core.CustomerID(fixture.customerID) {
			t.Fatalf("customer ID = %q, want %q", customer.ID, fixture.customerID)
		}

		products, err := repository.CatalogProducts(
			database.ctx,
			core.ProjectID(fixture.projectID),
			core.ApplicationID(fixture.applicationID),
			[]core.ProviderProductID{core.ProviderProductID(fixture.providerProductID)},
		)
		if err != nil {
			return err
		}
		if len(products) != 1 || len(products[0].Entitlements) != 1 {
			t.Fatalf("catalog products = %#v, want one product with one entitlement", products)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() error = %v", err)
	}

	err = store.Transact(database.ctx, func(repository persistence.Transaction) error {
		_, err := repository.CatalogProducts(
			database.ctx,
			core.ProjectID(fixture.projectID),
			core.ApplicationID(fixture.applicationID),
			[]core.ProviderProductID{"unknown-product"},
		)
		return err
	})
	if !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("unknown CatalogProducts() error = %v, want ErrNotFound", err)
	}
}

// TestCatalogProductsReturnMappedProductWithNoGrants verifies a store product is not hidden when it grants nothing.
func TestCatalogProductsReturnMappedProductWithNoGrants(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	mustExec(t, database, `
		INSERT INTO products (id, project_id, kind)
		VALUES ('product-empty', $1, 'consumable')
	`, fixture.projectID)
	mustExec(t, database, `
		INSERT INTO store_products (project_id, application_id, product_id, provider_product_id)
		VALUES ($1, $2, 'product-empty', 'empty-provider-product')
	`, fixture.projectID, fixture.applicationID)
	store := openRepositoryStore(t, database.ctx)

	err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		products, err := repository.CatalogProducts(
			database.ctx,
			core.ProjectID(fixture.projectID),
			core.ApplicationID(fixture.applicationID),
			[]core.ProviderProductID{
				core.ProviderProductID(fixture.providerProductID),
				"empty-provider-product",
			},
		)
		if err != nil {
			return err
		}
		if len(products) != 2 {
			t.Fatalf("catalog products = %#v, want the granted product and the empty grant set", products)
		}
		if len(products[0].Entitlements) != 1 || products[0].Product.ID != core.ProductID(fixture.productID) {
			t.Fatalf("granted product = %#v", products[0])
		}
		if products[1].Product.ID != "product-empty" || products[1].Product.Kind != core.ProductKindConsumable ||
			len(products[1].Entitlements) != 0 || len(products[1].Product.EntitlementIDs) != 0 ||
			products[1].Mapping.ProviderID != "empty-provider-product" {
			t.Fatalf("empty grant product = %#v, want the mapping with no entitlements", products[1])
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Transact() error = %v", err)
	}
}

// TestAPIKeyPagesExposeKeysBeyondTheNewestPage verifies older keys stay listable and revocable.
func TestAPIKeyPagesExposeKeysBeyondTheNewestPage(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	store := openRepositoryStore(t, database.ctx)
	base := time.Now().UTC().Add(-400 * time.Minute).Truncate(time.Microsecond)
	const total = 201
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		for index := 0; index < total; index++ {
			createdAt := base.Add(time.Duration(index) * time.Minute)
			if index <= 1 {
				createdAt = base
			}
			id := fmt.Sprintf("key-%03d", index)
			if err := repository.PutAPIKey(database.ctx, apiKeyRecord(
				id, persistence.APIKeyRoleAdmin, "", "", createdAt,
			)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("PutAPIKey() error = %v", err)
	}

	var first persistence.APIKeyPage
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var err error
		first, err = repository.APIKeys(database.ctx, "")
		return err
	}); err != nil {
		t.Fatalf("APIKeys() first page error = %v", err)
	}
	if len(first.Keys) != 200 || first.Keys[0].ID != "key-200" || first.NextPageToken != "key-000" ||
		first.Keys[len(first.Keys)-1].ID != "key-000" {
		t.Fatalf("first page = %d keys, first %s, last %s, token %s",
			len(first.Keys), first.Keys[0].ID, first.Keys[len(first.Keys)-1].ID, first.NextPageToken)
	}

	var second persistence.APIKeyPage
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var err error
		second, err = repository.APIKeys(database.ctx, first.NextPageToken)
		return err
	}); err != nil {
		t.Fatalf("APIKeys() second page error = %v", err)
	}
	if len(second.Keys) != 1 || second.Keys[0].ID != "key-001" || second.NextPageToken != "" {
		t.Fatalf("second page = %#v, want key-001 and no further page", second)
	}
	revokedAt := time.Now().UTC().Truncate(time.Microsecond)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		revoked, err := repository.RevokeAPIKey(database.ctx, second.Keys[0].ID, revokedAt)
		if err != nil {
			return err
		}
		if revoked.RevokedAt == nil || !revoked.RevokedAt.Equal(revokedAt) {
			t.Fatalf("revoked older key = %#v", revoked)
		}
		return nil
	}); err != nil {
		t.Fatalf("RevokeAPIKey() older key error = %v", err)
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		_, err := repository.APIKeys(database.ctx, "missing-key")
		return err
	}); !errors.Is(err, validation.ErrInvalid) {
		t.Fatalf("APIKeys() invalid token error = %v, want ErrInvalid", err)
	}
}

// TestAdminQueryStoreReturnsBoundedSafeOverview verifies dashboard catalog and queue projections.
func TestAdminQueryStoreReturnsBoundedSafeOverview(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)

	projects, err := store.AdminProjects(database.ctx)
	if err != nil {
		t.Fatalf("AdminProjects() error = %v", err)
	}
	if len(projects) != 1 || projects[0].ID != core.ProjectID(fixture.projectID) {
		t.Fatalf("AdminProjects() = %#v, want seeded project", projects)
	}
	if projects[0].ApplicationCount != 1 || projects[0].CustomerCount != 1 || projects[0].ProductCount != 1 {
		t.Fatalf("AdminProjects() counts = %#v, want one application, customer, and product", projects[0])
	}

	overview, err := store.AdminProjectOverview(database.ctx, core.ProjectID(fixture.projectID), persistence.AdminRevenueQuery{})
	if err != nil {
		t.Fatalf("AdminProjectOverview() error = %v", err)
	}
	if len(overview.Applications) != 1 || overview.Applications[0].CredentialConfigured ||
		overview.Applications[0].CredentialRevision != 0 || overview.Applications[0].WebhookConfigured ||
		overview.Applications[0].WebhookRevision != 0 {
		t.Fatalf("overview applications = %#v, want one unconfigured application", overview.Applications)
	}
	if len(overview.Products) != 1 || len(overview.Products[0].EntitlementKeys) != 1 ||
		overview.Products[0].StoreMappingCount != 1 {
		t.Fatalf("overview products = %#v, want one fully mapped catalog product", overview.Products)
	}
	if len(overview.Customers) != 1 || overview.Customers[0].ExternalID != "customer-external" {
		t.Fatalf("overview customers = %#v, want seeded external customer", overview.Customers)
	}
	if len(overview.Queues) != 3 {
		t.Fatalf("overview queues = %#v, want three fixed queues", overview.Queues)
	}
	if len(overview.RecentTransactions) != 0 || len(overview.RecentWebhookEvents) != 0 {
		t.Fatalf("overview activity = (%#v, %#v), want empty activity", overview.RecentTransactions, overview.RecentWebhookEvents)
	}
	if overview.Analytics.WindowDays != 30 || len(overview.Analytics.DailyActivity) != 30 ||
		overview.Analytics.Revenue.Status != persistence.AdminRevenueSandboxOnly ||
		overview.Analytics.Revenue.RecognizedMinorUnits == nil ||
		*overview.Analytics.Revenue.RecognizedMinorUnits != 0 ||
		overview.Analytics.Revenue.ProductionApplicationCount != 0 ||
		overview.Analytics.Revenue.TestApplicationCount != 1 {
		t.Fatalf("overview analytics = %#v, want a zero-revenue 30-day sandbox window", overview.Analytics)
	}

	writes := newPurchaseWrites(t, fixture)
	observedAt := time.Now().UTC().Truncate(time.Second)
	writes.evidence.ReceivedAt = observedAt.Add(-2 * time.Minute)
	writes.observation.Observation.ObservedAt = observedAt
	writes.observation.Observation.OccurredAt = observedAt.Add(-time.Minute)
	writes.observation.Observation.EffectivePeriod = core.EffectivePeriod{StartsAt: observedAt.Add(-time.Minute)}
	writes.observation.Observation.Price = &core.PurchasePrice{Milliunits: 4990, Currency: "USD"}
	writes.projection.EffectivePeriod = writes.observation.Observation.EffectivePeriod
	writes.outbox.OccurredAt = observedAt
	writes.outbox.AvailableAt = observedAt
	persistPurchaseWrites(t, database.ctx, store, writes)

	active, err := store.AdminProjectOverview(database.ctx, core.ProjectID(fixture.projectID), persistence.AdminRevenueQuery{})
	if err != nil {
		t.Fatalf("active AdminProjectOverview() error = %v", err)
	}
	lastDay := active.Analytics.DailyActivity[len(active.Analytics.DailyActivity)-1]
	if active.Analytics.VerifiedCount != 1 || active.Analytics.AllowedCount != 1 ||
		active.Analytics.DeniedCount != 0 || active.Analytics.UnresolvedCount != 0 ||
		active.Analytics.ReversedCount != 0 || active.Analytics.ActiveEntitlementCount != 1 ||
		lastDay.Date != observedAt.Format(time.DateOnly) || lastDay.Verified != 1 || lastDay.Allowed != 1 {
		t.Fatalf("active analytics = %#v, last day = %#v, want one allowed verification", active.Analytics, lastDay)
	}
	if active.Analytics.SandboxValue.TransactionCount != 1 ||
		active.Analytics.SandboxValue.MissingPriceCount != 0 ||
		len(active.Analytics.SandboxValue.Amounts) != 1 ||
		active.Analytics.SandboxValue.Amounts[0].Milliunits != 4990 ||
		active.Analytics.SandboxValue.Amounts[0].Currency != "USD" {
		t.Fatalf("sandbox value = %#v, want one signed USD transaction", active.Analytics.SandboxValue)
	}
	if _, err := database.conn.Exec(database.ctx, `
		INSERT INTO application_credentials (
			project_id, application_id, kind, content_type, schema_version,
			payload_ciphertext, payload_fingerprint, encryption_key_id, revision
		) VALUES ($1, $2, 'huawei_server_api', 'application/json', 1,
			decode('01', 'hex'), decode(repeat('01', 32), 'hex'), 'test-key', 3)
	`, fixture.projectID, fixture.applicationID); err != nil {
		t.Fatalf("seed dashboard credential metadata: %v", err)
	}
	if _, err := database.conn.Exec(database.ctx, `
		INSERT INTO webhook_endpoints (
			project_id, application_id, url, secret_ciphertext,
			secret_fingerprint, encryption_key_id, revision
		) VALUES ($1, $2, 'https://example.com/iapstack', decode('01', 'hex'),
			decode(repeat('02', 32), 'hex'), 'test-key', 2)
	`, fixture.projectID, fixture.applicationID); err != nil {
		t.Fatalf("seed dashboard webhook metadata: %v", err)
	}
	configured, err := store.AdminProjectOverview(database.ctx, core.ProjectID(fixture.projectID), persistence.AdminRevenueQuery{})
	if err != nil {
		t.Fatalf("configured AdminProjectOverview() error = %v", err)
	}
	if !configured.Applications[0].CredentialConfigured || configured.Applications[0].CredentialRevision != 3 ||
		!configured.Applications[0].WebhookConfigured || configured.Applications[0].WebhookRevision != 2 {
		t.Fatalf("configured application = %#v, want credential revision 3 and webhook revision 2", configured.Applications[0])
	}
	if _, err := database.conn.Exec(database.ctx, `
		UPDATE applications SET environment = 'production' WHERE id = $1
	`, fixture.applicationID); err != nil {
		t.Fatalf("move dashboard application to production: %v", err)
	}
	production, err := store.AdminProjectOverview(database.ctx, core.ProjectID(fixture.projectID), persistence.AdminRevenueQuery{})
	if err != nil {
		t.Fatalf("production AdminProjectOverview() error = %v", err)
	}
	if production.Analytics.Revenue.Status != persistence.AdminRevenueStoreReportsRequired ||
		production.Analytics.Revenue.RecognizedMinorUnits != nil ||
		production.Analytics.Revenue.ProductionApplicationCount != 1 ||
		production.Analytics.Revenue.TestApplicationCount != 0 {
		t.Fatalf("production revenue = %#v, want store reports required without an estimate", production.Analytics.Revenue)
	}
	if production.Analytics.SandboxValue.TransactionCount != 0 ||
		len(production.Analytics.SandboxValue.Amounts) != 0 {
		t.Fatalf("production sandbox value = %#v, want no test transaction value", production.Analytics.SandboxValue)
	}

	_, err = store.AdminProjectOverview(database.ctx, "missing-project", persistence.AdminRevenueQuery{})
	if !errors.Is(err, persistence.ErrNotFound) {
		t.Fatalf("missing AdminProjectOverview() error = %v, want ErrNotFound", err)
	}
}

// TestPutProductNeverChangesAnExistingProduct verifies a stored product can be confirmed but not changed:
// a superset, a subset, another set, and another kind are all conflicts, and the stored set stays as it was.
func TestPutProductNeverChangesAnExistingProduct(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	projectID := core.ProjectID(fixture.projectID)
	seeded := core.EntitlementID(fixture.entitlementID)
	put := func(product core.Product) error {
		return store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
			return repository.PutProduct(database.ctx, product)
		})
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		return repository.PutEntitlementDefinition(database.ctx, core.Entitlement{
			ID: "entitlement-premium", ProjectID: projectID, Key: "premium",
		})
	}); err != nil {
		t.Fatalf("seed premium entitlement: %v", err)
	}
	stored := core.Product{
		ID: core.ProductID(fixture.productID), ProjectID: projectID, Kind: core.ProductKindNonConsumable,
		EntitlementIDs: []core.EntitlementID{seeded},
	}
	if err := put(stored); err != nil {
		t.Fatalf("PutProduct() identical product error = %v, want a confirmation", err)
	}
	for name, change := range map[string]func(*core.Product){
		"superset": func(product *core.Product) {
			product.EntitlementIDs = []core.EntitlementID{seeded, "entitlement-premium"}
		},
		"other set": func(product *core.Product) {
			product.EntitlementIDs = []core.EntitlementID{"entitlement-premium"}
		},
		"missing entitlement": func(product *core.Product) {
			product.EntitlementIDs = []core.EntitlementID{seeded, "entitlement-missing"}
		},
		"other kind": func(product *core.Product) { product.Kind = core.ProductKindSubscription },
	} {
		changed := stored
		change(&changed)
		if err := put(changed); !errors.Is(err, persistence.ErrConflict) {
			t.Fatalf("PutProduct() %s error = %v, want ErrConflict", name, err)
		}
	}
	rows, err := database.conn.Query(database.ctx, `
		SELECT entitlement_id FROM product_entitlements WHERE project_id = $1 AND product_id = $2
	`, fixture.projectID, fixture.productID)
	if err != nil {
		t.Fatalf("list product entitlements: %v", err)
	}
	defer rows.Close()
	var entitlementIDs []string
	for rows.Next() {
		var entitlementID string
		if err := rows.Scan(&entitlementID); err != nil {
			t.Fatalf("scan product entitlement: %v", err)
		}
		entitlementIDs = append(entitlementIDs, entitlementID)
	}
	if len(entitlementIDs) != 1 || entitlementIDs[0] != fixture.entitlementID {
		t.Fatalf("stored entitlement set = %v, want only %s", entitlementIDs, fixture.entitlementID)
	}
}

// TestPutProductSerializesExactEntitlementSets verifies that concurrent writers creating one new product
// cannot both commit divergent sets: one creates it and the other conflicts with the stored set.
func TestPutProductSerializesExactEntitlementSets(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	additional := []core.Entitlement{
		{ID: "entitlement-2", ProjectID: core.ProjectID(fixture.projectID), Key: "second"},
		{ID: "entitlement-3", ProjectID: core.ProjectID(fixture.projectID), Key: "third"},
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		for _, entitlement := range additional {
			if err := repository.PutEntitlementDefinition(database.ctx, entitlement); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed additional entitlements: %v", err)
	}

	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	results := make(chan error, 2)
	var workers sync.WaitGroup
	for _, entitlementID := range []core.EntitlementID{additional[0].ID, additional[1].ID} {
		workers.Add(1)
		go func(entitlementID core.EntitlementID) {
			defer workers.Done()
			results <- store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
				ready <- struct{}{}
				<-start
				return repository.PutProduct(database.ctx, core.Product{
					ID: "product-concurrent", ProjectID: core.ProjectID(fixture.projectID),
					Kind: core.ProductKindNonConsumable,
					EntitlementIDs: []core.EntitlementID{
						core.EntitlementID(fixture.entitlementID), entitlementID,
					},
				})
			})
		}(entitlementID)
	}
	<-ready
	<-ready
	close(start)
	workers.Wait()
	close(results)
	successes := 0
	conflicts := 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, persistence.ErrConflict):
			conflicts++
		default:
			t.Fatalf("concurrent PutProduct() error = %v", err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent PutProduct() outcomes = (%d success, %d conflict), want (1, 1)", successes, conflicts)
	}
	var storedCount int
	if err := database.conn.QueryRow(database.ctx, `
		SELECT count(*) FROM product_entitlements WHERE project_id = $1 AND product_id = 'product-concurrent'
	`, fixture.projectID).Scan(&storedCount); err != nil {
		t.Fatalf("count product entitlements: %v", err)
	}
	if storedCount != 2 {
		t.Fatalf("stored entitlement count = %d, want exact winning set of 2", storedCount)
	}
}

// TestTransactionalPurchasePersistence verifies atomic, idempotent, and isolated repository writes.
func TestTransactionalPurchasePersistence(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	writes := newPurchaseWrites(t, fixture)

	firstOutboxID, firstVersion, firstChanged := persistPurchaseWrites(t, database.ctx, store, writes)
	if firstOutboxID != writes.outbox.ID || firstVersion != 1 {
		t.Fatalf("first persistence result = (%q, %d), want (%q, 1)", firstOutboxID, firstVersion, writes.outbox.ID)
	}
	if !firstChanged {
		t.Fatal("first PutEntitlement() changed = false, want true")
	}

	writes.outbox.ID = "outbox-replayed-with-new-id"
	writes.evidence.ReceivedAt = writes.evidence.ReceivedAt.Add(time.Minute)
	writes.observation.Observation.ObservedAt = writes.observation.Observation.ObservedAt.Add(time.Minute)
	replayedOutboxID, replayedVersion, replayedChanged := persistPurchaseWrites(t, database.ctx, store, writes)
	if replayedOutboxID != firstOutboxID {
		t.Fatalf("replayed outbox ID = %q, want existing %q", replayedOutboxID, firstOutboxID)
	}
	if replayedVersion != firstVersion {
		t.Fatalf("replayed entitlement version = %d, want %d", replayedVersion, firstVersion)
	}
	if replayedChanged {
		t.Fatal("replayed PutEntitlement() changed = true, want false")
	}
	assertTableCount(t, database, "purchase_evidence", 1)
	assertTableCount(t, database, "purchase_observations", 1)
	assertTableCount(t, database, "provider_references", 1)
	assertTableCount(t, database, "customer_entitlements", 1)
	assertTableCount(t, database, "outbox_events", 1)
	var sources []persistence.EntitlementSource
	if err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		var loadErr error
		sources, loadErr = repository.CustomerEntitlementSources(
			database.ctx,
			core.ProjectID(fixture.projectID),
			core.CustomerID(fixture.customerID),
		)
		return loadErr
	}); err != nil {
		t.Fatalf("CustomerEntitlementSources() error = %v", err)
	}
	if len(sources) != 1 ||
		sources[0].Projection.SourceObservationID != writes.observation.Observation.ID ||
		!sources[0].ObservedAt.Equal(writes.observation.Observation.ObservedAt) {
		t.Fatalf("entitlement sources = %#v, want replay-refreshed observation", sources)
	}

	pricedWrites := writes
	if err := database.conn.QueryRow(
		database.ctx,
		"SELECT id FROM purchase_evidence WHERE application_id = $1",
		fixture.applicationID,
	).Scan(&pricedWrites.observation.EvidenceID); err != nil {
		t.Fatalf("load persisted evidence ID for price enrichment: %v", err)
	}
	pricedWrites.observation.Observation.Price = &core.PurchasePrice{Milliunits: 4990, Currency: "USD"}
	if err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		return repository.SaveObservation(database.ctx, pricedWrites.observation)
	}); err != nil {
		t.Fatalf("enrich SaveObservation() error = %v", err)
	}
	var storedMilliunits int64
	var storedCurrency string
	if err := database.conn.QueryRow(database.ctx, `
		SELECT price_milliunits, price_currency
		FROM purchase_observations
		WHERE id = $1
	`, writes.observation.Observation.ID).Scan(&storedMilliunits, &storedCurrency); err != nil {
		t.Fatalf("load enriched observation price: %v", err)
	}
	if storedMilliunits != 4990 || storedCurrency != "USD" {
		t.Fatalf("enriched observation price = (%d, %q), want (4990, USD)", storedMilliunits, storedCurrency)
	}

	var purchaseContext persistence.PurchaseReferenceContext
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var lookupErr error
		reference := writes.observation.References[0]
		purchaseContext, lookupErr = repository.PurchaseContextByReference(
			database.ctx,
			persistence.ProviderReferenceLookup{
				ProjectID: core.ProjectID(fixture.projectID), ApplicationID: core.ApplicationID(fixture.applicationID),
				Role: reference.Role, Kind: reference.Kind, Fingerprint: reference.Value.Fingerprint,
			},
		)
		return lookupErr
	}); err != nil {
		t.Fatalf("PurchaseContextByReference() error = %v", err)
	}
	if purchaseContext.Customer.ID != core.CustomerID(fixture.customerID) ||
		purchaseContext.Customer.ExternalID != "customer-external" ||
		purchaseContext.ProviderProductID != core.ProviderProductID(fixture.providerProductID) ||
		purchaseContext.ProductKind != core.ProductKindNonConsumable {
		t.Fatalf("PurchaseContextByReference() = %#v", purchaseContext)
	}

	conflictingWrites := writes
	if err := database.conn.QueryRow(
		database.ctx,
		"SELECT id FROM purchase_evidence WHERE application_id = $1",
		fixture.applicationID,
	).Scan(&conflictingWrites.observation.EvidenceID); err != nil {
		t.Fatalf("load persisted evidence ID: %v", err)
	}
	conflictingWrites.observation.Observation.ProviderState = "different-state"
	err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		return repository.SaveObservation(database.ctx, conflictingWrites.observation)
	})
	if !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("conflicting SaveObservation() error = %v, want ErrConflict", err)
	}

	crossProjectEvidence := writes.evidence
	crossProjectEvidence.ProjectID = "other-project"
	err = store.Transact(database.ctx, func(repository persistence.Transaction) error {
		_, err := repository.SaveEvidence(database.ctx, crossProjectEvidence)
		return err
	})
	if !errors.Is(err, persistence.ErrConflict) {
		t.Fatalf("cross-project SaveEvidence() error = %v, want ErrConflict", err)
	}

	rollbackEvidence := writes.evidence
	rollbackEvidence.Payload = repositoryProtectedValue("rollback-payload")
	rollbackError := errors.New("force rollback")
	err = store.Transact(database.ctx, func(repository persistence.Transaction) error {
		if _, err := repository.SaveEvidence(database.ctx, rollbackEvidence); err != nil {
			return err
		}
		return rollbackError
	})
	if !errors.Is(err, rollbackError) {
		t.Fatalf("rollback Transact() error = %v, want sentinel", err)
	}
	assertTableCount(t, database, "purchase_evidence", 1)
}

// TestSaveObservationReusesMatchingPriorSnapshot keeps an unchanged snapshot on its previously stored id.
func TestSaveObservationReusesMatchingPriorSnapshot(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	writes := newPurchaseWrites(t, fixture)
	end := writes.observation.Observation.EffectivePeriod.StartsAt.Add(time.Hour)
	writes.observation.Observation.EffectivePeriod.EndsAt = &end
	persistPurchaseWrites(t, database.ctx, store, writes)

	var evidenceID int64
	if err := database.conn.QueryRow(
		database.ctx,
		"SELECT id FROM purchase_evidence WHERE application_id = $1",
		fixture.applicationID,
	).Scan(&evidenceID); err != nil {
		t.Fatalf("load persisted evidence ID: %v", err)
	}
	replay := writes.observation
	replay.EvidenceID = evidenceID
	replay.Observation.ID = "observation-reencoded"
	replay.Observation.PriorSnapshotID = writes.observation.Observation.ID
	replay.Observation.ObservedAt = replay.Observation.ObservedAt.Add(time.Hour)
	if err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		return repository.SaveObservation(database.ctx, replay)
	}); err != nil {
		t.Fatalf("SaveObservation() reuse error = %v", err)
	}
	assertTableCount(t, database, "purchase_observations", 1)
	var storedID string
	var storedObservedAt time.Time
	if err := database.conn.QueryRow(database.ctx, `
		SELECT id, observed_at FROM purchase_observations WHERE application_id = $1
	`, fixture.applicationID).Scan(&storedID, &storedObservedAt); err != nil {
		t.Fatalf("load stored observation: %v", err)
	}
	if storedID != string(writes.observation.Observation.ID) || !storedObservedAt.Equal(replay.Observation.ObservedAt) {
		t.Fatalf("stored observation = (%q, %s), want prior id refreshed at %s",
			storedID, storedObservedAt, replay.Observation.ObservedAt)
	}

	changed := replay
	changedEnd := end.Add(time.Hour)
	changed.Observation.ID = "observation-new-end"
	changed.Observation.PriorSnapshotID = writes.observation.Observation.ID
	changed.Observation.EffectivePeriod.EndsAt = &changedEnd
	changed.Observation.ObservedAt = replay.Observation.ObservedAt.Add(time.Minute)
	if err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		return repository.SaveObservation(database.ctx, changed)
	}); err != nil {
		t.Fatalf("SaveObservation() changed end error = %v", err)
	}
	assertTableCount(t, database, "purchase_observations", 2)
}

// TestSerializableTransactionRetriesConcurrentIdempotentWrites verifies transparent fresh-snapshot retries.
func TestSerializableTransactionRetriesConcurrentIdempotentWrites(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	write := newPurchaseWrites(t, fixture).evidence
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	errorsChannel := make(chan error, 2)
	identities := make(chan int64, 2)
	var attempts atomic.Int32
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			firstAttempt := true
			var evidenceID int64
			err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
				attempts.Add(1)
				if _, loadErr := repository.Application(database.ctx,
					core.ProjectID(fixture.projectID), core.ApplicationID(fixture.applicationID)); loadErr != nil {
					return loadErr
				}
				if firstAttempt {
					firstAttempt = false
					ready <- struct{}{}
					<-start
				}
				var saveErr error
				evidenceID, saveErr = repository.SaveEvidence(database.ctx, write)
				return saveErr
			})
			errorsChannel <- err
			identities <- evidenceID
		}()
	}
	<-ready
	<-ready
	close(start)
	workers.Wait()
	close(errorsChannel)
	close(identities)
	for err := range errorsChannel {
		if err != nil {
			t.Fatalf("concurrent Transact() error = %v", err)
		}
	}
	var expectedID int64
	for identity := range identities {
		if expectedID == 0 {
			expectedID = identity
			continue
		}
		if identity != expectedID {
			t.Fatalf("concurrent evidence IDs = (%d, %d), want one identity", expectedID, identity)
		}
	}
	if attempts.Load() < 3 {
		t.Fatalf("transaction attempts = %d, want at least one retry", attempts.Load())
	}
	assertTableCount(t, database, "purchase_evidence", 1)
}

// TestCustomerProjectionLockRetriesConcurrentSnapshots verifies one customer write barrier forces a fresh serializable snapshot.
func TestCustomerProjectionLockRetriesConcurrentSnapshots(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	ready := make(chan struct{}, 2)
	start := make(chan struct{})
	errorsChannel := make(chan error, 2)
	var attempts atomic.Int32
	var workers sync.WaitGroup
	for range 2 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			firstAttempt := true
			err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
				attempts.Add(1)
				if firstAttempt {
					firstAttempt = false
					ready <- struct{}{}
					<-start
				}
				return repository.LockCustomer(
					database.ctx,
					core.ProjectID(fixture.projectID),
					core.CustomerID(fixture.customerID),
				)
			})
			errorsChannel <- err
		}()
	}
	<-ready
	<-ready
	close(start)
	workers.Wait()
	close(errorsChannel)
	for err := range errorsChannel {
		if err != nil {
			t.Fatalf("concurrent LockCustomer() error = %v", err)
		}
	}
	if attempts.Load() < 3 {
		t.Fatalf("LockCustomer() transaction attempts = %d, want at least one fresh-snapshot retry", attempts.Load())
	}
}

// TestOperationalQueueEnqueueAndCompletion verifies atomic River insertion and idempotent audit outcomes.
func TestOperationalQueueEnqueueAndCompletion(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	writes := newPurchaseWrites(t, fixture)
	var firstID, secondID string
	if err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		var saveErr error
		firstID, saveErr = repository.SaveOutboxEvent(database.ctx, writes.outbox)
		if saveErr != nil {
			return saveErr
		}
		secondID, saveErr = repository.SaveOutboxEvent(database.ctx, writes.outbox)
		return saveErr
	}); err != nil {
		t.Fatalf("SaveOutboxEvent() error = %v", err)
	}
	if firstID != writes.outbox.ID || secondID != firstID {
		t.Fatalf("outbox IDs = (%q, %q), want %q", firstID, secondID, writes.outbox.ID)
	}
	var riverJobID int64
	if err := database.conn.QueryRow(database.ctx,
		`SELECT river_job_id FROM outbox_events WHERE id = $1`, firstID).Scan(&riverJobID); err != nil {
		t.Fatalf("load linked River job: %v", err)
	}
	var kind, queue string
	if err := database.conn.QueryRow(database.ctx,
		`SELECT kind, queue FROM river_job WHERE id = $1`, riverJobID).Scan(&kind, &queue); err != nil {
		t.Fatalf("load River job: %v", err)
	}
	if kind != "iapstack_outbox" || queue != "iapstack_outbox" {
		t.Fatalf("River job = (%q, %q), want iapstack_outbox", kind, queue)
	}
	assertTableCount(t, database, "river_job", 1)

	completedAt := writes.outbox.AvailableAt.Add(time.Second)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		message, loadErr := repository.QueueMessage(database.ctx, persistence.QueueOutbox, firstID)
		if loadErr != nil {
			return loadErr
		}
		if message.Completed || message.Failed || !json.Valid(message.JSONPayload) {
			return errors.New("loaded outbox audit record is invalid")
		}
		return repository.CompleteQueue(database.ctx, persistence.QueueCompletion{
			Queue: persistence.QueueOutbox, ID: firstID, CompletedAt: completedAt,
		})
	}); err != nil {
		t.Fatalf("complete outbox audit record: %v", err)
	}
	var deliveredAt time.Time
	if err := database.conn.QueryRow(database.ctx,
		`SELECT delivered_at FROM outbox_events WHERE id = $1`, firstID).Scan(&deliveredAt); err != nil {
		t.Fatalf("load outbox completion: %v", err)
	}
	if !deliveredAt.Equal(completedAt) {
		t.Fatalf("delivered_at = %v, want %v", deliveredAt, completedAt)
	}
}

// TestInboxRedeliveryRequeuesOnlyTerminalFailures verifies provider retries revive failed work without duplicating active or completed jobs.
func TestInboxRedeliveryRequeuesOnlyTerminalFailures(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	now := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	payload := protection.Value{
		Ciphertext:  []byte("protected-notification"),
		Fingerprint: sha256.Sum256([]byte("provider-notification")),
		KeyID:       repositoryEncryptionKeyID,
	}
	message := persistence.InboxMessage{
		ID: "inbox-redelivery-original", ProjectID: core.ProjectID(fixture.projectID),
		ApplicationID: core.ApplicationID(fixture.applicationID), Provider: core.ProviderHuaweiAppGallery,
		Kind: "subscription_event", ContentType: repositoryContentType, Payload: payload,
		ReceivedAt: now, AvailableAt: now,
	}
	save := func(candidate persistence.InboxMessage) string {
		t.Helper()
		var id string
		if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
			var saveErr error
			id, saveErr = repository.SaveInboxMessage(database.ctx, candidate)
			return saveErr
		}); err != nil {
			t.Fatalf("SaveInboxMessage() error = %v", err)
		}
		return id
	}

	messageID := save(message)
	var firstRiverJobID int64
	if err := database.conn.QueryRow(database.ctx,
		`SELECT river_job_id FROM inbox_messages WHERE id = $1`, messageID).Scan(&firstRiverJobID); err != nil {
		t.Fatalf("load initial inbox River job: %v", err)
	}

	inFlightDuplicate := message
	inFlightDuplicate.ID = "inbox-redelivery-in-flight"
	inFlightDuplicate.ReceivedAt = now.Add(time.Second)
	inFlightDuplicate.AvailableAt = inFlightDuplicate.ReceivedAt
	if duplicateID := save(inFlightDuplicate); duplicateID != messageID {
		t.Fatalf("in-flight duplicate ID = %q, want %q", duplicateID, messageID)
	}
	assertInboxRiverLink(t, database, messageID, firstRiverJobID, 1)

	failedAt := now.Add(2 * time.Second)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		return repository.FailQueue(database.ctx, persistence.QueueFailure{
			Queue: persistence.QueueInbox, ID: messageID,
			FailedAt: failedAt, ErrorCode: "provider_temporary",
		})
	}); err != nil {
		t.Fatalf("FailQueue() error = %v", err)
	}
	if _, err := database.conn.Exec(database.ctx, `
		UPDATE river_job SET state = 'discarded', finalized_at = $1 WHERE id = $2
	`, failedAt, firstRiverJobID); err != nil {
		t.Fatalf("finalize initial River job: %v", err)
	}

	redelivery := message
	redelivery.ID = "inbox-redelivery-after-failure"
	redelivery.ReceivedAt = now.Add(3 * time.Second)
	redelivery.AvailableAt = redelivery.ReceivedAt
	if redeliveryID := save(redelivery); redeliveryID != messageID {
		t.Fatalf("failed redelivery ID = %q, want %q", redeliveryID, messageID)
	}
	var secondRiverJobID int64
	var availableAt time.Time
	var failed *time.Time
	var lastError *string
	if err := database.conn.QueryRow(database.ctx, `
		SELECT river_job_id, available_at, failed_at, last_error_code
		FROM inbox_messages WHERE id = $1
	`, messageID).Scan(&secondRiverJobID, &availableAt, &failed, &lastError); err != nil {
		t.Fatalf("load requeued inbox state: %v", err)
	}
	if secondRiverJobID == firstRiverJobID || failed != nil || lastError != nil ||
		!availableAt.Equal(redelivery.AvailableAt) {
		t.Fatalf(
			"requeued inbox = (job %d, available %v, failed %v, error %v), want fresh active job at %v",
			secondRiverJobID, availableAt, failed, lastError, redelivery.AvailableAt,
		)
	}
	assertInboxRiverLink(t, database, messageID, secondRiverJobID, 2)

	completedAt := now.Add(4 * time.Second)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		return repository.CompleteQueue(database.ctx, persistence.QueueCompletion{
			Queue: persistence.QueueInbox, ID: messageID, CompletedAt: completedAt,
		})
	}); err != nil {
		t.Fatalf("CompleteQueue() error = %v", err)
	}
	completedDuplicate := message
	completedDuplicate.ID = "inbox-redelivery-after-completion"
	completedDuplicate.ReceivedAt = now.Add(5 * time.Second)
	completedDuplicate.AvailableAt = completedDuplicate.ReceivedAt
	if completedID := save(completedDuplicate); completedID != messageID {
		t.Fatalf("completed duplicate ID = %q, want %q", completedID, messageID)
	}
	assertInboxRiverLink(t, database, messageID, secondRiverJobID, 2)
	var completedMessage persistence.QueueMessage
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var loadErr error
		completedMessage, loadErr = repository.QueueMessage(database.ctx, persistence.QueueInbox, messageID)
		return loadErr
	}); err != nil {
		t.Fatalf("QueueMessage() completed inbox error = %v", err)
	}
	if !completedMessage.Completed || completedMessage.Failed {
		t.Fatalf("completed duplicate state = %#v, want completed only", completedMessage)
	}
}

// TestOperationalQueueRetentionPreservesRunnableJobs verifies cleanup cannot remove work River may still execute.
func TestOperationalQueueRetentionPreservesRunnableJobs(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	event := newPurchaseWrites(t, fixture).outbox
	if err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		_, saveErr := repository.SaveOutboxEvent(database.ctx, event)
		return saveErr
	}); err != nil {
		t.Fatalf("SaveOutboxEvent() error = %v", err)
	}

	cutoff := event.AvailableAt.Add(48 * time.Hour)
	completedAt := cutoff.Add(-time.Hour)
	if _, err := database.conn.Exec(database.ctx,
		`UPDATE outbox_events SET delivered_at = $1 WHERE id = $2`, completedAt, event.ID); err != nil {
		t.Fatalf("mark outbox audit record terminal: %v", err)
	}
	var deleted int64
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var purgeErr error
		deleted, purgeErr = repository.PurgeTerminalQueueRecords(database.ctx, cutoff, 100)
		return purgeErr
	}); err != nil {
		t.Fatalf("PurgeTerminalQueueRecords() with runnable job error = %v", err)
	}
	if deleted != 0 {
		t.Fatalf("PurgeTerminalQueueRecords() deleted = %d, want 0 while River job is runnable", deleted)
	}
	assertTableCount(t, database, "outbox_events", 1)

	if _, err := database.conn.Exec(database.ctx,
		`DELETE FROM river_job WHERE id = (SELECT river_job_id FROM outbox_events WHERE id = $1)`, event.ID); err != nil {
		t.Fatalf("simulate River terminal cleanup: %v", err)
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var purgeErr error
		deleted, purgeErr = repository.PurgeTerminalQueueRecords(database.ctx, cutoff, 100)
		return purgeErr
	}); err != nil {
		t.Fatalf("PurgeTerminalQueueRecords() after River cleanup error = %v", err)
	}
	if deleted != 1 {
		t.Fatalf("PurgeTerminalQueueRecords() deleted = %d, want 1 after River cleanup", deleted)
	}
	assertTableCount(t, database, "outbox_events", 0)
}

// TestOperationalQueueEnqueueRollsBackAtomically verifies River and audit records share one commit boundary.
func TestOperationalQueueEnqueueRollsBackAtomically(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	event := newPurchaseWrites(t, fixture).outbox
	expected := errors.New("force rollback")
	err := store.Transact(database.ctx, func(repository persistence.Transaction) error {
		if _, saveErr := repository.SaveOutboxEvent(database.ctx, event); saveErr != nil {
			return saveErr
		}
		return expected
	})
	if !errors.Is(err, expected) {
		t.Fatalf("Transact() error = %v, want forced rollback", err)
	}
	assertTableCount(t, database, "outbox_events", 0)
	assertTableCount(t, database, "river_job", 0)
}

// TestReconciliationScheduleRetryBackoffAndRetention verifies due selection, dead rows, and payload cleanup.
func TestReconciliationScheduleRetryBackoffAndRetention(t *testing.T) {
	database := openTestDatabase(t, postgres.LatestVersion)
	t.Cleanup(func() {
		if _, err := database.conn.Exec(database.ctx, `DELETE FROM reconciliation_schedule_retries`); err != nil {
			t.Errorf("delete reconciliation schedule retries before schema reset: %v", err)
		}
	})
	fixture := seedCatalog(t, database)
	store := openRepositoryStore(t, database.ctx)
	now := time.Now().UTC().Truncate(time.Microsecond)
	pending := newScheduleRetry(fixture, "retry-pending", 1)
	later := newScheduleRetry(fixture, "retry-later", 2)
	oldDead := newScheduleRetry(fixture, "retry-old-dead", 3)
	oldDone := newScheduleRetry(fixture, "retry-old-done", 4)
	freshDone := newScheduleRetry(fixture, "retry-fresh-done", 5)
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		for _, retry := range []persistence.ReconciliationScheduleRetry{pending, later, oldDead, oldDone, freshDone} {
			if saveErr := repository.SaveReconciliationScheduleRetry(database.ctx, retry); saveErr != nil {
				return saveErr
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("SaveReconciliationScheduleRetry() error = %v", err)
	}

	due, err := listScheduleRetries(t, store, database.ctx, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("ListPendingReconciliationScheduleRetries() error = %v", err)
	}
	if len(due) != 5 {
		t.Fatalf("due retries = %d, want 5", len(due))
	}

	updated, err := recordScheduleRetry(t, store, database.ctx, persistence.ReconciliationScheduleRetryFailure{
		ID: later.ID, AttemptedAt: now, NextAttemptAt: now.Add(time.Hour), Dead: false,
	})
	if err != nil || !updated {
		t.Fatalf("RecordReconciliationScheduleRetryFailure() = (%t, %v), want updated", updated, err)
	}
	due, err = listScheduleRetries(t, store, database.ctx, now)
	if err != nil {
		t.Fatalf("ListPendingReconciliationScheduleRetries() after backoff error = %v", err)
	}
	if scheduleRetryIDs(due)["retry-later"] {
		t.Fatal("backed-off retry was still due")
	}
	dueLater, err := listScheduleRetries(t, store, database.ctx, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListPendingReconciliationScheduleRetries() at next attempt error = %v", err)
	}
	if !scheduleRetryIDs(dueLater)["retry-later"] {
		t.Fatal("backed-off retry was not due at next_attempt_at")
	}
	foundAttempts := 0
	for _, retry := range dueLater {
		if retry.ID == "retry-later" {
			foundAttempts = retry.Attempts
			if !retry.NextAttemptAt.Equal(now.Add(time.Hour)) {
				t.Fatalf("next_attempt_at = %v, want %v", retry.NextAttemptAt, now.Add(time.Hour))
			}
		}
	}
	if foundAttempts != 1 {
		t.Fatalf("attempts = %d, want 1", foundAttempts)
	}

	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		return repository.SaveReconciliationScheduleRetry(database.ctx, later)
	}); err != nil {
		t.Fatalf("duplicate SaveReconciliationScheduleRetry() error = %v", err)
	}
	dueLater, err = listScheduleRetries(t, store, database.ctx, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("ListPendingReconciliationScheduleRetries() after duplicate save error = %v", err)
	}
	for _, retry := range dueLater {
		if retry.ID == "retry-later" && retry.Attempts != 1 {
			t.Fatalf("attempts after duplicate save = %d, want 1", retry.Attempts)
		}
	}

	if _, err := recordScheduleRetry(t, store, database.ctx, persistence.ReconciliationScheduleRetryFailure{
		ID: oldDead.ID, AttemptedAt: now.Add(-31 * 24 * time.Hour), NextAttemptAt: now, Dead: true,
	}); err != nil {
		t.Fatalf("RecordReconciliationScheduleRetryFailure() dead error = %v", err)
	}
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		claimedDead, deadErr := repository.CompleteReconciliationScheduleRetry(database.ctx, oldDead.ID, now)
		if deadErr != nil {
			return deadErr
		}
		if claimedDead {
			t.Fatal("CompleteReconciliationScheduleRetry() claimed an already-dead retry")
		}
		claimedOld, completeErr := repository.CompleteReconciliationScheduleRetry(database.ctx, oldDone.ID, now.Add(-31*24*time.Hour))
		if completeErr != nil {
			return completeErr
		}
		if !claimedOld {
			t.Fatal("CompleteReconciliationScheduleRetry() did not claim oldDone")
		}
		claimedAgain, repeatErr := repository.CompleteReconciliationScheduleRetry(database.ctx, oldDone.ID, now)
		if repeatErr != nil {
			return repeatErr
		}
		if claimedAgain {
			t.Fatal("CompleteReconciliationScheduleRetry() claimed an already-scheduled retry")
		}
		claimedFresh, freshErr := repository.CompleteReconciliationScheduleRetry(database.ctx, freshDone.ID, now.Add(-24*time.Hour))
		if freshErr != nil {
			return freshErr
		}
		if !claimedFresh {
			t.Fatal("CompleteReconciliationScheduleRetry() did not claim freshDone")
		}
		return nil
	}); err != nil {
		t.Fatalf("CompleteReconciliationScheduleRetry() error = %v", err)
	}

	// Verify FOR UPDATE SKIP LOCKED hides a row locked by another worker transaction.
	lockedReady := make(chan struct{})
	releaseLock := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
			locked, listErr := repository.ListPendingReconciliationScheduleRetries(database.ctx, now.Add(time.Minute), 1)
			if listErr != nil {
				return listErr
			}
			if len(locked) != 1 || locked[0].ID != pending.ID {
				return errors.New("unexpected locked retry")
			}
			close(lockedReady)
			<-releaseLock
			return nil
		})
	}()
	<-lockedReady
	unlockedDue, err := listScheduleRetries(t, store, database.ctx, now.Add(time.Minute))
	close(releaseLock)
	if lockErr := <-lockDone; lockErr != nil {
		t.Fatalf("locking worker error = %v", lockErr)
	}
	if err != nil {
		t.Fatalf("ListPendingReconciliationScheduleRetries() while locked error = %v", err)
	}
	if scheduleRetryIDs(unlockedDue)[pending.ID] {
		t.Fatal("FOR UPDATE SKIP LOCKED returned a row already locked by another worker")
	}

	// Verify a scheduled row does not block a later retry for the same payload fingerprint.
	rescheduled := freshDone
	rescheduled.ID = "retry-rescheduled"
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		if saveErr := repository.SaveReconciliationScheduleRetry(database.ctx, rescheduled); saveErr != nil {
			return saveErr
		}
		_, completeErr := repository.CompleteReconciliationScheduleRetry(database.ctx, rescheduled.ID, now.Add(-31*24*time.Hour))
		return completeErr
	}); err != nil {
		t.Fatalf("save retry after scheduled row error = %v", err)
	}

	var deleted int64
	if err := store.Operate(database.ctx, func(repository persistence.OperationsTransaction) error {
		var purgeErr error
		deleted, purgeErr = repository.PurgeTerminalQueueRecords(database.ctx, now.Add(-30*24*time.Hour), 100)
		return purgeErr
	}); err != nil {
		t.Fatalf("PurgeTerminalQueueRecords() error = %v", err)
	}
	if deleted != 3 {
		t.Fatalf("PurgeTerminalQueueRecords() deleted = %d, want the expired dead and scheduled rows", deleted)
	}
	var remaining int
	if err := database.conn.QueryRow(database.ctx, `SELECT count(*) FROM reconciliation_schedule_retries`).Scan(&remaining); err != nil {
		t.Fatalf("count reconciliation_schedule_retries: %v", err)
	}
	if remaining != 3 {
		t.Fatalf("reconciliation_schedule_retries count = %d, want pending, backed-off, and fresh scheduled rows", remaining)
	}
	var pendingPayload []byte
	if err := database.conn.QueryRow(database.ctx, `
		SELECT payload_ciphertext FROM reconciliation_schedule_retries WHERE id = 'retry-pending'
	`).Scan(&pendingPayload); err != nil {
		t.Fatalf("load pending payload: %v", err)
	}
	if string(pendingPayload) == "" {
		t.Fatal("pending retry payload was removed")
	}
}

// newScheduleRetry builds one live reconciliation schedule retry for repository tests.
func newScheduleRetry(fixture catalogFixture, id string, mark byte) persistence.ReconciliationScheduleRetry {
	var fingerprint [32]byte
	fingerprint[0] = mark
	return persistence.ReconciliationScheduleRetry{
		ID:            id,
		ProjectID:     core.ProjectID(fixture.projectID),
		ApplicationID: core.ApplicationID(fixture.applicationID),
		CustomerID:    core.CustomerID(fixture.customerID),
		Payload: protection.Value{
			Ciphertext:  []byte("ciphertext-" + id),
			Fingerprint: fingerprint,
			KeyID:       repositoryEncryptionKeyID,
		},
	}
}

// listScheduleRetries reads the due schedule-retry batch.
func listScheduleRetries(
	t *testing.T,
	store *postgres.Store,
	ctx context.Context,
	now time.Time,
) ([]persistence.ReconciliationScheduleRetry, error) {
	t.Helper()
	var retries []persistence.ReconciliationScheduleRetry
	err := store.Operate(ctx, func(repository persistence.OperationsTransaction) error {
		var listErr error
		retries, listErr = repository.ListPendingReconciliationScheduleRetries(ctx, now, 32)
		return listErr
	})
	return retries, err
}

// recordScheduleRetry stores one failed promotion.
func recordScheduleRetry(
	t *testing.T,
	store *postgres.Store,
	ctx context.Context,
	failure persistence.ReconciliationScheduleRetryFailure,
) (bool, error) {
	t.Helper()
	var updated bool
	err := store.Operate(ctx, func(repository persistence.OperationsTransaction) error {
		var recordErr error
		updated, recordErr = repository.RecordReconciliationScheduleRetryFailure(ctx, failure)
		return recordErr
	})
	return updated, err
}

// scheduleRetryIDs indexes one batch by retry ID.
func scheduleRetryIDs(retries []persistence.ReconciliationScheduleRetry) map[string]bool {
	ids := make(map[string]bool, len(retries))
	for _, retry := range retries {
		ids[retry.ID] = true
	}
	return ids
}

// newPurchaseWrites builds one valid provider-neutral purchase persistence graph.
func newPurchaseWrites(t *testing.T, fixture catalogFixture) purchaseWrites {
	t.Helper()

	observedAt := time.Date(2026, time.August, 24, 1, 0, 0, 123000, time.UTC)
	transactionReference, err := core.NewStoreReference(
		core.ReferenceTransaction,
		"order_id",
		"sensitive-order-id",
	)
	if err != nil {
		t.Fatalf("NewStoreReference() error = %v", err)
	}
	observation := core.PurchaseObservation{
		ID:            "observation-repository-1",
		ApplicationID: core.ApplicationID(fixture.applicationID),
		Store: core.StoreApplication{
			Provider:    core.ProviderHuaweiAppGallery,
			Environment: core.EnvironmentSandbox,
			ID:          core.ProviderApplicationID(fixture.providerApplication),
		},
		ProductID:       core.ProviderProductID(fixture.providerProductID),
		ProductKind:     core.ProductKindNonConsumable,
		State:           core.LifecycleActive,
		ProviderState:   "purchased",
		Access:          core.AccessAllowed,
		AccessReason:    core.AccessReasonPurchaseValid,
		Ownership:       core.OwnershipPurchased,
		Quantity:        1,
		OccurredAt:      observedAt.Add(-time.Minute),
		ObservedAt:      observedAt,
		EffectivePeriod: core.EffectivePeriod{StartsAt: observedAt.Add(-time.Minute)},
		Renewal:         core.Renewal{Mode: core.RenewalNone, Status: core.RenewalNotApplicable},
		References:      []core.StoreReference{transactionReference},
	}
	payload := json.RawMessage(`{"customer_id":"customer-1","entitlement":"pro"}`)
	return purchaseWrites{
		evidence: persistence.EvidenceWrite{
			ProjectID:     core.ProjectID(fixture.projectID),
			ApplicationID: core.ApplicationID(fixture.applicationID),
			CustomerID:    core.CustomerID(fixture.customerID),
			Kind:          purchaseEvidenceKind,
			ContentType:   repositoryContentType,
			Payload:       repositoryProtectedValue("client-evidence"),
			ReceivedAt:    observedAt.Add(-2 * time.Minute),
		},
		artifact: persistence.ArtifactWrite{
			Kind:        providerArtifactKind,
			ContentType: repositoryContentType,
			Payload:     repositoryProtectedValue("provider-artifact"),
		},
		observation: persistence.ObservationWrite{
			ProjectID:   core.ProjectID(fixture.projectID),
			CustomerID:  core.CustomerID(fixture.customerID),
			ProductID:   core.ProductID(fixture.productID),
			Observation: observation,
			References: []persistence.ProtectedReference{
				{
					Role:  transactionReference.Role,
					Kind:  transactionReference.Kind,
					Value: repositoryProtectedValue(transactionReference.Value()),
				},
			},
		},
		projection: persistence.EntitlementProjection{
			ProjectID:           core.ProjectID(fixture.projectID),
			CustomerID:          core.CustomerID(fixture.customerID),
			EntitlementID:       core.EntitlementID(fixture.entitlementID),
			SourceObservationID: observation.ID,
			SourceProductID:     core.ProductID(fixture.productID),
			Access:              observation.Access,
			AccessReason:        observation.AccessReason,
			EffectivePeriod:     observation.EffectivePeriod,
		},
		outbox: persistence.OutboxEvent{
			ID:                 "outbox-repository-1",
			ProjectID:          core.ProjectID(fixture.projectID),
			ApplicationID:      core.ApplicationID(fixture.applicationID),
			EventType:          "entitlement.changed",
			AggregateType:      "customer",
			AggregateID:        fixture.customerID,
			Payload:            payload,
			PayloadFingerprint: sha256.Sum256(payload),
			OccurredAt:         observedAt,
			AvailableAt:        observedAt,
		},
	}
}

// persistPurchaseWrites saves one complete graph and returns its outbox ID and entitlement version.
func persistPurchaseWrites(
	t *testing.T,
	ctx context.Context,
	store *postgres.Store,
	writes purchaseWrites,
) (string, int64, bool) {
	t.Helper()

	var outboxID string
	var entitlementVersion int64
	var entitlementChanged bool
	err := store.Transact(ctx, func(repository persistence.Transaction) error {
		if err := repository.LockCustomer(
			ctx,
			writes.projection.ProjectID,
			writes.projection.CustomerID,
		); err != nil {
			return err
		}
		evidenceID, err := repository.SaveEvidence(ctx, writes.evidence)
		if err != nil {
			return err
		}
		writes.artifact.EvidenceID = evidenceID
		if err := repository.SaveArtifact(ctx, writes.artifact); err != nil {
			return err
		}
		writes.observation.EvidenceID = evidenceID
		if err := repository.SaveObservation(ctx, writes.observation); err != nil {
			return err
		}
		result, err := repository.PutEntitlement(ctx, writes.projection)
		if err != nil {
			return err
		}
		entitlementVersion = result.Entitlement.Version
		entitlementChanged = result.Changed
		outboxID, err = repository.SaveOutboxEvent(ctx, writes.outbox)
		return err
	})
	if err != nil {
		t.Fatalf("persist purchase transaction: %v", err)
	}
	return outboxID, entitlementVersion, entitlementChanged
}

// repositoryProtectedValue produces deterministic protected metadata for repository tests.
func repositoryProtectedValue(plaintext string) protection.Value {
	return protection.Value{
		Ciphertext:  []byte("ciphertext:" + plaintext),
		Fingerprint: sha256.Sum256([]byte(plaintext)),
		KeyID:       repositoryEncryptionKeyID,
	}
}

// credentialWrite builds one protected optimistic credential mutation.
func credentialWrite(
	fixture catalogFixture,
	plaintext string,
	expectedRevision int64,
) persistence.CredentialWrite {
	return persistence.CredentialWrite{
		CredentialKey: persistence.CredentialKey{
			ProjectID:     core.ProjectID(fixture.projectID),
			ApplicationID: core.ApplicationID(fixture.applicationID),
			Kind:          repositoryCredentialKind,
		},
		ContentType:      repositoryContentType,
		SchemaVersion:    repositoryCredentialSchemaVersion,
		Payload:          repositoryProtectedValue(plaintext),
		ExpectedRevision: expectedRevision,
	}
}

// putCredential persists one credential mutation or fails the current test.
func putCredential(
	t *testing.T,
	ctx context.Context,
	store *postgres.Store,
	write persistence.CredentialWrite,
) persistence.CredentialRecord {
	t.Helper()
	var record persistence.CredentialRecord
	err := store.Transact(ctx, func(repository persistence.Transaction) error {
		var err error
		record, err = repository.PutCredential(ctx, write)
		return err
	})
	if err != nil {
		t.Fatalf("PutCredential() error = %v", err)
	}
	return record
}

// loadCredential resolves one credential record or fails the current test.
func loadCredential(
	t *testing.T,
	ctx context.Context,
	store *postgres.Store,
	key persistence.CredentialKey,
) persistence.CredentialRecord {
	t.Helper()
	var record persistence.CredentialRecord
	err := store.Transact(ctx, func(repository persistence.Transaction) error {
		var err error
		record, err = repository.Credential(ctx, key)
		return err
	})
	if err != nil {
		t.Fatalf("Credential() error = %v", err)
	}
	return record
}

// openRepositoryStore opens a pool against the configured integration database.
func openRepositoryStore(t *testing.T, ctx context.Context) *postgres.Store {
	t.Helper()

	store, err := postgres.OpenStore(ctx, os.Getenv(testDatabaseURLKey))
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	t.Cleanup(store.Close)
	return store
}

// assertTableCount verifies the committed row count of one fixed test table.
func assertTableCount(t *testing.T, database *testDatabase, table string, expected int) {
	t.Helper()

	allowedTables := map[string]struct{}{
		"application_credentials": {},
		"customer_entitlements":   {},
		"customer_merges":         {},
		"outbox_events":           {},
		"provider_references":     {},
		"purchase_evidence":       {},
		"purchase_observations":   {},
		"river_job":               {},
	}
	if _, allowed := allowedTables[table]; !allowed {
		t.Fatalf("table %q is not allowed by test helper", table)
	}
	var actual int
	if err := database.conn.QueryRow(database.ctx, "SELECT count(*) FROM "+table).Scan(&actual); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	if actual != expected {
		t.Fatalf("%s count = %d, want %d", table, actual, expected)
	}
}

// assertInboxRiverLink verifies one durable inbox link and the total number of River attempts.
func assertInboxRiverLink(
	t *testing.T,
	database *testDatabase,
	messageID string,
	expectedJobID int64,
	expectedJobs int,
) {
	t.Helper()
	var linkedJobID int64
	if err := database.conn.QueryRow(database.ctx,
		`SELECT river_job_id FROM inbox_messages WHERE id = $1`, messageID).Scan(&linkedJobID); err != nil {
		t.Fatalf("load linked inbox River job: %v", err)
	}
	if linkedJobID != expectedJobID {
		t.Fatalf("linked River job = %d, want %d", linkedJobID, expectedJobID)
	}
	var jobs int
	if err := database.conn.QueryRow(database.ctx,
		`SELECT count(*) FROM river_job WHERE kind = 'iapstack_inbox'`).Scan(&jobs); err != nil {
		t.Fatalf("count inbox River jobs: %v", err)
	}
	if jobs != expectedJobs {
		t.Fatalf("inbox River jobs = %d, want %d", jobs, expectedJobs)
	}
}
