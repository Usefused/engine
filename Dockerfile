# syntax=docker/dockerfile:1

FROM node:24.22.3-alpine AS ui-builder

WORKDIR /app

RUN apk upgrade --no-cache
COPY ui/package.json ui/package-lock.json ./
RUN npm ci
COPY ui/ ./
RUN npm rebuild && NODE_OPTIONS="--max-old-space-size=1536" npm run build

# Compile reviewed Capability App source inside Engine. The compiler and its
# pinned dependencies stay in the image, never in a tenant app sandbox.
FROM node:24.22.3-alpine AS execution-compiler-builder

WORKDIR /app/runtime/execution
RUN apk upgrade --no-cache
COPY runtime/execution/package.json runtime/execution/package-lock.json ./
RUN npm ci
COPY runtime/execution/tsconfig.json ./
COPY runtime/execution/src ./src
RUN npm run build && npm prune --omit=dev

# Build with the patched standard library required by go.mod.
FROM golang:1.27.4-alpine AS engine-base

WORKDIR /app

RUN apk upgrade --no-cache && apk add --no-cache git openssh-client

COPY go.mod go.sum ./
# Fetch the pinned pure-Go Harnest module at ../Harnest (/Harnest) until tagged on a resolvable Go proxy path.
ARG HARNEST_REF=0dd4554a6dff42cd16e3413bb33e3a096fd5338e
RUN git init /Harnest && \
    git -C /Harnest remote add origin https://github.com/Usefused/harnest.git && \
    git -C /Harnest fetch --depth 1 origin "${HARNEST_REF}" && \
    git -C /Harnest checkout --detach FETCH_HEAD
# Pin GitHub's published host key instead of trusting a key fetched over the build network.
COPY .github/actions/setup-private-core/known_hosts /etc/ssh/ssh_known_hosts
# BuildKit mounts the deploy key only for this download; no credential enters an image layer.
RUN --mount=type=secret,id=fused_open_core_key,required=true \
    GOPRIVATE=github.com/Usefused/fused-open-core \
    GIT_SSH_COMMAND="ssh -i /run/secrets/fused_open_core_key -o BatchMode=yes -o IdentitiesOnly=yes -o StrictHostKeyChecking=yes" \
    GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0=url.ssh://git@github.com/Usefused/fused-open-core.insteadOf \
    GIT_CONFIG_VALUE_0=https://github.com/Usefused/fused-open-core \
    go mod download

COPY . ./
ARG VERSION=dev
ARG COMMIT=dev

FROM engine-base AS engine-headless-builder

RUN CGO_ENABLED=0 GOOS=linux go build -tags headless \
    -ldflags="-s -w -X github.com/Usefused/engine/cmd/engine/cmd.Version=${VERSION} -X github.com/Usefused/engine/cmd/engine/cmd.BuildHash=${COMMIT}" \
    -o /out/fused-engine ./cmd/engine

FROM engine-base AS engine-embedded-builder

COPY --from=ui-builder /app/build/client ./ui-build
RUN CGO_ENABLED=0 GOOS=linux go build \
    -ldflags="-s -w -X github.com/Usefused/engine/cmd/engine/cmd.Version=${VERSION} -X github.com/Usefused/engine/cmd/engine/cmd.BuildHash=${COMMIT}" \
    -o /out/fused-engine ./cmd/engine

# Debian slim hosts Node and the Capability App compiler alongside the statically linked Go Engine.
FROM node:24.22.3-bookworm-slim AS engine-runtime-base

WORKDIR /app

# Node remains part of the slim runtime for the Capability App TypeScript compiler.
RUN apt-get update && apt-get upgrade -y && apt-get install -y --no-install-recommends bash ca-certificates gosu tini && rm -rf /var/lib/apt/lists/*

# Ship the Compose example for standard RuntimeDefault container deployments.
COPY deploy/unified-app-workers/ /app/deploy/unified-app-workers/

RUN groupadd --system fused && useradd --system --create-home --gid fused fused && \
    mkdir -p /app/data/sandboxes && \
    chown -R fused:fused /app

# The unprivileged process needs a writable home and cache directory.
ENV HOME=/home/fused XDG_CACHE_HOME=/app/data/cache

EXPOSE 8081 50051

FROM engine-runtime-base AS engine-runtime

COPY --from=engine-headless-builder /out/fused-engine /app/fused-engine
COPY --from=execution-compiler-builder /app/runtime/execution /app/runtime/execution
COPY engine.yaml /app/engine.yaml
COPY entrypoint.sh /app/entrypoint.sh

FROM engine-runtime AS headless

ENTRYPOINT ["/usr/bin/tini", "--", "/app/entrypoint.sh"]
CMD ["/app/fused-engine", "start"]

FROM engine-runtime-base AS embedded

COPY --from=engine-embedded-builder /out/fused-engine /app/fused-engine
COPY --from=execution-compiler-builder /app/runtime/execution /app/runtime/execution
COPY engine.yaml /app/engine.yaml
COPY entrypoint.sh /app/entrypoint.sh

ENTRYPOINT ["/usr/bin/tini", "--", "/app/entrypoint.sh"]
CMD ["/app/fused-engine", "start"]

FROM headless AS slim

FROM embedded AS full
