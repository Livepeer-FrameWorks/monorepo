# @livepeer-frameworks/api

## 0.6.0

### Minor Changes

- 41a4479: `MediaViewerProtocol` names every playback format an edge serves: `LLHLS`, `MSS`, `FMP4`, `THREEGP`, `MP3`, `FLAC`, `WAV`, `OGG`, `JPG`, `MJPG`, `JSON` and `SRT_SUBTITLE` are new; `HLS_CMAF` and `SMOOTHSTREAMING` keep working. `SRT` is the `srt://` pull and `SRT_SUBTITLE` the SubRip file. `MEWS_WEBM` is deprecated: no edge serves WebM over WebSocket, so the gateway refuses it. `ViewerEndpoint.formats` describes each output of an endpoint: its `outputs` key, `protocol` value, format id, URL, media type, transport and kind.

- Start the 0.6 SDK line, which needs FrameWorks v0.3.19 or later: `minServerVersion` is `v0.3.19`, and the client rejects a stable gateway below it with `ServerTooOldError`. Use the 0.5 line against older releases.

  Breaking: the `CreateStreamKey`, `DeleteStreamKey` and `ListStreamKeys` operations (`createStreamKey`, `deleteStreamKey` and `listStreamKeys` on `getSdk`) and the `StreamKeyFields` fragment are removed. A stream has exactly one key. The `createStreamKey` and `deleteStreamKey` mutations and the `streamKeysConnection` query are deprecated in the schema, and the server refuses creating or deleting a key. Read the key with `GetStreamKey` and rotate it with `RefreshStreamKey`.

  Breaking: `Cluster` selections (`GetCluster`, the cluster connections and `CreateEdgeCluster`) no longer select `maxBandwidthMbps`, which is deprecated. They select `capacity` (`ClusterCapacity`) instead: `egressBudgetBytesPerSec`, `ingressBudgetBytesPerSec`, `egressUsableBytesPerSec`, `ingressUsableBytesPerSec` and `defaultBudgetNodes`. `InfrastructureNode` selections gain `capacity` (`NodeCapacity`: per-direction budget, its `CapacityBudgetSource`, `revision`, `appliedRevision` and `updatedAt`), and the new `SetNodeCapacity` mutation sets a node's budget against its `expectedRevision`. `NetworkStatus` cluster entries gain `egressUsableMbps` and `defaultBudgetNodes`.

  `BootstrapEdgeResult` gains `BootstrapEdgePending` (`clusterId`, `phase`, `retryAfterSeconds`). The packaged `BootstrapEdge` operation does not select its fields, so a pending answer arrives with `__typename: "BootstrapEdgePending"` and no other fields. Select them in a custom document if you need them.

  Stream ingest state: `GetStreamIngest` and `ListStreamIngest` read `Stream.ingest` (`StreamIngest`: `state` as `StreamIngestState` `IDLE`, `CONNECTED` or `LIVE`, plus `isLive`, `sessionId`, `connectedAt`, `liveSince`, `endedAt` and `resumableUntil`) with only `streams:read`. `DisconnectIngest` queues a stop for the current push publisher and returns `IngestDisconnectSuccess`. `RefreshStreamKey` takes `endActiveSession` (default `false`) to also end the publisher using the old key. `IngestEndpoint` gains `mkvUrl`, the HTTP Matroska push URL, and `MediaIngestProtocol` gains `MKV`.

  Media: `ListStreamRecordings` and `ListStreamClips` page through `Stream.recordings` and `Stream.clips`. `GetDvrRecording` reads one `dvrRecording`, and `ListRecordingChapters` pages its `chapters`, optionally narrowed by `rangeStartMs` and `rangeEndMs`. `StorageArtifact` selections gain `originType` and `parentRecordingId`. `CreateVodOriginalDownload` returns a `VodOriginalDownload` URL for a retained upload original, valid for 15 minutes, and `DeleteVodOriginal` schedules the original's deletion while processed playback stays available. `SetVodOriginalPolicy` sets the account default for keeping originals of new uploads (null keeps them), which `MediaRetentionPolicy` reports as `keepVodOriginals` and `effectiveKeepVodOriginals`; `CreateVodUploadInput.keepOriginal` overrides it for one upload. `GetTranscodeLadderPolicy` and `SetTranscodeLadderPolicy` read and set the account's transcode ladder (`TranscodeLadderPolicy`: `ladders`, `planDefault`, `tenantLadder`, `effectiveLadder`), and `CreateStreamInput`, `UpdateStreamInput`, `CreateVodUploadInput` and `ImportVodAssetInput` take a per-resource `transcodeLadder`. `GetRecordingEventsConnection` reads a stream's recording lifecycle events.

  Account security: `GetAuthSessionsConnection` lists the signed-in user's own sessions (`AuthSession`), `RenameAuthSession`, `RevokeAuthSession` and `RevokeOtherAuthSessions` manage them, `ChangePassword` changes the password and reports how many other sessions it revoked, and `GetSecurityActivityConnection` returns the last 90 days of `SecurityActivityEvent`s.

  Billing: `GetAutomaticTopup` and `SetAutomaticTopup` read and set automatic prepaid top-ups (`AutomaticTopupSettings`). `EnablePrepaidUsage` turns on pay-as-you-go usage from the prepaid balance and keeps an existing paid monthly subscription. `PreviewFreeCancellation` quotes a move to Free (`FreeCancellationReview`), and `ConfirmFreeCancellation` applies it with that quote's `quotedAt` and `fingerprint`. `BillingStatus.subscription` gains `automaticPrepaidUsage`, and `PrepaidBalance` gains `paymentGrace` (`PaymentGrace`).

  Events: `TenantEvents` and the webhook decoders add `stream.ended` (`StreamEnded`), `stream.ingest_disconnected` (`StreamIngestDisconnected`, with its reason as `disconnectReason`) and `recording.chapter_ready` (`RecordingChapterReady`). `StreamConnected`, `StreamLive` and `StreamIdle` carry `sessionId`.

