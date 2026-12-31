# SDK changelog

## 0.1.0-sdk.4

### Breaking

- Huawei (Flutter and Kotlin): `purchaseAndVerify`, `restorePurchases`, and
  `HuaweiPurchaseEvidence.toSubmission` reject an `externalCustomerId` that is
  empty, has surrounding whitespace, or contains a control character or an
  unpaired surrogate. The check runs before the purchase UI opens and before
  restore reads any page. A padded ID on restore used to skip every owned row
  and return an empty success; it now throws `ArgumentError` (Flutter) or
  `IllegalArgumentException` (Kotlin).
- Every other client SDK now applies the server's identifier rule to
  `externalCustomerId` before the store charges or a request is sent: Flutter
  core, Google Play, and Apple, Kotlin core and Google Play, Swift, TypeScript
  host, React Native (JavaScript and the Android bridge), and Go host. Besides
  empty and padded IDs, they reject an ID with a C0 control character, DEL, or
  a C1 control character, and an unpaired UTF-16 surrogate (Go: invalid
  UTF-8), which the server refused only after the charge. Google Play's
  `launchPurchase` rejects such an ID before Play Billing opens, in
  `GooglePlayIapStack` and in the exported platforms (Flutter
  `GooglePlayPluginPlatform`, Kotlin `BillingClientGooglePlayPlatform`).
  Surrounding whitespace follows Go's `strings.TrimSpace` in every SDK, Huawei
  and Swift included, so a leading or trailing U+FEFF is now accepted. Error
  types are unchanged; the messages now read "must be non-empty valid Unicode
  without surrounding whitespace or control characters" (Go says "valid
  UTF-8"). Google Play keeps its 64-character `obfuscatedAccountId` limit,
  now with its own message ("must be at most 64 characters"), and its
  `GooglePlayPurchaseEvidence.toSubmission` applies the same checks. The
  Kotlin and Swift session loaders and the React Native session bootstrap
  reject a session whose `external_customer_id` breaks the rule. Apple: Swift
  `IAPStackClient.getEntitlements`, `PurchaseSubmission`, and Flutter
  `ApplePurchaseEvidence.toSubmission` apply the rule; the Apple purchase and
  restore paths still require a lowercase UUID. The shared cases are in
  `contracts/test-vectors/external-customer-ids.json`.

### Added

- Go and TypeScript host webhook verifiers accept `entitlement.changed`
  schema version 3. The server emits it when an administrator's manual grant
  is the projection source. Version 3 requires `source` `manual` and
  `source_manual_grant_id`, and rejects `source_observation_id` and
  `source_import_id`. A manual grant is not store evidence. Version 1 and 2
  decoding is unchanged, except that a `source_manual_grant_id` on either is
  rejected. Earlier SDK releases reject version 3 events. Only manual-grant
  events use version 3; store events stay on version 1 and import events on
  version 2.
- Entitlement `reason` can be `manual_grant`: an administrator's audited grant,
  not a store purchase. Every SDK decodes it as a forward-compatible string and
  `grantsAccess` still checks only `access` and `effective_ends_at`.

### Changed

- Flutter Google Play requires `in_app_purchase_android` `>=0.5.2 <0.5.6`
  (was `^0.5.2`). Product queries and purchase updates read Billing response
  codes through plugin internals outside its semver, so the cap moves only
  after drift tests pass against a new release. 0.5.5 is the newest release,
  so no release is excluded yet. An app that needs a later release gets a pub
  version conflict until the cap moves. See "Dependency on
  in_app_purchase_android" in the package README.

## 0.1.0-sdk.3

### Breaking

- Huawei restore no longer throws `restore_page_limit`. It submits the pages
  already read and returns `pageLimitReached` instead. That result cannot be
  resumed; raise `maxRestorePagesPerKind` to include older rows.
- Swift: a later-batch restore failure now throws `IAPStackIncompleteRestoreError`
  instead of the original error. That type did not exist in 0.1.0-sdk.2, so a
  `catch` of `IAPStackSDKError` (or another original error) no longer matches.
  Catch `IAPStackIncompleteRestoreError` and read `underlying` for the original
  error. `committedResults` are the batches the server already accepted.
  A failure before any batch succeeds is still the original error.
