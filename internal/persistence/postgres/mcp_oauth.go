package postgres

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	"github.com/imariman/iapstack/internal/core"
	"github.com/imariman/iapstack/internal/persistence"
	"github.com/imariman/iapstack/internal/validation"
	"github.com/jackc/pgx/v5"
)

const (
	// mcpOAuthGrantListLimit bounds OAuth grant rows returned to one administrator page request.
	mcpOAuthGrantListLimit = 200
	// mcpOAuthLastUsedThrottle bounds how often access-token authentication updates last_used_at.
	mcpOAuthLastUsedThrottle = 5 * time.Minute
	// mcpOAuthCleanupRetention keeps recently expired codes briefly so replay attempts still trigger revocation.
	mcpOAuthCleanupRetention = 24 * time.Hour
	// mcpOAuthUnusedClientRetention bounds how long abandoned DCR clients without requests or grants stay stored.
	mcpOAuthUnusedClientRetention = 30 * 24 * time.Hour
)

// PutMCPOAuthClient persists one newly registered public MCP OAuth client.
func (store *Store) PutMCPOAuthClient(ctx context.Context, record persistence.MCPOAuthClientRecord) error {
	if err := validateText("MCP OAuth client ID", record.ID); err != nil {
		return err
	}
	if err := validateText("MCP OAuth client name", record.ClientName); err != nil {
		return err
	}
	if len(record.RedirectURIs) == 0 || len(record.RedirectURIs) > 10 {
		return validation.Wrap(errors.New("MCP OAuth client requires 1 to 10 redirect URIs"))
	}
	return store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		cutoff := record.CreatedAt.UTC().Add(-mcpOAuthUnusedClientRetention)
		if _, err := repository.tx.Exec(ctx, `
			DELETE FROM mcp_oauth_clients c
			WHERE c.created_at < $1
			  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_requests r WHERE r.client_id = c.id)
			  AND NOT EXISTS (SELECT 1 FROM mcp_oauth_grants g WHERE g.client_id = c.id)
		`, cutoff); err != nil {
			return classifyError("prune unused MCP OAuth clients", err)
		}
		_, err := repository.tx.Exec(ctx, `
			INSERT INTO mcp_oauth_clients (id, client_name, redirect_uris, created_at)
			VALUES ($1, $2, $3, $4)
		`, record.ID, record.ClientName, record.RedirectURIs, record.CreatedAt.UTC())
		if err != nil {
			return classifyError("insert MCP OAuth client", err)
		}
		return nil
	})
}

// MCPOAuthClient loads one registered MCP OAuth client by its client_id.
func (store *Store) MCPOAuthClient(ctx context.Context, clientID string) (persistence.MCPOAuthClientRecord, error) {
	if err := validateText("MCP OAuth client ID", clientID); err != nil {
		return persistence.MCPOAuthClientRecord{}, err
	}
	var record persistence.MCPOAuthClientRecord
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		return repository.tx.QueryRow(ctx, `
			SELECT id, client_name, redirect_uris, created_at
			FROM mcp_oauth_clients
			WHERE id = $1
		`, clientID).Scan(&record.ID, &record.ClientName, &record.RedirectURIs, &record.CreatedAt)
	})
	if err != nil {
		return persistence.MCPOAuthClientRecord{}, classifyError("load MCP OAuth client", err)
	}
	return record, nil
}

// PutMCPOAuthRequest persists one pending authorization request awaiting administrator consent.
func (store *Store) PutMCPOAuthRequest(ctx context.Context, record persistence.MCPOAuthRequestRecord) error {
	if err := validateText("MCP OAuth request ID", record.ID); err != nil {
		return err
	}
	if err := validateText("MCP OAuth client ID", record.ClientID); err != nil {
		return err
	}
	return store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		cutoff := record.CreatedAt.UTC().Add(-mcpOAuthCleanupRetention)
		if _, err := repository.tx.Exec(ctx, `
			DELETE FROM mcp_oauth_requests WHERE expires_at < $1
		`, cutoff); err != nil {
			return classifyError("prune expired MCP OAuth requests", err)
		}
		_, err := repository.tx.Exec(ctx, `
			INSERT INTO mcp_oauth_requests (
				id, client_id, redirect_uri, code_challenge, requested_write, state, resource, expires_at, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`,
			record.ID, record.ClientID, record.RedirectURI, record.CodeChallenge,
			record.RequestedWrite, record.State, record.Resource,
			record.ExpiresAt.UTC(), record.CreatedAt.UTC(),
		)
		if err != nil {
			return classifyError("insert MCP OAuth request", err)
		}
		return nil
	})
}

