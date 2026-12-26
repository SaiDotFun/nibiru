# Nibiru/Dockerfile
# 
# ## Build Targets
# 
# Example: docker build --target release .  
# 
# - build-base    : Build nibiru (and its nibid symlink) from source using Go
#
# The stages that build or fetch the binary name it /root/nibid, the name
# release archives use. The runtime images install it as /usr/local/bin/nibiru
# with a nibid symlink beside it.
# - build-external: Pull precompiled binary from dist/. Used by release workflow
#   (release.yml) with build-args: src=external to create official binaries for
#   different hardware (dist/arm64, dist/amd64).
# - build-source  : Unified binary source (selects base or external)
# - chaosnet      : Chaosnet development/test IMAGE.
# - release       : Minimal production runtime IMAGE.

ARG src=base

# ----- Stage "build-base" ----------
FROM rust:1.95.0-alpine@sha256:606fd313a0f49743ee2a7bd49a0914bab7deedb12791f3a846a34a4711db7ed2 AS rust
# Empty by default, so the build compiles the WasmVM library. CI can replace this
# stage with a folder that holds a finished one: --build-context wasmvm-library=DIR
FROM scratch AS wasmvm-library
FROM golang:1.27-alpine AS build-base

ARG TARGETARCH
ENV CARGO_HOME=/usr/local/cargo RUSTUP_HOME=/usr/local/rustup
ENV PATH="/usr/local/cargo/bin:$PATH"
COPY --from=rust /usr/local/cargo /usr/local/cargo
COPY --from=rust /usr/local/rustup /usr/local/rustup

RUN apk add --no-cache bash build-base git jq linux-headers perl \
    clang-dev clang-static llvm-dev llvm-static \
    && ln -s /usr/lib/llvm*/bin/llvm-config /usr/local/bin/llvm-config

WORKDIR /nibiru

COPY ["go.mod", "go.sum", "./"]
COPY ["lib/third_party", "./lib/third_party"]
RUN go mod download

COPY . .
# The build script checks the inputs and the checksum of what this copies.
COPY --from=wasmvm-library / /nibiru/temp/

RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg \
    --mount=type=cache,id=wasmvm-registry,sharing=locked,target=/usr/local/cargo/registry \
    --mount=type=cache,id=nibid-wasmvm-${TARGETARCH},sharing=locked,target=/nibiru/lib/wasmvm/libwasmvm/target \
    NIBIRU_WASMVM_NATIVE=true NIBID_STATIC_PIE=true \
    bash contrib/scripts/build-nibiru.sh --run --just-build && cp build/nibid /root/

# ----- Stage "build-external" 
# Binary Copy (External Build)
FROM busybox AS build-external

WORKDIR /root
COPY ./dist/ /root/

ARG TARGETARCH
RUN if [ "${TARGETARCH}" = "arm64" ]; then \
      cp arm64/nibid /root/nibid; \
    else \
      cp amd64/nibid /root/nibid; \
    fi

# ----- Stage "build-source"
FROM build-${src} AS build-source

# ----- Stage "chaosnet": Creates IMAGE
FROM alpine:latest AS chaosnet

WORKDIR /root

RUN apk --no-cache add \
  ca-certificates \
  build-base \
  bash \
  curl \
  jq

COPY --from=build-source /root/nibid /usr/local/bin/nibiru
RUN ln -s nibiru /usr/local/bin/nibid
COPY ./contrib/scripts/chaosnet.sh ./

ARG MNEMONIC
ARG CHAIN_ID
ARG RPC_PORT
ARG GRPC_PORT
ARG LCD_PORT

RUN chmod +x ./chaosnet.sh && \
    MNEMONIC=${MNEMONIC} \
    CHAIN_ID=${CHAIN_ID} \
    RPC_PORT=${RPC_PORT} \
    GRPC_PORT=${GRPC_PORT} \
    LCD_PORT=${LCD_PORT} \
    ./chaosnet.sh

ENTRYPOINT ["nibiru"]
CMD ["start"]

# ----- Stage "release": Creates IMAGE
FROM alpine:latest AS release

WORKDIR /root
RUN apk --no-cache add ca-certificates
COPY --from=build-source /root/nibid /usr/local/bin/nibiru
RUN ln -s nibiru /usr/local/bin/nibid

ENTRYPOINT ["nibiru"]
CMD ["start"]
