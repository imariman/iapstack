# IAPStack v0.1 Threat Model and Security Release Checklist

This document defines the security boundary for the self-hosted Apple App Store,
Google Play, and Huawei AppGallery lifetime and subscription vertical slices. It
applies to the `server`, `api`, `worker`, and `migrate` modes, PostgreSQL 18, the embedded
operations dashboard, the Flutter SDKs, provider integrations, and outbound
application webhooks.

## Security objectives

IAPStack must:

- grant or remove access only from authenticated, authoritative provider state;
- isolate every project, application, customer, credential, purchase, and webhook;
- avoid storing plaintext provider credentials, purchase evidence, notification
  payloads, or webhook signing secrets in PostgreSQL;
- remain idempotent under duplicate requests, notifications, reconciliation, worker
  restarts, and webhook retries;
- expose only bounded, redacted errors, logs, metrics, and administration responses;
- fail closed when authentication, signature verification, protection, persistence, or
  provider consistency checks fail.

Availability against a volumetric denial-of-service attack, a malicious host
administrator, a compromised process with access to all runtime secrets, and a
compromised provider signing or API authority are outside the application boundary. Operators must
provide host hardening, TLS termination, ingress limits, network policy, monitoring,
secret management, and backup security.

## Assets and trust boundaries

The highest-value assets are protection root keys, bearer API keys, Apple, Google, and
Huawei credentials and trust configuration, signed purchase evidence, external customer
identifiers, entitlement projections, webhook signing secrets, PostgreSQL contents,
and encrypted backups.

```text
Flutter application
    | customer session + signed provider purchase over TLS
    v
TLS ingress -> API/dashboard -> PostgreSQL
                 |                 ^
                 | protected jobs  | atomic state and audit data
                 v                 |
               Worker ------------+
                 |                      |
                 | OAuth/order/subscription queries
                 v                      v
            Store APIs           Application webhook
```

Each arrow is a trust boundary. TLS is expected between external parties and the
deployment ingress. Provider and webhook clients require HTTPS. The default Compose
network is a single-host development baseline; multi-host production deployments must
also protect database traffic.

## Attacker capabilities

The model assumes an attacker may send arbitrary HTTP methods, headers, JSON, signed
evidence copied from another user or application, duplicate notifications, stale
webhook events, malicious webhook URLs, slow requests, oversized responses, invalid
provider responses, and concurrent requests. An attacker may know project and
application identifiers and may obtain one customer session. That session must not
authorize another application, customer, or any administrator route. Durable
application bearers remain restricted to trusted host backends that mint sessions
after authenticating their users.

API keys have three roles. An `admin` key reaches every project on `/v1/admin` routes.
An `application` key is a data-plane credential for one application. An `agent` key is
scoped to one project, is read-only unless created with `allow_writes`, and
authenticates only on the opt-in [MCP endpoint](mcp.md) at `/mcp`; every `/v1` route
rejects it. `/mcp` accepts only stored agent and admin bearers: application keys, the
bootstrap credential, and dashboard sessions are rejected. MCP tools call the same
control-plane authorization as `/v1`, so an agent key cannot read or write another
project, and tool output treats customer-supplied strings as untrusted data and never
includes secrets, purchase evidence, ciphertext, or fingerprints. Only agent keys
created with `allow_writes` and admin keys are offered the six write tools (manual
grants, customer aliases, and catalog definitions), and the shared write gate checks
every write call. Credentials, webhook secrets, API keys, sessions, customer merges,
financial reports, and project or application creation stay out of MCP. Aliases and
manual grants record the acting key and the channel (`api`, `dashboard`, `mcp`, or
`import`); definition writes over MCP are recorded only in the tool call log. See
[ADR-0008](adr/0008-mcp-endpoint-for-agents.md).

The model also assumes a database-only attacker does not possess the protection roots,
and a network attacker does not defeat correctly configured TLS. If those assumptions
fail, incident response and secret rotation are required.

## Threat register