// MCPOAuthRequest loads one pending authorization request with its registered client name.
func (store *Store) MCPOAuthRequest(ctx context.Context, requestID string) (persistence.MCPOAuthRequestView, error) {
	if err := validateText("MCP OAuth request ID", requestID); err != nil {
		return persistence.MCPOAuthRequestView{}, err
	}
	var view persistence.MCPOAuthRequestView
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		return repository.tx.QueryRow(ctx, `
			SELECT r.id, r.client_id, c.client_name, r.redirect_uri, r.requested_write, r.expires_at, r.consumed_at, r.created_at
			FROM mcp_oauth_requests r
			JOIN mcp_oauth_clients c ON c.id = r.client_id
			WHERE r.id = $1
		`, requestID).Scan(
			&view.ID, &view.ClientID, &view.ClientName, &view.RedirectURI,
			&view.RequestedWrite, &view.ExpiresAt, &view.ConsumedAt, &view.CreatedAt,
		)
	})
	if err != nil {
		return persistence.MCPOAuthRequestView{}, classifyError("load MCP OAuth request", err)
	}
	return view, nil
}

// ApproveMCPOAuthRequest consumes a pending request and creates a durable grant and authorization code.
func (store *Store) ApproveMCPOAuthRequest(
	ctx context.Context,
	write persistence.MCPOAuthApprovalWrite,
) (persistence.MCPOAuthApprovalResult, error) {
	if err := validateText("MCP OAuth request ID", write.RequestID); err != nil {
		return persistence.MCPOAuthApprovalResult{}, err
	}
	if err := validateText("MCP OAuth grant ID", write.GrantID); err != nil {
		return persistence.MCPOAuthApprovalResult{}, err
	}
	if err := validateText("project ID", string(write.ProjectID)); err != nil {
		return persistence.MCPOAuthApprovalResult{}, err
	}
	if err := validateText("approver actor ID", write.ApprovedByActorID); err != nil {
		return persistence.MCPOAuthApprovalResult{}, err
	}
	now := write.Now.UTC()
	var result persistence.MCPOAuthApprovalResult
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var clientID, redirectURI, codeChallenge, state, resource string
		var expiresAt time.Time
		var consumedAt *time.Time
		if err := repository.tx.QueryRow(ctx, `
			SELECT client_id, redirect_uri, code_challenge, state, resource, expires_at, consumed_at
			FROM mcp_oauth_requests
			WHERE id = $1
			FOR UPDATE
		`, write.RequestID).Scan(
			&clientID, &redirectURI, &codeChallenge, &state, &resource, &expiresAt, &consumedAt,
		); err != nil {
			return classifyError("lock MCP OAuth request", err)
		}
		if consumedAt != nil {
			return persistence.ErrMCPOAuthConsumed
		}
		if !expiresAt.After(now) {
			return persistence.ErrMCPOAuthExpired
		}
		var projectExists bool
		if err := repository.tx.QueryRow(ctx, `
			SELECT EXISTS(SELECT 1 FROM projects WHERE id = $1)
		`, string(write.ProjectID)).Scan(&projectExists); err != nil {
			return classifyError("check MCP OAuth target project", err)
		}
		if !projectExists {
			return persistence.ErrNotFound
		}
		if _, err := repository.tx.Exec(ctx, `
			UPDATE mcp_oauth_requests SET consumed_at = $2 WHERE id = $1
		`, write.RequestID, now); err != nil {
			return classifyError("consume MCP OAuth request", err)
		}
		if _, err := repository.tx.Exec(ctx, `
			INSERT INTO mcp_oauth_grants (
				id, client_id, project_id, allow_writes, approved_by_actor_id, created_at
			) VALUES ($1, $2, $3, $4, $5, $6)
		`, write.GrantID, clientID, string(write.ProjectID), write.AllowWrites, write.ApprovedByActorID, now); err != nil {
			return classifyError("insert MCP OAuth grant", err)
		}
		cutoff := now.Add(-mcpOAuthCleanupRetention)
		if _, err := repository.tx.Exec(ctx, `
			DELETE FROM mcp_oauth_codes WHERE expires_at < $1
		`, cutoff); err != nil {
			return classifyError("prune expired MCP OAuth codes", err)
		}
		if _, err := repository.tx.Exec(ctx, `
			INSERT INTO mcp_oauth_codes (
				code_hash, grant_id, client_id, redirect_uri, code_challenge, resource, expires_at, created_at
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`,
			write.CodeHash[:], write.GrantID, clientID, redirectURI,
			codeChallenge, resource, write.CodeExpiresAt.UTC(), now,
		); err != nil {
			return classifyError("insert MCP OAuth authorization code", err)
		}
		result = persistence.MCPOAuthApprovalResult{
			GrantID:     write.GrantID,
			RedirectURI: redirectURI,
			State:       state,
		}
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthApprovalResult{}, err
	}
	return result, nil
}