- Kotlin: a later-batch failure that is not an `IapStackException` is wrapped
  in `IapStackIncompleteRestoreException`. That type did not exist in
  0.1.0-sdk.2, so a `catch` of the original exception no longer matches. Catch
  `IapStackIncompleteRestoreException` and read `cause`. `IapStackException`
  failures, including `IapStackApiException`, are still thrown as that same
  type. A failure before any batch succeeds is still the original error.
- Flutter: a later-batch failure that is not an `IapStackException` is wrapped
  in `IapStackIncompleteRestoreException`. Catch that type and read `cause`.
  `IapStackApiException`, `IapStackTransportException`, `IapStackTimeoutException`,
  and `IapStackProtocolException` stay those types, so an existing
  `on IapStackApiException` catch still matches. A failure before any batch
  succeeds is rethrown unchanged.
- Kotlin and Flutter: `IapStackException` is sealed (`IapStackErrors.kt`,
  `errors.dart`). `IapStackIncompleteRestoreException` is a new subtype, so an
  exhaustive `when` or `switch` on `IapStackException` with no `else` or
  `default` fails to compile. Add a branch for
  `IapStackIncompleteRestoreException`, or an `else` / `default` branch.
- React Native (Android and iOS): a product that grants nothing, and an
  unresolved purchase, emit `pending` and never `verified`. That includes an
  empty entitlement list and a purchase that stays unresolved while another
  entitlement already grants access. An app that waits only for `verified` can
  hang. Wait with a timeout, or read `grantsAccess` before unlocking.
- React Native: `RestoreResult` has two new required fields, `skipped`
  (`RestoreSkipCounts`) and `pageLimitReached`. A `RestoreResult` literal, such
  as a test double or a mocked `restore()` value, no longer type-checks until
  it sets both. `IapStackStore.restore()` fills them from the native companion;
  `IapStackClient.restorePurchases` returns zero counts and `false`.
- React Native: when restore stops after the server accepted at least one
  batch, `IapStackStore.restore()` rejects with `IapStackIncompleteRestoreError`
  instead of the native rejection. That happens when a later batch fails, or on
  iOS when StoreKit cannot finish a transaction from an accepted batch. That
  type did not exist in 0.1.0-sdk.2. `code` and `message` are the underlying
  failure's, and an API failure's `statusCode`, `retryable`, `retryAfterMs`,
  and `requestId` are fields on the error. `userInfo`, `domain`, and the native
  stack are no longer on the thrown error; read them from `cause`, the original
  rejection. A failure before any batch is accepted is still the original
  rejection.
- TypeScript host: aborting after a parsed 429 or 5xx body, before the backoff
  wait, rejects with `AbortError` instead of `APIError`. A `catch` of
  `APIError` no longer matches that cancel. Catch `AbortError`.
- Flutter Apple: `completePurchase` throws `AppleIapStackException` with code
  `transaction_not_finishable` when `pendingCompletion` is true and the
  purchase has no StoreKit transaction id. `verifyPurchase` throws the same
  error for such a purchase before it contacts IAPStack. Before, completion
  returned without finishing and StoreKit kept the transaction open.
- Flutter Apple: when every restore batch is accepted but StoreKit cannot
  finish a row, `restorePurchases` throws `IapStackIncompleteRestoreException`
  with `committedRestoreResults`, as Swift throws
  `IAPStackIncompleteRestoreError`.
- Flutter Apple requires `in_app_purchase_storekit` 0.4.16, so the minimum is
  now Dart 3.11 and Flutter 3.41. That version adds
  `SK2Transaction.currentEntitlements()`, which restore needs.

### Fixed

- Flutter Apple `restorePurchases` finishes unfinished StoreKit transactions
  after IAPStack accepts the batch that carried them, as Swift does. Rows in a
  failed batch stay unfinished. Restored rows can now have
  `pendingCompletion == true`.
- Flutter Apple `completePurchase` finishes a transaction by its StoreKit id
  when this platform did not cache the update, for example one delivered to
  another `ApplePluginPlatform`. Before, it returned without finishing.
