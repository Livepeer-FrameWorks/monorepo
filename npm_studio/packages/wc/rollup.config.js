import { readFileSync } from "fs";
import resolve from "@rollup/plugin-node-resolve";
import commonjs from "@rollup/plugin-commonjs";
import typescript from "@rollup/plugin-typescript";
import ts from "typescript";
import terser from "@rollup/plugin-terser";
import copy from "rollup-plugin-copy";
import { buildTypescript } from "../../../scripts/rollup-one-shot-typescript.mjs";

const isDevelopment = process.env.NODE_ENV === "development";

// Auto-externalize all dependencies and peerDependencies from package.json.
// Library ESM builds must never resolve deps to filesystem paths.
const pkg = JSON.parse(readFileSync("./package.json", "utf-8"));
const allDeps = [
  ...Object.keys(pkg.dependencies || {}),
  ...Object.keys(pkg.peerDependencies || {}),
];
const depsPattern = new RegExp(
  `^(${allDeps.map((d) => d.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")).join("|")})($|/)`
);
const external = (id) => depsPattern.test(id);

const commonPlugins = [
  commonjs({
    preferBuiltins: false,
    include: /node_modules/,
    requireReturnsDefault: "auto",
    defaultIsModuleExports: "auto",
  }),
  resolve(),
];

export default [
  // ESM (unbundled for tree-shaking)
  {
    input: {
      index: "src/index.ts",
      define: "src/define.ts",
    },
    external,
    output: {
      dir: "dist/esm",
      format: "esm",
      sourcemap: !isDevelopment,
      preserveModules: true,
      preserveModulesRoot: "src",
    },
    plugins: [
      ...commonPlugins,
      typescript({
        typescript: buildTypescript(ts),
        tsconfig: "./tsconfig.json",
        declaration: false,
        declarationDir: undefined,
        outDir: "dist/esm",
      }),
    ],
  },
  // IIFE (fully bundled for CDN <script> tag)
  {
    input: "src/iife-entry.ts",
    output: {
      file: "dist/fw-streamcrafter.iife.js",
      format: "iife",
      name: "FwStreamCrafter",
      sourcemap: false,
      inlineDynamicImports: true,
    },
    plugins: [
      commonjs({
        preferBuiltins: false,
        include: /node_modules/,
        requireReturnsDefault: "auto",
        defaultIsModuleExports: "auto",
      }),
      resolve({ browser: true }),
      typescript({
        typescript: buildTypescript(ts),
        tsconfig: "./tsconfig.json",
        declaration: false,
        declarationDir: undefined,
        outDir: "dist",
      }),
      !isDevelopment && terser(),
      copy({
        targets: [
          {
            src: "../core/dist/workers/compositor.worker.js",
            dest: "dist/workers",
          },
          {
            src: "../core/dist/workers/encoder.worker.js",
            dest: "dist/workers",
          },
          {
            src: "../core/dist/workers/rtcTransform.worker.js",
            dest: "dist/workers",
          },
        ],
        hook: "writeBundle",
      }),
    ],
  },
];
