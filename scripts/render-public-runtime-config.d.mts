import type { PublicConfigApp } from "../packages/site-config/public-config";

type Environment = Record<string, string | undefined>;

export const CANONICAL_FILES: string[];
export function renderRuntimeConfig(app: PublicConfigApp, env?: Environment): string;
export function renderClientDir(
  app: PublicConfigApp,
  clientDir: string,
  env?: Environment
): Promise<void>;