| ID | Threat | Application controls | Required operational control or residual risk |
| --- | --- | --- | --- |
| T01 | Stolen or guessed administrator/application bearer, dashboard session, or customer session | Generated keys contain 256-bit random secrets, only Argon2id verifiers are stored, bootstrap comparison is constant-time, bootstrap keys shorter than 32 bytes are rejected, bootstrap credentials and bootstrap dashboard sessions automatically retire once a stored administrator key or an administrator account exists, and every route enforces role and application scope. Administrator account passwords need at least 12 characters and are stored only as Argon2id verifiers; five consecutive wrong passwords lock the account for five minutes and every further wrong password locks it again until a sign-in succeeds; an unknown username costs the same derivation as a wrong password; password sign-in is accepted only from the dashboard's own origin; sign-in derivations and account-management derivations each run in their own single slot and queue for up to three seconds, so a sign-in flood cannot take the capacity that API key authentication or account management needs; a password change moves the account to a new session generation that is compared instead of timestamps, so ending sessions does not depend on the clocks of the processes involved. Customer sessions are encrypted, customer-bound, expire after 15 minutes, and require a still-active issuer key. Dashboard sessions are encrypted, expire after 12 hours, remain inaccessible to JavaScript in a Secure HttpOnly cookie, and re-check stored issuer-key revocation; a session issued by an administrator account ends when the account is deleted or its password changes. Stored-key listing is secret-free; revocation is idempotent, and key revocation and account deletion atomically preserve one administrator credential. | TLS and ingress rate limits are mandatory. An administrator password is chosen by a person and is weaker than a generated key: use a password manager, and rate-limit `/v1/admin/dashboard-session` at the ingress, because the per-account lock bounds guessing against one account but a locked account answers differently from an unknown username and can be kept locked by anyone who knows the username, and because a sustained flood of sign-in attempts can still make password sign-in answer 503 while keys keep working. `iapstack admin reset-password` resets any account for whoever can run the binary against the database, so that access is equivalent to administrator access. Keep durable application bearers in trusted host backends, clear the bootstrap key from environment config as cleanup after provisioning, and rotate through a replacement bearer before revoking the old key. |
| T02 | Cross-project or cross-application access | Principals carry durable project/application scope; repositories and protection authenticated data include both identifiers; scope failures return the same unauthorized envelope. | Treat identifier disclosure as expected and rely on authorization, not identifier secrecy. Keep scope regression tests in the release gate. |
| T03 | Outbound SSRF, DNS rebinding, or redirect escape | Webhook and configurable Huawei provider endpoints accept only absolute HTTPS URLs without user information or fragments. Every A/AAAA result is validated at connection time, the connection is pinned to a validated IP, mixed public/private answers are rejected by default, proxies and redirects are disabled, and response size/time are bounded. | Private-network webhook and Huawei provider access are independently disabled by default. When either is explicitly enabled, infrastructure egress allowlisting becomes mandatory because the corresponding address blocking is intentionally bypassed. |
| T04 | Forged, cross-customer, or replayed provider notification | Huawei subscription signatures are verified before acknowledgement. Legacy V2 ORDER callbacks have no equivalent signature, so the protected token fingerprint must resolve to a previously verified purchase with the same application, product, and kind in the same transaction that inserts the inbox row. Google Play pushes require a Google-signed OIDC token with exact audience and verified service-account email, exact Pub/Sub subscription and package scope, and one strict RTDN variant. Strict normalized envelopes share one protected inbox identity. Workers query authoritative provider state; unknown notification tokens fail permanently and cannot change access. | Apply ingress limits to bound repeated valid evidence. A leaked Huawei purchase token, compromised Huawei signing material, or a compromised configured Google push principal is outside this boundary. |
| T05 | Forged or replayed purchase verification | Huawei and Apple signed evidence is checked locally; all providers are queried for authoritative server state. Application, product, purchase token or transaction identity, and customer bindings must match before the atomic persistence transaction. Duplicate evidence produces one logical projection. | Mobile clients are untrusted. Never grant access from Flutter SDK or store state without the server entitlement response. |
| T06 | Webhook payload tampering or receiver replay | Each immutable outbox body is signed with HMAC-SHA-256 over the versioned `v2` MAC input `v2\\n<event_id>\\n<timestamp>\\n<raw_body>`. Redirects, response size, attempts, and retryable statuses are bounded. | Receivers must verify the raw body and authenticated event ID, reject `v1` signatures, enforce a timestamp tolerance, and atomically deduplicate event IDs. Delivery is at-least-once, not exactly-once. |
| T07 | Queue race, crash, or duplicate side effects | River owns transactional claims, retries, stale-job recovery, unique scheduling, bounded attempts, and shutdown. Projection and outbox insertion share the verification transaction. | Monitor available, retryable, running, cancelled, and discarded queue states. Retain terminal metadata for the configured audit period. |
| T08 | Database disclosure or ciphertext substitution | AES-256-GCM values use random nonces, versioned key IDs, HKDF-derived subkeys, and project/application/purpose authenticated data. Stable fingerprints use a separate HMAC root. API keys use one-way memory-hard verifiers. | A database plus runtime-root compromise exposes protected data. Separate database and secret-manager access, encrypt backups, and retain old encryption keys until rotation completes. |
| T09 | Secret or purchase leakage through logs, metrics, errors, or dashboard | Access logs use route patterns and bounded request IDs; provider and worker failures expose stable codes; metrics use bounded labels and allow-list HTTP methods with one `OTHER` bucket; `/metrics` is disabled without a dedicated bearer and verifies configured credentials in constant time; direct OTLP export requires HTTPS and a write-only secret; admin reads omit ciphertext, fingerprints, secrets, tokens, and payloads; JSON responses are `no-store`. | Restrict Render logs and Grafana membership to administrators, keep Grafana anonymous/public sharing disabled, and do not add user/provider values as metric labels or error text. |
| T10 | Slow request, oversized input/output, authentication amplification, or worker exhaustion | HTTP header/body/read/write/idle limits, provider and webhook timeouts, bounded provider/webhook responses, fail-fast Argon2id concurrency, worker concurrency, per-job deadlines, and maximum attempts constrain resource use. | A distributed rate limiter and volumetric protection remain ingress responsibilities in v0.1. |
| T11 | Dashboard session theft, CSRF, or browser injection | The dashboard exchanges the administrator bearer once, clears the input, and uses an encrypted 12-hour cookie with `Secure`, `HttpOnly`, `SameSite=Strict`, an admin-only path, and same-origin mutation proof. It also applies `no-store`, a restrictive CSP, frame denial, MIME sniffing denial, and no third-party scripts. | Use a trusted, patched browser over TLS. Same-origin script execution or a hostile browser extension can still act with the session even though it cannot read the cookie; use a dedicated administration origin where possible. |
| T12 | Dependency, image, or migration compromise | Go dependencies are pinned, CI runs formatting, vet, race, integration, migration lifecycle, contract, and container smoke checks; the runtime image is multi-stage, non-root, and read-only compatible. | Review dependency and base-image updates, pin deployed image digests, scan release images, protect CI credentials, and back up before migrations. |
| T13 | MCP OAuth client abuse, open redirect, authorization-code interception, or token replay | Opt-in OAuth 2.1 (`IAPSTACK_MCP_OAUTH_ENABLED=true`) requires an explicit origin-only `IAPSTACK_PUBLIC_URL` (never derived from `Host`), rejects plain PKCE and enforces `S256`, requires strict RFC 8707 resource binding to `<public_url>/mcp`, validates redirect URIs (HTTPS with no userinfo/fragment/private IP or loopback HTTP per RFC 8252), never redirects to an unverified `redirect_uri`, enforces per-IP and global rate limits on `/oauth/register`, `/oauth/authorize`, `/oauth/token`, and `/oauth/revoke`, opportunistically prunes abandoned clients older than 30 days and expired requests older than 24 hours, requires an authenticated non-bootstrap administrator session for consent approval, hashes all codes and tokens with SHA-256, uses short-lived 1-hour access tokens (`iapm_`) and rotating 30-day refresh tokens (`iapr_`), and revokes the full grant on code or refresh-token replay. | Apply ingress rate limits on `/oauth/register`, `/oauth/authorize`, `/oauth/token`, and `/oauth/revoke` in multi-instance deployments, review the client name and callback host before approving consent, prefer Read only unless writes are needed, and revoke unused grants in the dashboard. |

