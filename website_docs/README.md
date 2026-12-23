# FrameWorks Documentation Site

Built with [Astro Starlight](https://starlight.astro.build/).

## Development

This project is part of the FrameWorks pnpm workspace.

```bash
# From the root of the monorepo
pnpm install

# Run dev server
pnpm --dir website_docs dev
```

## Build

```bash
pnpm --dir website_docs build
```

## Validation

```bash
pnpm --dir website_docs check:links
pnpm --dir website_docs check:graphql
pnpm --dir website_docs check:sdk-imports
```

## Deployment

The build holds placeholders instead of public addresses. When the container starts,
`scripts/render-public-runtime-config.mjs logbook` writes its cluster's addresses over them and into
`runtime-config.js`, then `serve` publishes the directory. Page code reads them through
`src/lib/public-config.ts`.

Write addresses in the documentation as `%TOKEN%`s (`src/lib/tokens.ts`). The build fails when a page
names a host of the hosted platform.

The search index is built from pages rendered for `example.com`, because the container cannot change
it: an address in a search excerpt is an example.
