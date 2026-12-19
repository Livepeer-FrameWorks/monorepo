---
"@livepeer-frameworks/api": patch
---

`CreateMediaDownload` returns a `MediaDownload` for a saved recording chapter, a clip or a processed VOD: a signed attachment `url` valid for 15 minutes, `expiresAt`, `sizeBytes` and a readable `filename` (title, recorded span in UTC, stored extension; `.mkv` for chapters). Pass the artifact hash, the catalog ID or a chapter's playback ID. It needs `streams:read`, ignores playback access rules, is not metered as viewing and shares the original-download limit. Media still being saved to storage, expired or deleted returns a `ValidationError` that says which. Needs a FrameWorks release that serves `createMediaDownload`.
