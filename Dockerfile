# syntax=docker/dockerfile:1
#
# Multi-stage build for scientific-consensus-web.
#
# Stage 1 builds the scientific-consensus CLI with go install from one pinned
# upstream printing-press-library commit. It used to be a PRE-BUILT
# linux/amd64 binary (bin/scientific-consensus-pp-cli-linux) made by
# vendor-cli.sh, and nothing in the image said which upstream source it came
# from. The commit is now stamped on the image as org.pubvera.cli.commit.
#
# PP_LIBRARY_COMMIT is declared before the first FROM so it is global. An ARG
# declared after a FROM exists only in that stage; each stage that needs the
# value re-declares it with a bare ARG and inherits this default. Declaring
# the default inside the builder stage only left the label empty on
# pubvera-recallis (measured 2026-09-24), and CI now fails on that.
#
# Stage 2 builds the web server for linux/amd64 from all root *.go files
# (main.go, providers.go, mcp.go and the rest).
ARG PP_LIBRARY_COMMIT=ef6726233ef7a699a957c9a1a0047bda9cb4ba5b

# ---- Stage 1: build the CLI from upstream source -----------------------------
FROM golang:1.27.5-alpine AS cli-builder
ARG PP_LIBRARY_COMMIT
RUN CGO_ENABLED=0 go install -trimpath \
    github.com/mvanhorn/printing-press-library/library/other/scientific-consensus/cmd/scientific-consensus-pp-cli@${PP_LIBRARY_COMMIT}

# ---- Stage 2: build the web server ------------------------------------------
# The web module is no longer stdlib-only: the /mcp endpoint (mcp.go) uses the
# MCP go-sdk, so go.mod and go.sum are copied and the modules downloaded first,
# in their own layer, like pubvera-retractis. A change to the Go sources alone
# then reuses that layer.
FROM golang:1.27.5-alpine AS web-builder
WORKDIR /build
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
# The CalVer version from the release workflow; "dev" for any other build.
# -X names the variable main.appVersion: for package main the linker uses
# "main", not the module path pubvera-corpova.
ARG APP_VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.appVersion=${APP_VERSION}" -o /out/server .

# ---- Stage 3: minimal runtime ------------------------------------------------
# Pinned to the 3.24 branch instead of latest, like Recallis, Retractis,
# Grantvera, Bibliovera and Trialvera. The running image reported 3.24.2 in
# /etc/alpine-release before this change, so the pin keeps the same base
# and only stops a silent jump to the next Alpine release.
FROM alpine:3.24 AS runtime
# The stage has a name because CI rebuilds it on every run (no-cache-filters:
# runtime in .github/workflows/deploy.yml). A cached apk layer keeps the package
# versions of the build that wrote the cache: on 2026-12-22 it still held
# busybox 1.37.0-r32 while the fixes were in 1.37.0-r33 to r35.
# ca-certificates: the CLI makes HTTPS calls to PubMed/OpenAlex/Crossref and,
# when a BYOK key is supplied, to the LLM providers.
# zlib is upgraded by name for CVE-2026-4738 (1.3.2-r1 -> 1.4-r0, measured in
# the live container); a bare apk upgrade would pull in every package.
# libcrypto3 and libssl3 are upgraded by name for the OpenSSL CVEs fixed in
# 3.5.9-r1 (grype reported 3.5.9-r0); a bare apk upgrade is still avoided.
# busybox, busybox-binsh and ssl_client are upgraded by name for busybox
# CVE-2026-140044 (fixed in 1.37.0-r32, measured with grype 0.122.1 on
# 2026-12-02 for pubvera-bibliovera); a bare apk upgrade is still avoided.
RUN apk add --no-cache ca-certificates && apk upgrade --no-cache zlib libcrypto3 libssl3 busybox busybox-binsh ssl_client && adduser -D -u 10001 app
WORKDIR /app
COPY --from=web-builder /out/server ./server
COPY --from=cli-builder /go/bin/scientific-consensus-pp-cli ./bin/scientific-consensus-pp-cli
COPY index.html ./index.html
RUN chmod +x ./bin/scientific-consensus-pp-cli

# The upstream commit the CLI was built from, readable with docker inspect.
ARG PP_LIBRARY_COMMIT
LABEL org.pubvera.cli.commit=${PP_LIBRARY_COMMIT}

# The CalVer version the server reports on /version.
ARG APP_VERSION=dev
LABEL org.opencontainers.image.version=${APP_VERSION}

ENV CLI_BIN=/app/bin/scientific-consensus-pp-cli
# The server binds $ADDR if set, else 0.0.0.0:$PORT, else 127.0.0.1:8090.
# On the Hetzner box (pubvera-01) docker-compose.yml sets PORT=8090 and
# publishes it only on the host's 127.0.0.1:8090, behind Caddy, which
# terminates HTTPS. The comment here used to say Render sets $PORT; that was
# true before the move to Hetzner and is not now.
EXPOSE 8090
USER app
CMD ["./server"]