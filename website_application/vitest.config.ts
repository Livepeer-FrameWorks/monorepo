import { defineConfig } from "vitest/config";
import { resolve } from "path";

export default defineConfig({
  test: {
    include: ["src/**/*.test.{ts,js}", "test/**/*.test.{ts,js}"],
    exclude: ["**/*.svelte", "test/components/**"],
    environment: "node",
    globals: true,
    restoreMocks: true,
    reporters: ["default", "junit"],
    outputFile: {
      junit: "./test-results/junit.xml",
    },
    alias: {
      $lib: resolve(__dirname, "./src/lib"),
      "$app/environment": resolve(__dirname, "./test/components/environment.ts"),
      // Workspace packages resolve to their sources so the tests run without
      // building them first. The injected copy under node_modules would resolve
      // to TypeScript sources by the "source" condition, which Node does not
      // strip there, so the alias points at the workspace source directly.
      "@livepeer-frameworks/player-core": resolve(
        __dirname,
        "../npm_player/packages/core/src/index.ts"
      ),
    },
    coverage: {
      provider: "v8",
      reporter: ["text", "lcov"],
      reportsDirectory: "./coverage",
      exclude: [
        "**/dist/**",
        "**/*.d.ts",
        "**/$houdini/**",
        "**/src/lib/graphql/generated/**",
        "**/.svelte-kit/**",
        "**/*.svelte",
      ],
    },
  },
});