## 0.5.1

### Patch Changes

- b6faee9: Add typed camelCase operation methods through `@livepeer-frameworks/api/operations`.
  Bind operation-specific server version checks to document identity so custom queries
  can reuse packaged operation names without borrowing their compatibility metadata.
  Preserve selected operations when exporting playground snippets, update Apollo Client 4
  examples, and normalize Bridge MCP templates without overriding GraphQL defaults.

  Preserve explicit nulls in Go raw requests, maps, and JSON scalars while omitting
  unset typed argument fields.

## 0.5.0

### Minor Changes

- 30d2f3e: New `GetBillingLifecycle` operation (`billingLifecycle` query, served from v0.3.14) returns the plan lifecycle: `effectiveBasePrice`, `operatorGrant` (the terms of a FrameWorks arrangement such as a trial, when it ends and the plan it returns to), `freeFallback` (a scheduled move to Free after a failed payment or a cancellation, with its date and stage), the pending plan change with `pendingReason` (`PendingTierReason`) and `pendingTierState` (whether a scheduled downgrade can still be cancelled), `downgradeEffectiveAt` (when a downgrade chosen now takes effect) and `freeMoveFinalAt` (until when a move to Free chosen now can be undone). `changeBillingTier` and the checkout mutations return typed refusal codes such as `OUTSTANDING_GRANT`, `PENDING_CHECKOUT` and `PAID_TERM_ENDING` in `ValidationError.code`.

## 0.4.1

### Patch Changes

- 4cd442e: `BufferState` gains `UNKNOWN`. `RebufferingEvent.previousState` is `UNKNOWN` for a stream's first buffer transition on a node, which has no earlier transition; it used to read `RECOVER`. A stream that ends while rebuffering now reports a `DRY` to `EMPTY` transition with `rebufferEnd: true`, so every rebuffer start has an end.

## 0.4.0

### Minor Changes

- f22d2b9: Start the 0.4 SDK line. Stream operations need only the `streams:*` scopes: `StreamFields` (used by `ListStreams`, `GetStream`, `CreateStream`, `UpdateStream`, and `RefreshStreamKey`) no longer selects `metrics`, which resolves from analytics and needs `analytics:read` on an API token. Live state moves to two new operations, `GetStreamMetrics` and `ListStreamMetrics`, which select `StreamMetricsFields`. Breaking: code that read `metrics` from a stream result reads it from `GetStreamMetrics` or `ListStreamMetrics` instead.

  Stream keys are publishing credentials, so on an API token they need `streams:write`: without it `Stream.streamKey` is null with a `FORBIDDEN` error at its path, and `streamKeysConnection` is refused. Stream reads need `streams:read` or `streams:write`. `StreamFields` no longer selects `streamKey`, so `ListStreams`, `GetStream`, and `UpdateStream` return no key; `CreateStream` and `RefreshStreamKey` return it as a `StreamWithKey` (the `StreamWithKeyFields` fragment), and the new `GetStreamKey` operation reads the key of one stream. Breaking: code that read `streamKey` from `ListStreams`, `GetStream`, or `UpdateStream` calls `GetStreamKey` with a `streams:write` token instead.

  A response that carries data plus errors confined to fields below a returned root field (a nullable field the server set to null, such as `metrics` for a token without `analytics:read`) now succeeds with its data in all three SDKs, and the errors go to a partial-errors handler: `onPartialErrors` on the client options or per request in TypeScript, `ClientOptions.OnPartialErrors` or `WithPartialErrors(ctx, ...)` in Go, and `on_partial_errors=` on the client or per call in Python. Errors without a path, errors that null a root field, and `UNAUTHORIZED`, `RATE_LIMITED`, and document errors still fail the call. Before, a mutation that committed could raise a `GraphQLError` because such a field failed.

## 0.3.0

### Minor Changes

- Start the 0.3 SDK line, generated from the whole public GraphQL schema. Every public root field that is not deprecated, and every argument-taking field reached from `Query` through single objects, has a generated operation (`<Op>Document` in TypeScript, a function in Go, a method in Python) with a default selection; the 44 hand-written operations stay as overrides. All 13 public subscriptions are generated in every SDK. A new `@livepeer-frameworks/api/select` entry builds typed custom selections over the schema and sends them through the client's transport, auth, retries, and typed errors. Breaking: `ListPushTargets` no longer selects `stream.id`; its result carries `stream.pushTargets` only. The schema compatibility gate covers the whole public schema from FrameWorks v0.3.11 on.

## 0.2.0

### Minor Changes

- Start the breaking 0.2 SDK line. The Python client now defaults to the hosted Bridge endpoint and exposes stable domain models such as `Stream` instead of generated operation-path class names. GraphQL schema descriptions are preserved as TypeScript JSDoc, Go documentation, and Python docstrings/Pydantic metadata so IDE completion and hover help explain operations, models, and fields in every SDK.
