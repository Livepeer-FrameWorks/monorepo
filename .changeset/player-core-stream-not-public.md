---
"@livepeer-frameworks/player-core": patch
---

The player shows "This stream isn't public yet" when the gateway refuses playback with `STREAM_NOT_PUBLIC` (reason `tenant_unverified`): the stream belongs to an account that is not verified yet, so only its owner can preview it. The player does not retry the refusal.
