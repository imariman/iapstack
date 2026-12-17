-- OAuth 2.1 clients, pending consent requests, durable project-scoped grants, and single-use
-- authorization codes for hosted MCP clients (ADR-0009).

CREATE TABLE mcp_oauth_clients (
    id text PRIMARY KEY,
    client_name text NOT NULL,
    redirect_uris text[] NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT mcp_oauth_clients_id_valid CHECK (id <> '' AND id = btrim(id)),
    CONSTRAINT mcp_oauth_clients_name_valid CHECK (client_name <> '' AND client_name = btrim(client_name)),
    CONSTRAINT mcp_oauth_clients_redirect_uris_valid CHECK (
        cardinality(redirect_uris) >= 1 AND cardinality(redirect_uris) <= 10
    )
);

CREATE TABLE mcp_oauth_requests (
    id text PRIMARY KEY,
    client_id text NOT NULL,
    redirect_uri text NOT NULL,
    code_challenge text NOT NULL,
    requested_write boolean NOT NULL DEFAULT false,
    state text NOT NULL DEFAULT '',
    resource text NOT NULL DEFAULT '',
    expires_at timestamptz NOT NULL,
    consumed_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT mcp_oauth_requests_id_valid CHECK (id <> '' AND id = btrim(id)),
    CONSTRAINT mcp_oauth_requests_client_fk FOREIGN KEY (client_id)
        REFERENCES mcp_oauth_clients (id) ON DELETE CASCADE,
    CONSTRAINT mcp_oauth_requests_redirect_uri_valid CHECK (redirect_uri <> '' AND redirect_uri = btrim(redirect_uri)),
    CONSTRAINT mcp_oauth_requests_challenge_valid CHECK (
        length(code_challenge) >= 43 AND length(code_challenge) <= 128
    ),
    CONSTRAINT mcp_oauth_requests_expiry_valid CHECK (expires_at > created_at)
);

CREATE INDEX mcp_oauth_requests_expires_idx ON mcp_oauth_requests (expires_at);

CREATE TABLE mcp_oauth_grants (
    id text PRIMARY KEY,
    client_id text NOT NULL,
    project_id text NOT NULL,
    allow_writes boolean NOT NULL DEFAULT false,
    approved_by_actor_id text NOT NULL,
    access_token_hash bytea,
    access_token_expires_at timestamptz,
    refresh_token_hash bytea,
    previous_refresh_token_hash bytea,
    refresh_token_expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    last_used_at timestamptz,
    revoked_at timestamptz,
    CONSTRAINT mcp_oauth_grants_id_valid CHECK (id <> '' AND id = btrim(id)),
    CONSTRAINT mcp_oauth_grants_client_fk FOREIGN KEY (client_id)
        REFERENCES mcp_oauth_clients (id) ON DELETE CASCADE,
    CONSTRAINT mcp_oauth_grants_project_fk FOREIGN KEY (project_id)
        REFERENCES projects (id) ON DELETE CASCADE,
    CONSTRAINT mcp_oauth_grants_approver_valid CHECK (
        approved_by_actor_id <> '' AND approved_by_actor_id = btrim(approved_by_actor_id)
    ),
    CONSTRAINT mcp_oauth_grants_access_hash_valid CHECK (
        access_token_hash IS NULL OR octet_length(access_token_hash) = 32
    ),
    CONSTRAINT mcp_oauth_grants_refresh_hash_valid CHECK (
        refresh_token_hash IS NULL OR octet_length(refresh_token_hash) = 32
    ),
    CONSTRAINT mcp_oauth_grants_prev_refresh_hash_valid CHECK (
        previous_refresh_token_hash IS NULL OR octet_length(previous_refresh_token_hash) = 32
    )
);

CREATE INDEX mcp_oauth_grants_created_idx ON mcp_oauth_grants (created_at DESC, id);
CREATE INDEX mcp_oauth_grants_project_idx ON mcp_oauth_grants (project_id);

CREATE TABLE mcp_oauth_codes (
    code_hash bytea PRIMARY KEY,
    grant_id text NOT NULL,
    client_id text NOT NULL,
    redirect_uri text NOT NULL,
    code_challenge text NOT NULL,
    resource text NOT NULL DEFAULT '',
    expires_at timestamptz NOT NULL,
    used_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT mcp_oauth_codes_hash_valid CHECK (octet_length(code_hash) = 32),
    CONSTRAINT mcp_oauth_codes_grant_fk FOREIGN KEY (grant_id)
        REFERENCES mcp_oauth_grants (id) ON DELETE CASCADE,
    CONSTRAINT mcp_oauth_codes_client_fk FOREIGN KEY (client_id)
        REFERENCES mcp_oauth_clients (id) ON DELETE CASCADE,
    CONSTRAINT mcp_oauth_codes_redirect_uri_valid CHECK (redirect_uri <> '' AND redirect_uri = btrim(redirect_uri)),
    CONSTRAINT mcp_oauth_codes_challenge_valid CHECK (
        length(code_challenge) >= 43 AND length(code_challenge) <= 128
    ),
    CONSTRAINT mcp_oauth_codes_expiry_valid CHECK (expires_at > created_at)
);

CREATE INDEX mcp_oauth_codes_expires_idx ON mcp_oauth_codes (expires_at);

---- create above / drop below ----

DROP TABLE IF EXISTS
    mcp_oauth_codes,
    mcp_oauth_grants,
    mcp_oauth_requests,
    mcp_oauth_clients
CASCADE;
