# ---- build stage ----
FROM golang:1.26.12-alpine AS build
WORKDIR /src

# Cache deps first.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Stamp build metadata into the binary for logs, /healthz and the /about screen.
# The release workflow passes the git tag; an image built by hand says "dev".
ARG VERSION=dev
ARG COMMIT=none
ARG DATE=unknown
# The mount keeps compiled packages between local builds, so a source change does
# not recompile the standard library and every dependency.
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w \
      -X searchy/internal/buildinfo.Version=${VERSION} \
      -X searchy/internal/buildinfo.Commit=${COMMIT} \
      -X searchy/internal/buildinfo.Date=${DATE}" \
    -o /out/searchy ./cmd/bot

# ---- runtime stage ----
# distroless/static ships CA certs (needed for HTTPS to api.telegram.org) and
# nothing else — tiny and no shell.
FROM gcr.io/distroless/static-debian12:nonroot
ARG VERSION=dev
ARG COMMIT=none
LABEL org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}" \
      org.opencontainers.image.source="https://github.com/asterfield-dev/searchy"
COPY --from=build /out/searchy /usr/local/bin/searchy

EXPOSE 8081
ENTRYPOINT ["/usr/local/bin/searchy"]