// DenyMCPOAuthRequest consumes a pending request without creating a grant.
func (store *Store) DenyMCPOAuthRequest(
	ctx context.Context,
	requestID string,
	now time.Time,
) (persistence.MCPOAuthDenyResult, error) {
	if err := validateText("MCP OAuth request ID", requestID); err != nil {
		return persistence.MCPOAuthDenyResult{}, err
	}
	now = now.UTC()
	var result persistence.MCPOAuthDenyResult
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var redirectURI, state string
		var expiresAt time.Time
		var consumedAt *time.Time
		if err := repository.tx.QueryRow(ctx, `
			SELECT redirect_uri, state, expires_at, consumed_at
			FROM mcp_oauth_requests
			WHERE id = $1
			FOR UPDATE
		`, requestID).Scan(&redirectURI, &state, &expiresAt, &consumedAt); err != nil {
			return classifyError("lock MCP OAuth request", err)
		}
		if consumedAt != nil {
			return persistence.ErrMCPOAuthConsumed
		}
		if !expiresAt.After(now) {
			return persistence.ErrMCPOAuthExpired
		}
		if _, err := repository.tx.Exec(ctx, `
			UPDATE mcp_oauth_requests SET consumed_at = $2 WHERE id = $1
		`, requestID, now); err != nil {
			return classifyError("deny MCP OAuth request", err)
		}
		result = persistence.MCPOAuthDenyResult{RedirectURI: redirectURI, State: state}
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthDenyResult{}, err
	}
	return result, nil
}

