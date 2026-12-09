#!/usr/bin/env bash
# Frontend and shared packages send GraphQL only through code `make graphql-all` generates from
# pkg/graphql/operations: Houdini stores in the webapp, the generated documents and operations of
# @livepeer-frameworks/api elsewhere. A document written inline, or an operation file imported as raw
# text, is not checked against the schema or the operation files and drifts from both unnoticed, since
# Bridge's anonymous allowlist accepts any selection of a public field. This fails on either.
set -euo pipefail

cd "$(git rev-parse --show-toplevel)"

# The GraphQL explorer introspects the schema it explores; introspection is not an operation file. The
# feature registry's examples and the marketing site's code previews are text shown to readers, never sent.
allowed='^(website_application/src/lib/graphql/services/explorer\.ts|website_application/src/lib/features/registry\.json|website_marketing/src/components/pages/SdkCodePreview\.jsx|website_marketing/src/components/marketing/skipper/SkipperConversationPreview\.jsx):'

sources=(
  ':(glob)packages/**/*.ts' ':(glob)packages/**/*.tsx' ':(glob)packages/**/*.js' ':(glob)packages/**/*.svelte'
  ':(glob)website_application/src/**' ':(glob)website_marketing/src/**' ':(glob)website_docs/src/**'
  ':(glob)npm_player/packages/*/src/**' ':(glob)npm_studio/packages/*/src/**'
  ':(exclude,glob)**/generated/**' ':(exclude,glob)**/$houdini/**' ':(exclude,glob)**/*.test.*'
  ':(exclude,glob)**/test/**' ':(exclude,glob)**/tests/**' ':(exclude,glob)**/*.md' ':(exclude,glob)**/*.mdx'
)

failed=0
inline=$(git grep -nE '(^|[`"'"'"'[:space:]])(query|mutation|subscription)[[:space:]]+[A-Z][A-Za-z0-9_]*[[:space:]]*[({]' -- "${sources[@]}" |
  grep -vE "$allowed" || true)
if [[ -n $inline ]]; then
  echo "GraphQL documents written inline; use the generated document or store of the operation in pkg/graphql/operations:" >&2
  echo "$inline" >&2
  failed=1
fi
raw=$(git grep -nE '\.(gql|graphql)\?raw' -- "${sources[@]}" || true)
if [[ -n $raw ]]; then
  echo "GraphQL operation files imported as raw text; use the generated document or store instead:" >&2
  echo "$raw" >&2
  failed=1
fi
exit "$failed"
