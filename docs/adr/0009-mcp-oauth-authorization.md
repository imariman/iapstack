# ADR-0009: OAuth 2.1 authorization for the MCP endpoint

- Status: Accepted
- Date: 2026-12-17

## Context

[ADR-0008](0008-mcp-endpoint-for-agents.md) introduced IAPStack's opt-in MCP endpoint at `/mcp`
with project-scoped `agent` API keys. Static bearer headers work for local coding tools such as
Claude Code, Codex, and Cursor, where the operator configures a custom header. Hosted chat clients
do not accept arbitrary static headers; they implement the MCP authorization flow and expect the
MCP server to act as an OAuth 2.1 protected resource backed by an authorization server.

Adding OAuth introduces a new credential family and unauthenticated discovery, registration,
authorization, and token endpoints. It must preserve every security invariant from ADR-0008:

- No loosening of what an agent may read or write.
- One grant scopes an agent to exactly one project and an explicit `allow_writes` flag.
- Every tool call resolves to the same `controlplane.Actor` and `mcp` audit channel.
- Static bearer keys continue to work unchanged.
- The server never derives its public issuer or redirect targets from a request `Host` header.

## Decision

### Activation and issuer identity

OAuth for `/mcp` is off by default and enabled with `IAPSTACK_MCP_OAUTH_ENABLED=true`. Startup
rejects that flag unless both `IAPSTACK_MCP_ENABLED=true` and `IAPSTACK_PUBLIC_URL` are set.
`IAPSTACK_PUBLIC_URL` must be an origin-only HTTPS URL (or loopback `http://127.0.0.1`,
`http://[::1]`, or `http://localhost` for local development) with no path, query, fragment, or
credentials. Every OAuth metadata URL (`issuer`, `resource`, `authorization_endpoint`,
`token_endpoint`, `registration_endpoint`, `revocation_endpoint`, and `resource_metadata`) is built
exclusively from `IAPSTACK_PUBLIC_URL`.

When disabled, none of the OAuth discovery or token routes are mounted, `/mcp` rejects OAuth bearer
tokens, and `/mcp` keeps its existing `WWW-Authenticate: Bearer realm="iapstack-mcp"` challenge.
When enabled, `/mcp` adds `resource_metadata="<public_url>/.well-known/oauth-protected-resource"`
to `401` responses.

### Discovery and Dynamic Client Registration (RFC 7591)

The API process mounts bounded-cardinality routes for:

- `GET /.well-known/oauth-protected-resource` and `GET /.well-known/oauth-protected-resource/mcp`
  (RFC 9728)
- `GET /.well-known/oauth-authorization-server` (RFC 8414)
- `POST /oauth/register` (RFC 7591)
- `GET /oauth/authorize` (OAuth 2.1 authorization endpoint)
- `POST /oauth/token` (OAuth 2.1 token endpoint)
- `POST /oauth/revoke` (RFC 7009)

Public MCP clients register dynamically through `POST /oauth/register` with
`token_endpoint_auth_method: "none"`, `response_types: ["code"]`, and `grant_types` restricted to
`authorization_code` and `refresh_token` (normalized in the registration response to the fixed
`["authorization_code", "refresh_token"]` pair that IAPStack issues and honors). Every registered
redirect URI must be an absolute URI with no fragment and no userinfo, using either `https://` with
a non-private host or loopback `http://` (`localhost`, `127.0.0.1`, `[::1]`) per RFC 8252.
Registration and authorization requests are bounded in body size and rate-limited per caller and
globally, and abandoned clients with no requests or grants older than 30 days are pruned
opportunistically to prevent storage flooding.

### Authorization, PKCE, and dashboard consent

`GET /oauth/authorize` requires `response_type=code`, a registered `client_id`, a matching
`redirect_uri` (exact match, or RFC 8252 dynamic loopback port match for loopback URIs), and PKCE
with `code_challenge_method=S256`. Plain PKCE and implicit flows are rejected. If `resource` is
supplied (RFC 8707), it must equal `<public_url>/mcp`. Invalid `client_id` or `redirect_uri`
values always return `400 Bad Request` directly and never redirect.

Valid authorization requests are saved in `mcp_oauth_requests` with a 10-minute TTL and redirect
the browser to `/dashboard/?oauth_request=<request_id>`. The dashboard authenticates the
administrator using its existing password sign-in or stored admin-key session (never the bootstrap
key, which has no durable audit identity). The signed-in administrator chooses the target project
and whether to allow writes (`allow_writes`), then approves or denies through the documented v1
admin endpoints (`/v1/admin/mcp-oauth/requests/{request_id}/approve` and `/deny`). Approval
atomically consumes the request, inserts a durable grant in `mcp_oauth_grants`, and mints a
single-use 5-minute authorization code in `mcp_oauth_codes`.

### Token format, rotation, revocation, and audit identity

`POST /oauth/token` supports `authorization_code` and `refresh_token` grants only:

- **Authorization code exchange:** Atomically marks the code used and verifies PKCE S256 in
  constant time. Replaying an already-used code revokes the entire grant immediately.
- **Access tokens (`iapm_<grant_id>.<secret>`):** 256-bit random secrets stored only as SHA-256
  digests, valid for 1 hour. High-entropy random tokens use fast SHA-256 verification rather than
  Argon2id so OAuth traffic never contends with `IAPSTACK_AUTH_MAX_CONCURRENT_DERIVATIONS`.
- **Refresh tokens (`iapr_<grant_id>.<secret>`):** 256-bit random secrets stored only as SHA-256
  digests, valid for 30 days and rotated on every refresh. The previous digest is retained so
  replaying a rotated refresh token revokes the entire grant immediately.
- **Immediate revocation:** Revoking a grant in the dashboard (`DELETE /v1/admin/mcp-oauth/grants/{grant_id}`),
  calling `POST /oauth/revoke`, or deleting the grant's project (`ON DELETE CASCADE`) invalidates
  all access and refresh tokens on the next request.
- **Actor and audit identity:** On `/mcp`, a valid `iapm_` bearer resolves to
  `auth.Principal{Role: agent, GrantID: <id>, ProjectID: <project>, AllowWrites: <flag>}` and
  audit identity `oauth:<grant_id>` on channel `mcp`. Because API key IDs are hexadecimal and
  administrator accounts use `account:<user_id>`, `oauth:<grant_id>` cannot collide with either and
  flows unchanged into `customer_aliases`, `manual_grants`, and MCP per-principal concurrency
  limiting. OAuth access tokens are rejected on every `/v1` route.

## Consequences

- Hosted MCP clients can authenticate to self-hosted IAPStack instances using standard OAuth 2.1
  with PKCE without weakening project scoping, read/write separation, or audit attribution.
- Operators must configure `IAPSTACK_PUBLIC_URL` explicitly when enabling OAuth and place
  rate-limiting rules in front of `/oauth/*` at the reverse proxy, documented in
  `docs/security.md` and `docs/mcp.md`.
- Schema version advances to `2` (`002_mcp_oauth.sql`) with four tables: `mcp_oauth_clients`,
  `mcp_oauth_requests`, `mcp_oauth_grants`, and `mcp_oauth_codes`.
