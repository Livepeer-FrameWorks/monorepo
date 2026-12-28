import { mkdtempSync, realpathSync, rmSync, utimesSync, writeFileSync } from "node:fs";
import { createRequire } from "node:module";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";
import { pathToFileURL } from "node:url";
import { afterEach, describe, expect, it, vi } from "vitest";

import { buildTypescript } from "../../../../scripts/rollup-one-shot-typescript.mjs";

const repo = resolve(import.meta.dirname, "../../../..");

// Every package whose build is a one-shot `rollup -c` with @rollup/plugin-typescript.
const packages = ["npm_player", "npm_studio"].flatMap((group) =>
  ["core", "react", "wc"].map((name) => `${group}/packages/${name}`)
);

type Watcher = { close(): void };
type Typescript = { sys: Record<string, unknown> };
type BuildPlugin = {
  name: string;
  buildStart: (this: unknown, options: object) => void;
  buildEnd: (this: unknown) => void;
};

/** The active handles of file and directory watchers, on Linux and macOS. */
const watcherHandles = () =>
  process.getActiveResourcesInfo().filter((name) => /^(FSEventWrap|StatWatcher)$/.test(name))
    .length;

/** TypeScript with its open watchers and the program updates it schedules counted. */
function observed(typescript: Typescript) {
  const open = new Set<Watcher>();
  const seen = { updatesScheduled: 0 };
  const track =
    (watch: (...args: unknown[]) => Watcher) =>
    (...args: unknown[]) => {
      const watcher = watch(...args);
      open.add(watcher);
      return {
        close() {
          open.delete(watcher);
          watcher.close();
        },
      };
    };
  const sys = {
    ...typescript.sys,
    watchFile: track(typescript.sys.watchFile as never),
    watchDirectory: track(typescript.sys.watchDirectory as never),
    setTimeout(callback: (...args: unknown[]) => void, ms: number, ...args: unknown[]) {
      if (args[0] === "timerToUpdateProgram") seen.updatesScheduled++;
      return setTimeout(callback, ms, ...args);
    },
  };
  return { typescript: { ...typescript, sys }, open, seen };
}

describe("one-shot rollup build with @rollup/plugin-typescript", () => {
  const cwd = process.cwd();
  let dir = "";
  let open = new Set<Watcher>();

  afterEach(() => {
    process.chdir(cwd);
    vi.unstubAllEnvs();
    for (const watcher of open) watcher.close();
    if (dir) rmSync(dir, { recursive: true, force: true });
  });

  it.each(packages)(
    "%s compiles without watching a file",
    async (pkg) => {
      process.chdir(join(repo, pkg));
      const { default: configs } = await import(
        /* @vite-ignore */ pathToFileURL(join(repo, pkg, "rollup.config.js")).href
      );
      const plugins = configs.map((config: { plugins: BuildPlugin[] }) =>
        config.plugins.find((plugin) => plugin && plugin.name === "typescript")
      );
      expect(plugins).not.toContain(undefined);

      const before = watcherHandles();
      for (const plugin of plugins as BuildPlugin[]) {
        const context = {
          meta: { watchMode: false },
          warn() {},
          error(problem: unknown) {
            throw problem;
          },
        };
        plugin.buildStart.call(context, {});
        const opened = watcherHandles() - before;
        plugin.buildEnd.call(context);
        expect(opened).toBe(0);
      }
    },
    60_000
  );

  /** Builds a one-file fixture, touching its source once the TypeScript program exists. */
  async function buildWhileTouchingTheSource() {
    const require = createRequire(join(repo, packages[0], "package.json"));
    const watched = observed(require("typescript"));
    open = watched.open;
    dir = realpathSync(mkdtempSync(join(tmpdir(), "rollup-typescript-")));
    const entry = join(dir, "index.ts");
    writeFileSync(entry, "export const answer: number = 42;\n");
    writeFileSync(
      join(dir, "tsconfig.json"),
      JSON.stringify({
        compilerOptions: {
          target: "ES2020",
          module: "ESNext",
          moduleResolution: "bundler",
          rootDir: ".",
          types: [],
        },
        include: ["index.ts"],
      })
    );
    const during = { open: 0 };
    const bundle = await require("rollup").rollup({
      input: entry,
      plugins: [
        require("@rollup/plugin-typescript")({
          tsconfig: join(dir, "tsconfig.json"),
          typescript: buildTypescript(watched.typescript),
        }),
        {
          name: "touch-the-source",
          async transform() {
            during.open = open.size;
            for (let i = 1; i <= 10; i++) {
              const mtime = Date.now() / 1000 + i;
              utimesSync(entry, mtime, mtime);
              await sleep(20);
            }
            return null;
          },
        },
      ],
    });
    const { output } = await bundle.generate({ format: "esm" });
    await bundle.close();
    expect(output[0].code).toContain("const answer = 42");
    await sleep(600);
    return { during: during.open, updates: watched.seen.updatesScheduled };
  }

  it("leaves no watcher or program update behind when a source changes before it ends", async () => {
    const { during, updates } = await buildWhileTouchingTheSource();
    expect({ during, updates, after: open.size }).toEqual({ during: 0, updates: 0, after: 0 });
  }, 60_000);

  it("keeps watching under rollup --watch", async () => {
    vi.stubEnv("ROLLUP_WATCH", "true");
    const { during } = await buildWhileTouchingTheSource();
    expect(during).toBeGreaterThan(0);
  }, 60_000);
});
