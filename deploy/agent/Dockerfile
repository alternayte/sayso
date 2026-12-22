# SAYSO_BINARY selects the source of the sayso binary: "build" compiles it from the
# source tree; "prebuilt" takes the release binary from <platform>/sayso in the context.
ARG SAYSO_BINARY=build
# The language servers of the code intelligence tools, pinned.
ARG GOPLS_VERSION=v0.23.0
ARG TS_LS_VERSION=6.1.0
ARG TYPESCRIPT_VERSION=5.9.3
ARG CSHARP_LS_VERSION=0.28.0
# The sayso-agent image: the worker with the process runner, and the agent runtime for Kubernetes
# Jobs. Debian slim with Node 22, git, ripgrep and mise, as a non-root user. mise has the current
# LTS versions of Go, Node and the .NET SDK preinstalled (§8.10).
FROM oven/bun:1.4.4 AS ui
WORKDIR /src/ui
COPY ui/package.json ui/bun.lock ./
RUN bun install --frozen-lockfile
COPY ui/ ./
RUN bunx vite build

FROM golang:1.26.11-bookworm AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY skills ./skills
COPY agent/prompts ./agent/prompts
COPY ui/embed.go ./ui/embed.go
COPY --from=ui /src/ui/dist ./ui/dist
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/sayso ./cmd/sayso

FROM scratch AS prebuilt
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/sayso /out/sayso

FROM ${SAYSO_BINARY} AS bin

FROM golang:1.26.11-bookworm AS gopls
ARG GOPLS_VERSION
RUN CGO_ENABLED=0 GOBIN=/out go install "golang.org/x/tools/gopls@${GOPLS_VERSION}"

FROM mcr.microsoft.com/dotnet/sdk:10.0.404 AS csharp-ls
ARG CSHARP_LS_VERSION
RUN dotnet tool install csharp-ls --version "${CSHARP_LS_VERSION}" --tool-path /out

# The TypeScript server uses this TypeScript, never the one of a repository.
FROM node:22.23.5-bookworm-slim AS ts-ls
ARG TS_LS_VERSION
ARG TYPESCRIPT_VERSION
WORKDIR /opt/sayso/lsp
RUN echo '{"private":true}' > package.json \
 && npm install --no-audit --no-fund --ignore-scripts --save-exact \
    "typescript-language-server@${TS_LS_VERSION}" "typescript@${TYPESCRIPT_VERSION}"

FROM node:22.23.5-bookworm-slim AS runtime
WORKDIR /opt/sayso/agent
COPY agent/package.json agent/package-lock.json ./
RUN npm ci --no-audit --no-fund --ignore-scripts
COPY agent/tsconfig.json agent/tsconfig.build.json ./
COPY agent/src ./src
RUN npx tsc -p tsconfig.build.json && npm prune --omit=dev --no-audit --no-fund
COPY agent/prompts ./prompts
WORKDIR /opt/sayso/extensions
COPY deploy/agent/extensions.lock ./extensions.lock
RUN specs="$(grep -v '^#' extensions.lock | xargs)"; \
    if [ -n "$specs" ]; then npm install --no-audit --no-fund --ignore-scripts $specs; fi

FROM node:22.23.5-bookworm-slim
ARG MISE_VERSION=v2026.11.7
ARG GO_VERSION=1.26.11
ARG NODE_LTS=24.22.3
ARG DOTNET_SDK=10.0.404
ARG SKAEL_VERSION=0.21.4
ARG SKAEL_SHA256_AMD64=2d1d7334a454422333c04942a5e63567698b213600a32341aa4d4b85eb1cc2eb
ARG SKAEL_SHA256_ARM64=9b36c27467675404dafb0bc04da682785cbcca6dcb1e2b1bc6800ccc5b72bf2b
ARG TARGETARCH
ENV MISE_DATA_DIR=/opt/mise \
    MISE_YES=1 \
    MISE_PARANOID=0 \
    GOTOOLCHAIN=local \
    DOTNET_CLI_TELEMETRY_OPTOUT=1 \
    DOTNET_NOLOGO=1 \
    SAYSO_LSP_DIR=/opt/sayso/lsp \
    SAYSO_LSP_DOTNET_ROOT=/opt/mise/dotnet-root
