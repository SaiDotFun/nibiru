# Nibiru BFT e2e node image: cometbft/e2e-node:local-version.
#
# Build from the repo root, since bft/ belongs to the root Go module:
#
#   just bft e2e-image
#   docker build -f bft/test/e2e/docker/Dockerfile \
#     -t cometbft/e2e-node:local-version .
#
# Dockerfile.dockerignore next to this file replaces the root .dockerignore
# for this build and sends only go.mod, go.sum, bft/, and lib/third_party/.
#
# The image holds two binaries:
#   /usr/bin/app         bft/test/e2e/node, Nibiru BFT and the e2e key/value
#                        app in one process (abci_protocol = "builtin")
#   /usr/bin/nibiru-bft  bft/cmd/nibiru-bft, used by the entrypoint when the
#                        app runs as a separate process (tcp, unix, grpc)
#
# The runtime stage drops the Go toolchain and module cache (about 2 GB).

# Keep in sync with the go directive in the root go.mod.
ARG GO_VERSION=1.27

# ----- Stage "build" ----------
FROM golang:${GO_VERSION}-bookworm AS build

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

WORKDIR /src/nibiru

# Fetch dependencies separately (for layer caching).
COPY go.mod go.sum ./
# go.mod replaces some modules with these local copies.
COPY lib/third_party ./lib/third_party
RUN go mod download

COPY bft ./bft

# Passed by `just bft e2e-image`. The build context has no .git directory.
ARG GIT_COMMIT=""
RUN ldflags="-X github.com/NibiruChain/nibiru/v2/bft/version.TMGitCommitHash=${GIT_COMMIT}" \
  && go build -mod=readonly -trimpath \
    -ldflags "${ldflags}" -o /usr/bin/nibiru-bft ./bft/cmd/nibiru-bft \
  && go build -mod=readonly -trimpath \
    -ldflags "${ldflags}" -o /usr/bin/app ./bft/test/e2e/node

# ----- Stage "runtime" ----------
FROM debian:bookworm-slim

SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update -qq \
  && apt-get install -y -qq --no-install-recommends \
    ca-certificates \
  && rm -rf /var/lib/apt/lists/*

COPY --from=build /usr/bin/nibiru-bft /usr/bin/app /usr/bin/
COPY bft/test/e2e/docker/entrypoint* /usr/bin/

# Set up runtime directory.
WORKDIR /cometbft
VOLUME /cometbft
ENV CMTHOME=/cometbft

EXPOSE 26656 26657 26660 6060
ENTRYPOINT ["/usr/bin/entrypoint"]
CMD ["node"]
STOPSIGNAL SIGTERM
