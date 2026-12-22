---
"@livepeer-frameworks/player-core": patch
"@livepeer-frameworks/player-react": patch
"@livepeer-frameworks/player-svelte": patch
"@livepeer-frameworks/player-wc": patch
---

Security: the player no longer loads `player.js` from an edge, so a media server cannot run script in the page that embeds the player. The `mist-legacy` player and the `mist/legacy` source type are removed. Only named fields are read from an edge's source list, source URLs must use `http(s)` or `ws(s)` and cannot point at the embedding page's own origin, and thumbnail URLs cannot add CSS to the page.