RUN apt-get update \
 && apt-get install -y --no-install-recommends ca-certificates curl git ripgrep libicu72 \
 && rm -rf /var/lib/apt/lists/* \
 && case "$TARGETARCH" in amd64) a=x64 ;; arm64) a=arm64 ;; *) echo "unsupported arch $TARGETARCH" >&2; exit 1 ;; esac \
 && curl -fsSL -o /usr/local/bin/mise "https://github.com/jdx/mise/releases/download/${MISE_VERSION}/mise-${MISE_VERSION}-linux-${a}" \
 && chmod 0755 /usr/local/bin/mise \
 && case "$TARGETARCH" in amd64) sum="$SKAEL_SHA256_AMD64" ;; arm64) sum="$SKAEL_SHA256_ARM64" ;; esac \
 && curl -fsSL -o /tmp/skael.tgz "https://github.com/skael-dev/skael/releases/download/v${SKAEL_VERSION}/skael_${SKAEL_VERSION}_linux_${TARGETARCH}.tar.gz" \
 && echo "${sum}  /tmp/skael.tgz" | sha256sum -c - \
 && tar -xzf /tmp/skael.tgz -C /usr/local/bin skael && chmod 0755 /usr/local/bin/skael && rm /tmp/skael.tgz \
 && useradd --uid 10001 --create-home --shell /usr/sbin/nologin sayso \
 && mkdir -p /opt/mise && chown 10001:10001 /opt/mise
USER 10001:10001
RUN mise install "go@${GO_VERSION}" "node@${NODE_LTS}" "dotnet@${DOTNET_SDK}" \
 && mise use --global "go@${GO_VERSION}" "node@${NODE_LTS}" "dotnet@${DOTNET_SDK}" \
 && mkdir -p /opt/mise/default-config && cp /home/sayso/.config/mise/config.toml /opt/mise/default-config/config.toml \
 && rm -rf /home/sayso/.config /home/sayso/.cache
COPY --from=runtime --chown=0:0 /opt/sayso/agent /opt/sayso/agent
COPY --from=runtime --chown=0:0 /opt/sayso/extensions /opt/sayso/extensions
COPY --from=ts-ls --chown=0:0 /opt/sayso/lsp /opt/sayso/lsp
COPY --from=gopls --chown=0:0 /out/gopls /opt/sayso/lsp/bin/gopls
COPY --from=csharp-ls --chown=0:0 /out /opt/sayso/lsp/bin
COPY --from=bin /out/sayso /usr/local/bin/sayso
# The global mise defaults of the image; a repository's version files change them per run.
ENV MISE_GLOBAL_CONFIG_FILE=/opt/mise/default-config/config.toml
# A warm gopls and go build cache of the standard library. The runtime copies
# it into HOME before gopls starts, so the Go server is ready sooner.
RUN mkdir -p /tmp/warm /tmp/warm-home && cd /tmp/warm \
 && printf 'module warm\n\ngo 1.26\n' > go.mod \
 && printf 'package warm\n\nimport (\n\t_ "context"\n\t_ "encoding/json"\n\t_ "errors"\n\t_ "fmt"\n\t_ "net/http"\n\t_ "os"\n\t_ "strings"\n\t_ "sync"\n\t_ "time"\n)\n' > warm.go \
 && HOME=/tmp/warm-home GOTOOLCHAIN=local GOPROXY=off CGO_ENABLED=0 GOFLAGS=-mod=mod mise exec -- /opt/sayso/lsp/bin/gopls check warm.go \
 && rm -rf /tmp/warm /tmp/warm-home/.cache/goimports
USER 0:0
RUN mv /tmp/warm-home/.cache /opt/sayso/lsp/cache && rm -rf /tmp/warm-home \
 && chown -R 0:0 /opt/sayso/lsp/cache && chmod -R a+rX,go-w /opt/sayso/lsp/cache
USER 10001:10001
WORKDIR /home/sayso
ENTRYPOINT ["/usr/local/bin/sayso"]
CMD ["serve", "--role", "worker"]
