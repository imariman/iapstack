# Changelog

Versions follow the shared IAPStack SDK release train and depend on the exact
same `iapstack` version. The full cross-SDK notes are in
[sdk/CHANGELOG.md](https://github.com/imariman/iapstack/blob/main/sdk/CHANGELOG.md).

## 0.1.0-sdk.4

### Breaking

- `purchaseAndVerify`, `restorePurchases`, and
  `HuaweiPurchaseEvidence.toSubmission` reject an `externalCustomerId` that is
  empty, has surrounding whitespace (matching Go's `strings.TrimSpace`), or
  contains a control character or unpaired UTF-16 surrogate. They throw
  `ArgumentError` before checkout opens or restore reads any page.

### Changed

- Depends on `iapstack` 0.1.0-sdk.4.

## 0.1.0-sdk.3

First pub.dev release. Earlier `0.1.0-dev.N` builds were only available from
the repository.

### Breaking

- Restore no longer throws `restore_page_limit`. It submits the pages already
  read and returns `pageLimitReached` instead. That result cannot be resumed;
  raise `maxRestorePagesPerKind` to include older rows.
- Depends on `iapstack` 0.1.0-sdk.3. Restore failures after an accepted batch
  are reported through `IapStackIncompleteRestoreException`; see the `iapstack`
  changelog.
