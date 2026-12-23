# FrameWorks Marketing Website

React Router/Vite marketing site for FrameWorks product pages, pricing, contact forms, and docs/app entry points.

## Development

Use the root pnpm workspace:

```bash
pnpm install
cp website_marketing/env.example website_marketing/.env
pnpm --dir website_marketing dev
```

The standalone dev server runs on `http://localhost:9004` by default. In the local compose stack, the marketing container listens on `http://localhost:18031` and the nginx route is `http://localhost:18090/marketing`.

## Configuration

A built site holds no addresses. When its container starts, `scripts/render-public-runtime-config.mjs foredeck build/client` reads the cluster's from the environment (`GATEWAY_PUBLIC_URL`, `WEBAPP_PUBLIC_URL`, `MARKETING_PUBLIC_URL`, `DOCS_PUBLIC_URL`, `FORMS_PUBLIC_URL`, `FROM_EMAIL`, `ABUSE_EMAIL`, optional `TURNSTILE_FORMS_SITE_KEY`, and the basemap keys), writes `runtime-config.js` for the browser and fills the placeholders the pages were prerendered with. A missing value stops the container.

Read every address through `src/config.js` and only append to it. An address taken apart and put back together during prerendering no longer matches the placeholder and fails hydration on the cluster.

The dev server reads these from `env.example` instead:

- `VITE_CONTACT_API_URL` points contact and newsletter forms at Steward (`api_forms`).
- `VITE_TURNSTILE_FORMS_SITE_KEY` enables Cloudflare Turnstile for public forms.
- `VITE_APP_URL` points calls to action at the web application.
- `VITE_ABUSE_EMAIL` is the address published for abuse and copyright notices on `/abuse`, the AUP and `/.well-known/security.txt`.

## Build

```bash
pnpm --dir website_marketing build
```

The production build prerenders public routes into `build/client` so crawlers and AI search bots receive real HTML instead of a client-side shell.
Render the runtime configuration into `build/client`, then serve it as static files without single-page fallback mode. The route-specific `*/index.html` files are the crawler contract; rewriting deep routes to the root document breaks metadata and raw HTML for `/pricing`, `/about`, `/contact`, and the legal/status pages.
