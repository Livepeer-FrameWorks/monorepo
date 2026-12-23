# syntax=docker/dockerfile:1

ARG BUILD_ENV=production

FROM node:24-alpine AS builder

ARG BUILD_ENV
# Only its path is used: Astro compiles the base path into page and asset
# addresses. The public addresses come from the container environment at start.
ARG VITE_DOCS_SITE_URL
ENV VITE_DOCS_SITE_URL=${VITE_DOCS_SITE_URL}

WORKDIR /app

RUN apk add --no-cache git ca-certificates tzdata \
  && corepack enable

# copy workspace manifests first for better layer caching
COPY package.json pnpm-lock.yaml pnpm-workspace.yaml .npmrc ./
COPY patches/ patches/
COPY packages/site-config/ packages/site-config/
COPY website_docs/package.json website_docs/
COPY npm_api/package.json npm_api/

# install dependencies for the docs workspace (dev deps required for build)
# --ignore-scripts: skip postinstall hooks like lefthook which require git
RUN if [ "$BUILD_ENV" = "development" ]; then \
      pnpm install --filter website_docs... --ignore-scripts; \
    else \
      pnpm install --filter website_docs... --frozen-lockfile --ignore-scripts; \
    fi

# copy the remaining sources now that deps are cached
COPY website_docs/ website_docs/
COPY docs/skills/ docs/skills/
COPY npm_api/ npm_api/
COPY sdk_go/examples/ sdk_go/examples/
COPY sdk_python/examples/ sdk_python/examples/
COPY pkg/graphql/public/catalog.json pkg/graphql/public/catalog.json

# build the docs site
COPY scripts/copy-agent-files.sh scripts/check-deployment-hosts.mjs scripts/render-public-runtime-config.mjs scripts/
RUN cd website_docs && ../scripts/copy-agent-files.sh public
RUN pnpm --filter website_docs... run build

FROM node:24-alpine AS runner

ARG APP_PORT=18033
ENV PORT=${APP_PORT}
ENV HOST=0.0.0.0

RUN apk add --no-cache ca-certificates tzdata \
  && npm install -g serve@14.2.6 \
  && addgroup -g 1001 -S appuser \
  && adduser -u 1001 -S appuser -G appuser

WORKDIR /app

COPY --from=builder /app/website_docs/dist ./dist
COPY scripts/render-public-runtime-config.mjs ./scripts/render-public-runtime-config.mjs
COPY packages/site-config/ ./packages/site-config/

RUN chown -R appuser:appuser /app
USER appuser

EXPOSE ${APP_PORT}

HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
  CMD wget --no-verbose --tries=1 --spider http://localhost:${PORT:-18033}/ || exit 1

CMD ["sh", "-c", "node scripts/render-public-runtime-config.mjs logbook dist && serve dist -l ${PORT:-18033}"]
