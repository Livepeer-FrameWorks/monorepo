---
"@livepeer-frameworks/player-core": patch
---

The player now sends its playback token on its own Mist stream info requests (`json_<stream>.js` over HTTP and WebSocket, including the metadata track socket): as `fwjwt` (or `jwt` to a directly reached MistServer) with query transport, and as `Authorization: Bearer` on HTTP requests with header transport. FrameWorks edges answer a protected stream's stream info only to a request that passes its playback policy, so earlier player versions cannot read the stream info of a stream protected with query transport.