// ConsumeMCPOAuthCode exchanges one valid authorization code for initial access and refresh token hashes.
// Replaying an already-used code revokes the associated grant and commits that revocation before returning.
func (store *Store) ConsumeMCPOAuthCode(
	ctx context.Context,
	exchange persistence.MCPOAuthCodeExchange,
) (persistence.MCPOAuthGrantRecord, error) {
	now := exchange.Now.UTC()
	var grant persistence.MCPOAuthGrantRecord
	var replayed bool
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var grantID, clientID, redirectURI, codeChallenge, resource string
		var expiresAt time.Time
		var usedAt *time.Time
		if err := repository.tx.QueryRow(ctx, `
			SELECT grant_id, client_id, redirect_uri, code_challenge, resource, expires_at, used_at
			FROM mcp_oauth_codes
			WHERE code_hash = $1
			FOR UPDATE
		`, exchange.CodeHash[:]).Scan(
			&grantID, &clientID, &redirectURI, &codeChallenge, &resource, &expiresAt, &usedAt,
		); err != nil {
			return classifyError("lock MCP OAuth code", err)
		}
		if usedAt != nil {
			if _, revokeErr := repository.tx.Exec(ctx, `
				UPDATE mcp_oauth_grants
				SET revoked_at = COALESCE(revoked_at, $2),
					access_token_hash = NULL,
					access_token_expires_at = NULL,
					refresh_token_hash = NULL,
					previous_refresh_token_hash = NULL,
					refresh_token_expires_at = NULL
				WHERE id = $1
			`, grantID, now); revokeErr != nil {
				return classifyError("revoke replayed MCP OAuth grant", revokeErr)
			}
			replayed = true
			return nil
		}
		if !expiresAt.After(now) {
			return persistence.ErrMCPOAuthExpired
		}
		if clientID != exchange.ClientID || redirectURI != exchange.RedirectURI ||
			subtle.ConstantTimeCompare([]byte(codeChallenge), []byte(exchange.CodeChallenge)) != 1 {
			return persistence.ErrNotFound
		}
		if resource != "" && exchange.Resource != "" && resource != exchange.Resource {
			return persistence.ErrNotFound
		}
		if _, err := repository.tx.Exec(ctx, `
			UPDATE mcp_oauth_codes SET used_at = $2 WHERE code_hash = $1
		`, exchange.CodeHash[:], now); err != nil {
			return classifyError("mark MCP OAuth code used", err)
		}
		var projectID string
		var revokedAt *time.Time
		if err := repository.tx.QueryRow(ctx, `
			SELECT g.id, g.client_id, c.client_name, g.project_id, g.allow_writes, g.approved_by_actor_id, g.created_at, g.revoked_at
			FROM mcp_oauth_grants g
			JOIN mcp_oauth_clients c ON c.id = g.client_id
			WHERE g.id = $1
			FOR UPDATE OF g
		`, grantID).Scan(
			&grant.ID, &grant.ClientID, &grant.ClientName, &projectID,
			&grant.AllowWrites, &grant.ApprovedByActorID, &grant.CreatedAt, &revokedAt,
		); err != nil {
			return classifyError("lock MCP OAuth grant", err)
		}
		if revokedAt != nil {
			return persistence.ErrNotFound
		}
		grant.ProjectID = core.ProjectID(projectID)
		if _, err := repository.tx.Exec(ctx, `
			UPDATE mcp_oauth_grants
			SET access_token_hash = $2,
				access_token_expires_at = $3,
				refresh_token_hash = $4,
				previous_refresh_token_hash = NULL,
				refresh_token_expires_at = $5,
				last_used_at = $6
			WHERE id = $1
		`,
			grantID, exchange.AccessTokenHash[:], exchange.AccessTokenExpiresAt.UTC(),
			exchange.RefreshTokenHash[:], exchange.RefreshTokenExpires.UTC(), now,
		); err != nil {
			return classifyError("issue MCP OAuth tokens", err)
		}
		grant.LastUsedAt = &now
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthGrantRecord{}, err
	}
	if replayed {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthReplayed
	}
	return grant, nil
}