## Security invariants

The following conditions are release-blocking:

1. No entitlement write occurs after signature, scope, catalog, customer-binding,
   protection, provider, or transaction failure.
2. Duplicate verification, restore, notification, reconciliation, or worker recovery
   does not create an additional logical entitlement change or outbox event.
3. A bearer for one application cannot read or mutate another application, an
   application bearer cannot use administrator routes, and a customer session
   cannot read or mutate another customer.
4. Plaintext credentials, signing secrets, access tokens, purchase tokens, purchase
   payloads, ciphertext, and fingerprints do not appear in HTTP errors, dashboard
   responses, access logs, provider logs, or metric labels.
5. Outbound webhook delivery cannot reach a non-public address unless the operator has
   explicitly enabled the private-network override; configurable Huawei provider endpoints
   always remain public-network-only.
6. Notification acknowledgement occurs only after provider signature validation or an
   explicitly enforced application-scoped purchase-reference authentication, followed by
   durable protected inbox insertion.

## Release security checklist

### Code and automated gates

- [ ] `gofmt -w .` produces no diff.
- [ ] `go vet ./...` succeeds.
- [ ] `go test -race -count=1 ./...` succeeds.
- [ ] PostgreSQL integration tests run against a clean PostgreSQL 18 database.
- [ ] Every migration applies, rolls back, and reapplies.
- [ ] OpenAPI contract validation and dashboard/Flutter checks succeed.
- [ ] The container smoke test confirms non-root and read-only filesystem operation.
- [ ] `./deploy/e2e/run.sh` passes lifetime, refund/revocation, duplicate notification,
  worker restart, entitlement, metrics, and signed webhook assertions.
