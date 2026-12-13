# The compose environments' internal CA issuer (main.go). Build context: the repository root.
FROM golang:1.27.0-alpine AS build
WORKDIR /src/scripts/internalpki
COPY pkg/go.mod pkg/go.sum /src/pkg/
COPY scripts/internalpki/go.mod scripts/internalpki/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY pkg/ /src/pkg/
COPY scripts/internalpki/main.go ./
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -buildvcs=false -o /internalpki .

FROM alpine:3.19
COPY --from=build /internalpki /usr/local/bin/internalpki
ENTRYPOINT ["/usr/local/bin/internalpki"]
