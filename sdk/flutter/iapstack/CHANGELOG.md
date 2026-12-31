# Changelog

Versions follow the shared IAPStack SDK release train. The full cross-SDK notes
are in [sdk/CHANGELOG.md](https://github.com/imariman/iapstack/blob/main/sdk/CHANGELOG.md).

## 0.1.0-sdk.4

### Breaking

- `externalCustomerId` is validated against the server's identifier rule before
  a request is sent: empty IDs, surrounding whitespace (matching Go's
  `strings.TrimSpace`), C0/DEL/C1 control characters, and unpaired UTF-16
  surrogates are rejected. The error message now reads "must be non-empty valid
  Unicode without surrounding whitespace or control characters".

### Added

- Entitlement `reason` can be `manual_grant` for an administrator's audited
  grant (not a store purchase). `grantsAccess` still checks only `access` and
  `effective_ends_at`.

## 0.1.0-sdk.3

First pub.dev release. Earlier `0.1.0-dev.N` builds were only available from
the repository.

### Breaking

- A later restore batch failure that is not an `IapStackException` is wrapped in
  `IapStackIncompleteRestoreException`. Catch that type and read `cause`.
  `IapStackApiException`, `IapStackTransportException`,
  `IapStackTimeoutException` and `IapStackProtocolException` keep their types.
  A failure before any batch succeeds is rethrown unchanged.
- `IapStackException` is sealed. An exhaustive `switch` on it needs a branch for
  `IapStackIncompleteRestoreException`, or a `default` branch.

### Added

- `committedRestoreResults` and `restoreSkips` on `IapStackException`, set only
  after a restore batch has already succeeded, and `restorePageLimitReached`.
- `RestoreResult.skipped` and `RestoreResult.pageLimitReached`.
- `RestoreSkipCounts.unsigned`, included in `total`.
