---
"@livepeer-frameworks/api": minor
---

`MediaViewerProtocol` names every playback format an edge serves: `LLHLS`, `MSS`, `FMP4`, `THREEGP`, `MP3`, `FLAC`, `WAV`, `OGG`, `JPG`, `MJPG`, `JSON` and `SRT_SUBTITLE` are new; `HLS_CMAF` and `SMOOTHSTREAMING` keep working. `SRT` is the `srt://` pull and `SRT_SUBTITLE` the SubRip file. `MEWS_WEBM` is deprecated: no edge serves WebM over WebSocket, so the gateway refuses it. `ViewerEndpoint.formats` describes each output of an endpoint: its `outputs` key, `protocol` value, format id, URL, media type, transport and kind.
