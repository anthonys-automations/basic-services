# syntax=docker/dockerfile:1.29

# The pinned Go toolchain: a static binary carries its standard library, so Go
# releases are what a rebuild picks up. Renovate moves the tag and digest
# together; it must stay the first FROM: the release workflow records it as the
# base image. Debian rather than Alpine so the verify stage can run -race.
FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS build
ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local \
    GOFLAGS=-mod=readonly
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download && go mod verify
COPY . .
RUN go build -trimpath -ldflags='-s -w' -o /out/local-storage-reconciler .

# Runs on every build and architecture, so no release can publish a binary
# whose tests fail on this exact toolchain. The race detector cannot start
# under qemu-user arm64 emulation (47-bit address space; TSan needs 48), which
# the out-of-band scripts/build-arm64.sh may use; the probe runs no tests, so
# the fallback still runs every test, only without -race. Native CI runners
# always take the -race branch.
FROM build AS verify
RUN go vet ./... \
    && if CGO_ENABLED=1 go test -race -run '^$' ./... >/dev/null 2>&1; then \
        CGO_ENABLED=1 go test -race ./...; \
    else \
        echo 'race detector unavailable on this host; testing without -race' >&2 && go test ./...; \
    fi

# No shell, package manager, CA bundle or writable path: the job talks only to
# the API server, trusting the projected service account CA.
FROM scratch
# Copied from verify, not build, so the published image depends on the tests.
COPY --from=verify --chmod=0555 /out/local-storage-reconciler /local-storage-reconciler
USER 65534:65534
ENTRYPOINT ["/local-storage-reconciler"]
LABEL org.opencontainers.image.description="One-shot reconciler that replaces local-path claims of a StatefulSet whose node was lost"

ARG GIT_COMMIT=unknown
ENV GIT_COMMIT=${GIT_COMMIT}
