# @livepeer-frameworks/player-core

## 0.8.0

### Minor Changes

- 7828759: The player's viewer protocols and output-key source types come from the platform's playback format registry, exported as `PLAYBACK_FORMATS` with `parsePlaybackFormat` and `playbackFormatForOutputKey`. `viewerProtocol` accepts every format the gateway serves, including `LLHLS`, `MSS`, `FMP4`, `THREEGP`, `MP3`, `FLAC`, `WAV`, `OGG`, `JPG`, `MJPG`, `JSON` and `SRT_SUBTITLE`. An `MKV` pin now requires the gateway's Matroska output and no longer accepts WebM. The `SRT` output key is the `srt://` pull; SubRip subtitles are `SRT_SUBTITLE`. The `MEWS_WEBM` output, which no edge serves, is no longer offered to the WebSocket player.

### Patch Changes

- Updated dependencies [41a4479]
  - @livepeer-frameworks/api@0.7.0

## 0.7.4

### Patch Changes

- 9452c8e: The player now sends its playback token on its own Mist stream info requests (`json_<stream>.js` over HTTP and WebSocket, including the metadata track socket): as `fwjwt` (or `jwt` to a directly reached MistServer) with query transport, and as `Authorization: Bearer` on HTTP requests with header transport. FrameWorks edges answer a protected stream's stream info only to a request that passes its playback policy, so earlier player versions cannot read the stream info of a stream protected with query transport.
- 0ecf688: The player shows "This stream isn't public yet" when the gateway refuses playback with `STREAM_NOT_PUBLIC` (reason `tenant_unverified`): the stream belongs to an account that is not verified yet, so only its owner can preview it. The player does not retry the refusal.

## 0.7.3

### Patch Changes

- player-core: an audio track that Mist reports as `EAC-3` maps to the `ec-3` codec string, so MSE and WebCodecs playback decode it. The stream info label shows `EAC-3` for E-AC-3 tracks instead of `AC3`. `WEBRTC_INCOMPATIBLE_CODECS.audio` includes `EAC-3`. Without `RTCRtpSender.getCapabilities()`, a codec on the incompatible list counts as unsupported for WebRTC even when its MIME type also matches the compatible list.

  player-react: `IdleScreen` clears every pending bubble animation timer on unmount, not only the first one, so no state update runs after the component is gone.

- Updated dependencies
  - @livepeer-frameworks/api@0.6.0

## 0.7.2

### Patch Changes

- 48c57d0: `PlayerController.attach()` and `registerPlayer()` no longer start a background load of every built-in player module into the global player manager. Players load only for the stream being initialized, on the controller's own manager, inside `initializePlayer`, so a failed player chunk no longer surfaces as an unhandled promise rejection and no load keeps running after the controller is destroyed.
- 771a743: The `./player.css`, `./styles.css` and `./themes/*.css` exports and the `style` field point at the shipped `src/styles/` stylesheets, which are byte-identical to the `dist/` copies, so a CSS `@import` of them resolves from a workspace checkout that has not been built.

## 0.7.1

### Patch Changes

- Updated dependencies [30d2f3e]
  - @livepeer-frameworks/api@0.5.0

## 0.7.0

### Minor Changes

- 08f04dd: `DEFAULT_GATEWAY_URL` is exported, so a page can tell whether its `gatewayUrl` is the official FrameWorks Gateway.

### Patch Changes

- f5c8759: With pre-resolved `endpoints`, the player rules out Mist only when the edge answers `json_<name>.js` with HTTP 404 or a reply that is not Mist JSON. A network error or another HTTP error repeats the lookup with backoff; once Mist answers, the player takes that edge's sources and tracks and starts stream-state polling. A Mist `Could not retrieve stream` reply, which Mist sends for a name it does not know, plays the URL without opening stream-state or metadata sockets for that name.
- Updated dependencies [30d2f3e]
  - @livepeer-frameworks/api@0.5.0

## 0.6.4

### Patch Changes

- 4721b31: Pre-resolved endpoints on a host without MistServer no longer open Mist stream-state or metadata sockets. Set `baseUrl` to keep both on a known Mist edge.
- f8d56f2: A pre-resolved endpoint on a Mist edge keeps polling stream state when Mist answers with an error such as "Stream is offline", so the player picks the stream up when it comes online.

## 0.6.3

### Patch Changes

- Updated dependencies [f22d2b9]
  - @livepeer-frameworks/api@0.4.0

## 0.6.2

### Patch Changes

- Updated dependencies
  - @livepeer-frameworks/api@0.3.0

## 0.6.1

### Patch Changes

- Updated dependencies
  - @livepeer-frameworks/api@0.2.0

## 0.6.0

### Minor Changes

- Viewer and ingest resolution send the typed `ResolveViewerEndpoint` and `ResolveIngestEndpoint` documents from
  `@livepeer-frameworks/api`, now a dependency of the core packages. Each gateway's `serverInfo` is probed once per
  page: a gateway older than FrameWorks v0.3.11, or one without `serverInfo`, is refused with `ServerTooOldError`
  (`GatewayClient.resolve()` and `IngestClient.resolve()` reject with it, and the status event carries its message).
  Development builds and release candidates are not checked, and a probe that cannot reach the gateway does not block
  resolution. The `GatewayClient` and `IngestClient` APIs are unchanged.