- Flutter Apple `restorePurchases` submits finished current entitlements. The
  plugin returns history rows without a JWS, so on a real device restore
  submitted only unfinished rows and dropped the rest without counting them.
  Restore now takes the JWS from `currentEntitlements()`. Finished rows that
  still have no JWS, such as earlier renewals, are counted on
  `skipped.unsigned`. Swift still submits them. A current entitlement that
  StoreKit cannot verify is skipped, as in Swift. Before, it failed the whole
  restore with `apple_restore_failed`.

### Added

- Flutter: `iapstack`, `iapstack_apple`, `iapstack_google_play` and
  `iapstack_huawei` join the SDK release train and are published to pub.dev.
  They move from `0.1.0-dev.1` to `0.1.0-sdk.3`, and the companions depend on
  the exact same `iapstack` version instead of a repository path.
- `committedRestoreResults` and `restoreSkips` on Kotlin and Flutter
  `IapStackException`, set only after a restore batch has already succeeded.
  `restorePageLimitReached` is set on that same error when Huawei had already
  hit its page cap. Swift exposes the same information as `committedResults`
  and `skipped` on `IAPStackIncompleteRestoreError`.
- `RestoreResult.skipped` (`unbound`, `differentCustomer`, `unknownProduct`,
  `multipleProducts`) and `RestoreResult.pageLimitReached`. Direct HTTP
  `fromJson` still reads only `results`.
- React Native: `RestoreSkipCounts`, `decodeRestoreSkipCounts`,
  `RestoreResult.skipped`, `RestoreResult.pageLimitReached`, and
  `IapStackIncompleteRestoreError` (`committedResults`, `skipped`,
  `pageLimitReached`, and the API failure fields).
- Flutter: `RestoreSkipCounts.unsigned`, included in `total`. Flutter Apple
  counts restore rows with no JWS there. Swift and Kotlin have no such count.

### Fixed

- Swift and React Native iOS: Apple verify and restore no longer send a
  `storefront` customer binding. The API rejected it with 400
  `invalid_request`, so the StoreKit transaction was never finished.
- Swift and React Native iOS: `verified_at`, `effective_starts_at`, and
  `effective_ends_at` with a fractional second (`2026-11-01T21:52:49.28412077Z`)
  decode instead of throwing `protocolError`. The fraction is kept below a
  millisecond. React Native receives these dates cut to milliseconds, with
  `effective_ends_at` rounded down and `effective_starts_at` rounded up. A
  timestamp with surrounding whitespace is now rejected.

## 0.1.0-sdk.2

Released with #223 and #226. These notes stay with that version.

### Breaking

- Google Play: `GooglePlayPurchase.canVerify` is false while Play reports
  pending. An automatic listener should wait for purchased or restored.
  `verifyPurchase` still accepts a pending purchase when the caller submits it.
  Do not unlock access until `grantsAccess` is true.
- `GooglePlayIapStackException.retryable` is new and defaults to false. A Play
  Billing disconnect sets it to true and starts one reconnect. The in-flight
  call still fails.
- React Native: `StoreEvent` includes `{type: 'pending'}`. A TypeScript
  `switch` that was exhaustive on `verified` and `error` does not compile until
  it handles `pending`. A pending Play purchase, and a verification the server
  leaves unresolved, arrives as `pending` instead of `verified`.
- TypeScript host: a caller abort rejects with `AbortError`, including an abort
  during retry backoff. `instanceof TransportError` does not match it. The
  client's own attempt deadline is still `TimeoutError`.

### Fixed

- Go retry cancellation returns `context.Canceled` instead of the previous
  API, timeout, or transport error.
- Flutter `getOffering` clears its in-memory body on HTTP 404 and returns the
  fallback, so a removed offering is not shown again.
- StoreKit purchase listeners share one `Transaction.updates` pass. Each new
  pass reads `Transaction.unfinished` once and dedupes that replay.
- Huawei `purchaseAndVerify` rejects a customer id with surrounding whitespace
  before the store purchase UI opens.
- React Native keeps store events until a listener attaches, and delivers a
  replay before any event that arrives during it.
