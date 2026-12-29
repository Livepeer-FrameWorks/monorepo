---
"@livepeer-frameworks/player-core": patch
---

The session report of `telemetry.session` sends stall and seek times as whole milliseconds. Before, a report with a stall could be refused by the gateway, so its rebuffering was missing from the viewer statistics.
