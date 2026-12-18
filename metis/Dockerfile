FROM --platform=${BUILDPLATFORM} golang:1.27.4 AS builder

# Install cross-compilers for amd64 and arm64
RUN apt-get update && apt-get install -y \
    gcc-aarch64-linux-gnu \
    gcc-x86-64-linux-gnu \
    && rm -rf /var/lib/apt/lists/*

# golang envs
ARG TARGETARCH
ARG GOOS=linux
ENV GOARCH=${TARGETARCH}
ENV GOOS=${GOOS}

WORKDIR /app

# Copy the go source
COPY . .

# Set the correct C compiler based on the target architecture and build
RUN if [ "${TARGETARCH}" = "amd64" ]; then \
        export CC=x86_64-linux-gnu-gcc; \
    elif [ "${TARGETARCH}" = "arm64" ]; then \
        export CC=aarch64-linux-gnu-gcc; \
    else \
        echo "Unsupported architecture: ${TARGETARCH}"; exit 1; \
    fi && \
    CGO_ENABLED=1 go build -o metis ./cmd

# CAUTION: The Metis binary leverages CGO and links against the host's C library.
# To prevent runtime panics on baseline GKE fleet nodes, this image must remain
# compatible with the active GLIBC floor constraint defined in the Makefile.
#
# Always verify any base image upgrades by running `make test-glibc-floor`.
#
# See metis/Makefile for the full historical context and version baseline.
FROM gcr.io/distroless/base-nossl-debian13:latest@sha256:aab9cf53da97798026be648b5437aedac7ea65ef03cdc43b2a5f362e07f4f603
WORKDIR /
COPY --from=builder /app/metis /bin/metis
ENTRYPOINT ["/bin/metis"]

