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

# Versioning ARGs
ARG GIT_VERSION
ARG GIT_COMMIT
ARG BUILD_DATE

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
    CGO_ENABLED=1 go build -o metis \
    -ldflags="-X 'k8s.io/component-base/version.gitVersion=${GIT_VERSION}' \
              -X 'k8s.io/component-base/version.gitCommit=${GIT_COMMIT}' \
              -X 'k8s.io/component-base/version.buildDate=${BUILD_DATE}'" \
    ./cmd

# CAUTION: The Metis binary leverages CGO and links against the host's C library.
# To prevent runtime panics on baseline GKE fleet nodes, this image must remain
# compatible with the active GLIBC floor constraint defined in the Makefile.
#
# Always verify any base image upgrades by running `make test-glibc-floor`.
#
# See metis/Makefile for the full historical context and version baseline.
FROM gke.gcr.io/gke-distroless/libc:gke_distroless_20261201.00_p0@sha256:90406447314e466d5a87cd93ffe3230e12ea454b6d2d05220a088caf89f69ffb
WORKDIR /
COPY --from=builder /app/metis /bin/metis
ENTRYPOINT ["/bin/metis"]

