# syntax=docker/dockerfile:1

ARG NPM_REGISTRY=https://registry.npmjs.org
ARG GOPROXY=https://proxy.golang.org,direct

FROM node:22-alpine AS web
ARG NPM_REGISTRY
ENV COREPACK_ENABLE_DOWNLOAD_PROMPT=0 \
    COREPACK_NPM_REGISTRY=${NPM_REGISTRY} \
    npm_config_registry=${NPM_REGISTRY}
RUN corepack enable pnpm
WORKDIR /app
COPY package.json pnpm-lock.yaml ./
RUN --mount=type=cache,target=/root/.local/share/pnpm/store \
    pnpm install --frozen-lockfile --ignore-scripts
COPY . .
RUN pnpm build

FROM golang:1.26-alpine3.23 AS build
ARG GOPROXY
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
# .dockerignore drops the local build/ so only this stage's output is embedded.
COPY --from=web /app/build/app ./build/app
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/huggingfox ./cmd/huggingfox

# hf-mount mounts a Space's models and datasets into its container; pinned by release and checksum.
FROM alpine:3.23 AS hf-mount
ARG TARGETARCH
ARG HF_MOUNT_VERSION=v0.13.1
ARG HF_MOUNT_SHA256_AMD64=5ca8a41698eb9d08d7165f881f57e53f1d7dcdbacd346f1549affedd73b59397
ARG HF_MOUNT_SHA256_ARM64=cb9ada4b4df0388645d1edcc146deecbfbe8aba8ca009db6ee72cc3f7ef811ef
RUN set -eu; \
    case "${TARGETARCH:-amd64}" in \
      amd64) arch=x86_64 sum="$HF_MOUNT_SHA256_AMD64" ;; \
      arm64) arch=aarch64 sum="$HF_MOUNT_SHA256_ARM64" ;; \
      *) echo "hf-mount has no build for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    wget -qO /hf-mount-fuse "https://github.com/huggingface/hf-mount/releases/download/${HF_MOUNT_VERSION}/hf-mount-fuse-${arch}-linux"; \
    echo "$sum  /hf-mount-fuse" | sha256sum -c -; \
    chmod 0755 /hf-mount-fuse

FROM alpine:3.23
RUN apk add --no-cache ca-certificates
COPY --from=build /out/huggingfox /usr/local/bin/huggingfox
# Copied into Space containers (glibc images), never run here.
COPY --from=hf-mount /hf-mount-fuse /usr/local/bin/hf-mount-fuse
EXPOSE 8080 2222 7860
ENTRYPOINT ["/usr/local/bin/huggingfox"]
CMD ["--data=/data"]
