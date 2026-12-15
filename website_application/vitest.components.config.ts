import { defineConfig } from "vitest/config";
import { svelte } from "@sveltejs/vite-plugin-svelte";
import { resolve } from "node:path";

export default defineConfig({
  plugins: [svelte()],
  resolve: {
    conditions: ["browser", "source"],
    alias: {
      $lib: resolve(import.meta.dirname, "src/lib"),
      // The injected copy under node_modules resolves to TypeScript sources by
      // the "source" condition, which Node does not strip there.
      "@livepeer-frameworks/player-core": resolve(
        import.meta.dirname,
        "../npm_player/packages/core/src/index.ts"
      ),
      $houdini: resolve(import.meta.dirname, "$houdini"),
      "$app/environment": resolve(import.meta.dirname, "test/components/environment.ts"),
      "$app/navigation": resolve(import.meta.dirname, "test/components/navigation.ts"),
      "$app/paths": resolve(import.meta.dirname, "test/components/paths.ts"),
      "$app/state": resolve(import.meta.dirname, "test/components/state.ts"),
      "$app/stores": resolve(import.meta.dirname, "test/components/stores.ts"),
    },
  },
  test: {
    include: ["test/components/**/*.test.ts"],
    environment: "jsdom",
    restoreMocks: true,
  },
});
