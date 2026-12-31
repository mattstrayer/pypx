FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder
WORKDIR /app

# Copy goopy module first (local dependency).
COPY goopy/ ./goopy/

# Copy API module and download deps.
COPY api/go.mod api/go.sum ./api/
WORKDIR /app/api
RUN go mod download

# Copy API source and build.
COPY api/ ./
RUN CGO_ENABLED=0 go build -o /pypx-api ./cmd/server

FROM alpine:3.25@sha256:5cae533270ab7301a6d13ec3c452b0c9e5b5072dd042cd66a03b3d870b7ee0f1
# Alpine publishes busybox security fixes before the base image is rebuilt.
RUN apk upgrade --no-cache busybox
RUN apk add --no-cache ca-certificates
# A named volume mounted at /data copies this directory's owner when it is first
# created.
RUN addgroup -S -g 10001 app && adduser -S -D -H -u 10001 -G app app \
    && mkdir /data && chown 10001:10001 /data
COPY --from=builder /pypx-api /pypx-api
# deploy/release.sh reads this to know how to prepare the databases: 1 for one
# prepare-databases command, 2 for its cache and search phases.
LABEL io.pypx.prepare-databases="2"
USER 10001:10001
# SQLITE_PATH defaults to a relative path, which must resolve to a writable directory.
WORKDIR /data
EXPOSE 8080
CMD ["/pypx-api"]
