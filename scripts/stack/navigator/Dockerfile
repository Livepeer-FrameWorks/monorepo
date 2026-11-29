# The stack's Navigator double (main.go). Build context: the repository root.
FROM golang:1.27.0-alpine AS build
WORKDIR /src/scripts/stack/navigator
COPY pkg/go.mod pkg/go.sum /src/pkg/
COPY scripts/stack/navigator/go.mod scripts/stack/navigator/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY pkg/proto/ /src/pkg/proto/
COPY scripts/stack/navigator/main.go ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -buildvcs=false -o /navigator .

FROM alpine:3.19
COPY --from=build /navigator /usr/local/bin/stack-navigator
ENTRYPOINT ["/usr/local/bin/stack-navigator"]
