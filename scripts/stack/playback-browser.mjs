import assert from "node:assert/strict";
import { X509Certificate, createHash } from "node:crypto";
import { createRequire } from "node:module";
import { readFile } from "node:fs/promises";
import { createPlaybackBrowserPage } from "./playback-browser-context.mjs";

const [base, playbackId] = process.argv.slice(2);
assert(base && playbackId, "usage: playback-browser.mjs <Foghorn origin> <playback id>");
// Both come from this directory's workspace package (scripts/stack/package.json),
// whose catalog versions are the marketing fixtures' Playwright and the player
// core's hls.js.
const require = createRequire(new URL("./package.json", import.meta.url));
const { chromium } = require("playwright");
const hlsPath = require.resolve("hls.js");
const args = ["--autoplay-policy=no-user-gesture-required"];
// Chromium keeps its own trust store. On the compose stack the edges' HTTPS
// chains to the stack CA (NODE_EXTRA_CA_CERTS), which it is told to accept by
// its public key; a deployed target's edges carry publicly trusted certificates.
if (process.env.NODE_EXTRA_CA_CERTS) {
  const ca = new X509Certificate(await readFile(process.env.NODE_EXTRA_CA_CERTS));
  const spki = ca.publicKey.export({ type: "spki", format: "der" });
  args.push(
    `--ignore-certificate-errors-spki-list=${createHash("sha256").update(spki).digest("base64")}`
  );
}
const browser = await chromium.launch({ headless: true, args });
try {
  const { context, page, origin } = await createPlaybackBrowserPage(browser);
  await page.addScriptTag({ content: await readFile(hlsPath, "utf8") });
  await page.evaluate(
    (url) => {
      const video = document.querySelector("video");
      const player = new window.Hls({ maxBufferLength: 6 });
      window.playbackFixture = { player, errors: [], frames: 0 };
      player.on(window.Hls.Events.ERROR, (_event, data) => {
        if (data.fatal) window.playbackFixture.errors.push(data.details);
      });
      const frame = (_now, metadata) => {
        window.playbackFixture.frames = metadata.presentedFrames;
        video.requestVideoFrameCallback(frame);
      };
      video.requestVideoFrameCallback(frame);
      player.attachMedia(video);
      player.loadSource(url);
      player.on(window.Hls.Events.MANIFEST_PARSED, () => video.play());
    },
    `${base}/play/${encodeURIComponent(playbackId)}/hls/index.m3u8`
  );
  await page.waitForFunction(
    () => window.playbackFixture.frames >= 2 || window.playbackFixture.errors.length > 0,
    undefined,
    { timeout: 35_000 }
  );
  const result = await page.evaluate(() => ({
    frames: window.playbackFixture.frames,
    errors: window.playbackFixture.errors,
    currentTime: document.querySelector("video").currentTime,
  }));
  assert.deepEqual(result.errors, [], "external HLS browser reported a fatal network/media error");
  assert(
    result.frames >= 2 && result.currentTime > 0,
    "external browser did not decode live frames"
  );
  console.log(JSON.stringify({ origin, base, ...result }));
  await page.evaluate(() => {
    window.playbackFixture.player.destroy();
    const video = document.querySelector("video");
    video.pause();
    video.removeAttribute("src");
    video.load();
  });
  await context.close();
} finally {
  await browser.close();
}