// RotateMCPOAuthRefreshToken validates and rotates a refresh token, revoking the grant on replay.
func (store *Store) RotateMCPOAuthRefreshToken(
	ctx context.Context,
	write persistence.MCPOAuthRefreshWrite,
) (persistence.MCPOAuthGrantRecord, error) {
	if err := validateText("MCP OAuth grant ID", write.GrantID); err != nil {
		return persistence.MCPOAuthGrantRecord{}, err
	}
	now := write.Now.UTC()
	var grant persistence.MCPOAuthGrantRecord
	var replayed bool
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var projectID string
		var currentHash, previousHash []byte
		var refreshExpiresAt, revokedAt *time.Time
		if err := repository.tx.QueryRow(ctx, `
			SELECT g.id, g.client_id, c.client_name, g.project_id, g.allow_writes,
				g.approved_by_actor_id, g.created_at, g.revoked_at,
				g.refresh_token_hash, g.previous_refresh_token_hash, g.refresh_token_expires_at
			FROM mcp_oauth_grants g
			JOIN mcp_oauth_clients c ON c.id = g.client_id
			WHERE g.id = $1
			FOR UPDATE OF g
		`, write.GrantID).Scan(
			&grant.ID, &grant.ClientID, &grant.ClientName, &projectID, &grant.AllowWrites,
			&grant.ApprovedByActorID, &grant.CreatedAt, &revokedAt,
			&currentHash, &previousHash, &refreshExpiresAt,
		); err != nil {
			return classifyError("lock MCP OAuth grant for refresh", err)
		}
		if grant.ClientID != write.ClientID || revokedAt != nil {
			return persistence.ErrNotFound
		}
		if len(previousHash) == len(write.PresentedRefreshHash) &&
			subtle.ConstantTimeCompare(previousHash, write.PresentedRefreshHash[:]) == 1 {
			if _, revokeErr := repository.tx.Exec(ctx, `
				UPDATE mcp_oauth_grants
				SET revoked_at = COALESCE(revoked_at, $2),
					access_token_hash = NULL,
					access_token_expires_at = NULL,
					refresh_token_hash = NULL,
					previous_refresh_token_hash = NULL,
					refresh_token_expires_at = NULL
				WHERE id = $1
			`, write.GrantID, now); revokeErr != nil {
				return classifyError("revoke replayed MCP OAuth grant", revokeErr)
			}
			replayed = true
			return nil
		}
		if len(currentHash) != len(write.PresentedRefreshHash) ||
			subtle.ConstantTimeCompare(currentHash, write.PresentedRefreshHash[:]) != 1 {
			return persistence.ErrNotFound
		}
		if refreshExpiresAt == nil || !refreshExpiresAt.After(now) {
			return persistence.ErrMCPOAuthExpired
		}
		grant.ProjectID = core.ProjectID(projectID)
		if _, err := repository.tx.Exec(ctx, `
			UPDATE mcp_oauth_grants
			SET access_token_hash = $2,
				access_token_expires_at = $3,
				previous_refresh_token_hash = refresh_token_hash,
				refresh_token_hash = $4,
				refresh_token_expires_at = $5,
				last_used_at = $6
			WHERE id = $1
		`,
			write.GrantID, write.NewAccessTokenHash[:], write.NewAccessTokenExpiresAt.UTC(),
			write.NewRefreshTokenHash[:], write.NewRefreshTokenExpires.UTC(), now,
		); err != nil {
			return classifyError("rotate MCP OAuth refresh token", err)
		}
		grant.LastUsedAt = &now
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthGrantRecord{}, err
	}
	if replayed {
		return persistence.MCPOAuthGrantRecord{}, persistence.ErrMCPOAuthReplayed
	}
	return grant, nil
}

