#!/usr/bin/env node
// Writes src/core/playbackFormats.generated.ts from the Go format registry's
// export, pkg/mist/formats.json. test/playback-formats.test.ts fails when the
// two differ.
import { readFileSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const source = resolve(here, "../../../../pkg/mist/formats.json");
const target = resolve(here, "../src/core/playbackFormats.generated.ts");

const formats = JSON.parse(readFileSync(source, "utf8"));

const header = `// Generated from pkg/mist/formats.json by scripts/generate-playback-formats.mjs.
// Do not edit; run \`pnpm --filter @livepeer-frameworks/player-core generate:formats\`.

export interface PlaybackFormatSpec {
  readonly id: string;
  readonly aliases?: readonly string[];
  readonly connector: string;
  readonly handler: string;
  readonly path: string;
  readonly path_aliases?: readonly string[];
  readonly path_prefix?: string;
  readonly transport: "http" | "ws" | "webrtc" | "direct";
  readonly kind: "media" | "subtitle" | "metadata" | "image" | "page";
  readonly mime?: string;
  readonly mist_type?: string;
  readonly output_key: string;
  readonly graphql_values: readonly string[];
}

`;

writeFileSync(
  target,
  `${header}export const PLAYBACK_FORMATS = ${JSON.stringify(formats, null, 2)} as const satisfies readonly PlaybackFormatSpec[];\n`
);
