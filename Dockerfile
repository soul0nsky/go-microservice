# syntax=docker/dockerfile:1
# Go 1.26 image: go.mod requires go >= 1.26.0, older toolchains refuse to build.
FROM golang:1.26-alpine AS build
WORKDIR /src
# Dependencies first: editing code does not invalidate this cached layer.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/service .

# Pinned tag instead of latest, so the build is reproducible.
FROM alpine:3.22
# Run as an unprivileged user; busybox wget is also what the healthcheck uses.
RUN adduser -D -H -u 10001 app
COPY --from=build /out/service /usr/local/bin/service
USER 10001:10001
EXPOSE 8080
# depends_on: service_healthy in compose relies on this check.
HEALTHCHECK --interval=5s --timeout=2s --start-period=5s --retries=5 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
# Exec form, so the process is PID 1 and receives SIGTERM from docker stop.
ENTRYPOINT ["/usr/local/bin/service"]