// AuthenticateMCPOAuthAccessToken verifies one active access token hash and returns its grant scope.
func (store *Store) AuthenticateMCPOAuthAccessToken(
	ctx context.Context,
	grantID string,
	accessTokenHash [32]byte,
	now time.Time,
) (persistence.MCPOAuthGrantRecord, error) {
	if err := validateText("MCP OAuth grant ID", grantID); err != nil {
		return persistence.MCPOAuthGrantRecord{}, err
	}
	now = now.UTC()
	var grant persistence.MCPOAuthGrantRecord
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var projectID string
		var storedHash []byte
		var expiresAt, lastUsedAt *time.Time
		if err := repository.tx.QueryRow(ctx, `
			SELECT g.id, g.client_id, c.client_name, g.project_id, g.allow_writes,
				g.approved_by_actor_id, g.created_at, g.last_used_at,
				g.access_token_hash, g.access_token_expires_at
			FROM mcp_oauth_grants g
			JOIN mcp_oauth_clients c ON c.id = g.client_id
			WHERE g.id = $1 AND g.revoked_at IS NULL
		`, grantID).Scan(
			&grant.ID, &grant.ClientID, &grant.ClientName, &projectID, &grant.AllowWrites,
			&grant.ApprovedByActorID, &grant.CreatedAt, &lastUsedAt,
			&storedHash, &expiresAt,
		); err != nil {
			return classifyError("load MCP OAuth access token", err)
		}
		if len(storedHash) != len(accessTokenHash) ||
			subtle.ConstantTimeCompare(storedHash, accessTokenHash[:]) != 1 {
			return persistence.ErrNotFound
		}
		if expiresAt == nil || !expiresAt.After(now) {
			return persistence.ErrMCPOAuthExpired
		}
		grant.ProjectID = core.ProjectID(projectID)
		grant.LastUsedAt = lastUsedAt
		if lastUsedAt == nil || now.Sub(*lastUsedAt) >= mcpOAuthLastUsedThrottle {
			if _, err := repository.tx.Exec(ctx, `
				UPDATE mcp_oauth_grants SET last_used_at = $2 WHERE id = $1
			`, grantID, now); err != nil {
				return classifyError("update MCP OAuth last_used_at", err)
			}
			grant.LastUsedAt = &now
		}
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthGrantRecord{}, err
	}
	return grant, nil
}

// RevokeMCPOAuthGrantByToken revokes the matching grant when a client submits an access or refresh token.
func (store *Store) RevokeMCPOAuthGrantByToken(
	ctx context.Context,
	grantID string,
	clientID string,
	tokenHash [32]byte,
	now time.Time,
) error {
	if grantID == "" || clientID == "" {
		return nil
	}
	now = now.UTC()
	return store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var storedClientID string
		var accessHash, refreshHash []byte
		err := repository.tx.QueryRow(ctx, `
			SELECT client_id, access_token_hash, refresh_token_hash
			FROM mcp_oauth_grants
			WHERE id = $1 AND revoked_at IS NULL
			FOR UPDATE
		`, grantID).Scan(&storedClientID, &accessHash, &refreshHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return classifyError("load MCP OAuth grant for token revocation", err)
		}
		if storedClientID != clientID {
			return nil
		}
		matchesAccess := len(accessHash) == len(tokenHash) && subtle.ConstantTimeCompare(accessHash, tokenHash[:]) == 1
		matchesRefresh := len(refreshHash) == len(tokenHash) && subtle.ConstantTimeCompare(refreshHash, tokenHash[:]) == 1
		if !matchesAccess && !matchesRefresh {
			return nil
		}
		_, err = repository.tx.Exec(ctx, `
			UPDATE mcp_oauth_grants
			SET revoked_at = COALESCE(revoked_at, $2),
				access_token_hash = NULL,
				access_token_expires_at = NULL,
				refresh_token_hash = NULL,
				previous_refresh_token_hash = NULL,
				refresh_token_expires_at = NULL
			WHERE id = $1
		`, grantID, now)
		if err != nil {
			return classifyError("revoke MCP OAuth grant by token", err)
		}
		return nil
	})
}