- [ ] SSRF tests cover literal private ranges, IPv4-mapped IPv6, CGNAT, link-local,
  mixed DNS answers, redirect refusal, timeout, and bounded responses.
- [ ] Security regression tests cover signature tampering, application/product/customer
  mismatch, cross-scope auth, notification canonical replay, protected-data
  authentication, stable error codes, and log/dashboard redaction.

### Deployment review

- [ ] Public traffic terminates at trusted TLS ingress; HTTP redirects to HTTPS.
- [ ] API, dashboard, metrics, worker probes, and PostgreSQL have the intended network
  exposure and firewall rules.
- [ ] Ingress rate limits and maximum connection counts are configured.
- [ ] Protection roots, PostgreSQL credentials, provider credentials, webhook secrets,
  and bearers come from a secret manager rather than committed environment files.
- [ ] The bootstrap admin key is at least 32 random bytes, an administrator account or
  a stored administrator key exists (which retires it), and it is either cleared from
  the runtime or kept deliberately as a dormant break-glass credential.
- [ ] Every administrator account uses a unique password from a password manager, and
  the ingress rate-limits `/v1/admin/dashboard-session`.
- [ ] `IAPSTACK_WEBHOOK_ALLOW_PRIVATE_NETWORKS` is `false`, or an approved egress
  allowlist documents every permitted internal destination.
- [ ] `IAPSTACK_HUAWEI_ALLOW_PRIVATE_NETWORKS` is `false`, or an approved egress
  allowlist documents every permitted internal provider destination.
- [ ] PostgreSQL TLS verification is enabled when database traffic crosses hosts.
- [ ] Backup encryption, restore access, restoration rehearsal, image digest rollback,
  and encryption-key retention have been verified.
- [ ] Webhook receivers verify the HMAC over raw bytes, enforce timestamp tolerance,
  and deduplicate event IDs before applying state.
- [ ] Alerts exist for readiness failure, provider failures, queue backlog/discards,
  webhook terminal failures, elevated unauthorized responses, and unexpected restarts.

### Manual real-provider gates

- [ ] Apple App Store, Google Play, and Huawei AppGallery test accounts, applications,
  products, credentials, installed builds, and notification endpoints pass the
  provider-specific readiness checks.
- [ ] Non-consumable purchase and duplicate restore remain idempotent on all three stores.
- [ ] Each provider's required subscription renewal, cancellation, expiration, billing
  recovery, refund, and revocation scenarios produce the expected entitlement state.
- [ ] Invalid evidence and wrong application/product/customer bindings produce no
  entitlement, provider acknowledgement, or outbox write.
- [ ] Duplicate and missed-notification recovery converges through an authoritative
  provider query on all three stores.
- [ ] Application webhook verification succeeds using the exact production receiver
  implementation and rejects tampered, stale, and duplicate events.
- [ ] The schema-v2 secret-free aggregate evidence passes `go run ./cmd/iapstack-release`,
  contains all three provider gates, and names the exact candidate commit and CI run.
- [ ] The evidence-only merge passes main CI and the protected `Release`
  workflow publishes the tag, image digest, SBOM, provenance, and evidence asset.

Any unchecked release-blocking invariant or code gate prevents a v0.1 release candidate
or stable release.
Operational checklist exceptions require a written deployment-specific risk acceptance.
Execute and record this section using the
[`v0.1.0-rc.1 three-provider release runbook`](releases/v0.1.0-rc.1.md).
