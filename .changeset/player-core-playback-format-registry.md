---
"@livepeer-frameworks/player-core": minor
---

The player's viewer protocols and output-key source types come from the platform's playback format registry, exported as `PLAYBACK_FORMATS` with `parsePlaybackFormat` and `playbackFormatForOutputKey`. `viewerProtocol` accepts every format the gateway serves, including `LLHLS`, `MSS`, `FMP4`, `THREEGP`, `MP3`, `FLAC`, `WAV`, `OGG`, `JPG`, `MJPG`, `JSON` and `SRT_SUBTITLE`. An `MKV` pin now requires the gateway's Matroska output and no longer accepts WebM. The `SRT` output key is the `srt://` pull; SubRip subtitles are `SRT_SUBTITLE`. The `MEWS_WEBM` output, which no edge serves, is no longer offered to the WebSocket player.