// MCPOAuthGrants lists secret-free MCP OAuth grants newest first.
func (store *Store) MCPOAuthGrants(ctx context.Context, pageToken string) (persistence.MCPOAuthGrantPage, error) {
	var page persistence.MCPOAuthGrantPage
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var cursorCreatedAt time.Time
		var cursorID string
		if pageToken != "" {
			if err := validateText("MCP OAuth grant page token", pageToken); err != nil {
				return err
			}
			err := repository.tx.QueryRow(ctx, `
				SELECT created_at, id FROM mcp_oauth_grants WHERE id = $1
			`, pageToken).Scan(&cursorCreatedAt, &cursorID)
			if err != nil {
				classified := classifyError("load MCP OAuth grant cursor", err)
				if errors.Is(classified, persistence.ErrNotFound) {
					return validation.Wrap(errors.New("MCP OAuth grant page token is invalid"))
				}
				return classified
			}
		}
		var rows pgx.Rows
		var err error
		if pageToken == "" {
			rows, err = repository.tx.Query(ctx, `
				SELECT g.id, g.client_id, c.client_name, g.project_id, g.allow_writes,
					g.approved_by_actor_id, g.created_at, g.last_used_at, g.revoked_at
				FROM mcp_oauth_grants g
				JOIN mcp_oauth_clients c ON c.id = g.client_id
				ORDER BY g.created_at DESC, g.id
				LIMIT $1
			`, mcpOAuthGrantListLimit+1)
		} else {
			rows, err = repository.tx.Query(ctx, `
				SELECT g.id, g.client_id, c.client_name, g.project_id, g.allow_writes,
					g.approved_by_actor_id, g.created_at, g.last_used_at, g.revoked_at
				FROM mcp_oauth_grants g
				JOIN mcp_oauth_clients c ON c.id = g.client_id
				WHERE g.created_at < $1 OR (g.created_at = $1 AND g.id > $2)
				ORDER BY g.created_at DESC, g.id
				LIMIT $3
			`, cursorCreatedAt, cursorID, mcpOAuthGrantListLimit+1)
		}
		if err != nil {
			return classifyError("list MCP OAuth grants", err)
		}
		defer rows.Close()
		var grants []persistence.MCPOAuthGrantSummary
		for rows.Next() {
			var item persistence.MCPOAuthGrantSummary
			var projectID string
			if err := rows.Scan(
				&item.ID, &item.ClientID, &item.ClientName, &projectID, &item.AllowWrites,
				&item.ApprovedByActorID, &item.CreatedAt, &item.LastUsedAt, &item.RevokedAt,
			); err != nil {
				return fmt.Errorf("scan MCP OAuth grant: %w", err)
			}
			item.ProjectID = core.ProjectID(projectID)
			grants = append(grants, item)
		}
		if err := rows.Err(); err != nil {
			return classifyError("iterate MCP OAuth grants", err)
		}
		page = persistence.MCPOAuthGrantPage{Grants: grants}
		if len(grants) > mcpOAuthGrantListLimit {
			page.Grants = grants[:mcpOAuthGrantListLimit]
			page.NextPageToken = page.Grants[len(page.Grants)-1].ID
		}
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthGrantPage{}, err
	}
	return page, nil
}

// RevokeMCPOAuthGrant idempotently revokes one grant and clears its active token hashes.
func (store *Store) RevokeMCPOAuthGrant(
	ctx context.Context,
	grantID string,
	now time.Time,
) (persistence.MCPOAuthGrantSummary, error) {
	if err := validateText("MCP OAuth grant ID", grantID); err != nil {
		return persistence.MCPOAuthGrantSummary{}, err
	}
	now = now.UTC()
	var summary persistence.MCPOAuthGrantSummary
	err := store.transact(ctx, pgx.ReadCommitted, func(repository *transaction) error {
		var projectID string
		err := repository.tx.QueryRow(ctx, `
			UPDATE mcp_oauth_grants g
			SET revoked_at = COALESCE(g.revoked_at, $2),
				access_token_hash = NULL,
				access_token_expires_at = NULL,
				refresh_token_hash = NULL,
				previous_refresh_token_hash = NULL,
				refresh_token_expires_at = NULL
			FROM mcp_oauth_clients c
			WHERE g.id = $1 AND c.id = g.client_id
			RETURNING g.id, g.client_id, c.client_name, g.project_id, g.allow_writes,
				g.approved_by_actor_id, g.created_at, g.last_used_at, g.revoked_at
		`, grantID, now).Scan(
			&summary.ID, &summary.ClientID, &summary.ClientName, &projectID, &summary.AllowWrites,
			&summary.ApprovedByActorID, &summary.CreatedAt, &summary.LastUsedAt, &summary.RevokedAt,
		)
		if err != nil {
			return classifyError("revoke MCP OAuth grant", err)
		}
		summary.ProjectID = core.ProjectID(projectID)
		return nil
	})
	if err != nil {
		return persistence.MCPOAuthGrantSummary{}, err
	}
	return summary, nil
}
