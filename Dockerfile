# syntax=docker/dockerfile:1
# Образ Go 1.26: go.mod требует go >= 1.26.0, более старый toolchain собирать откажется.
FROM golang:1.26-alpine AS build
WORKDIR /src
# Сначала зависимости, тогда правка кода не сбрасывает этот слой из кэша.
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/service .

# Конкретный тег вместо latest, чтобы сборка повторялась.
FROM alpine:3.22
# Процесс работает от непривилегированного пользователя.
# wget из busybox нужен для HEALTHCHECK ниже.
RUN adduser -D -H -u 10001 app
COPY --from=build /out/service /usr/local/bin/service
USER 10001:10001
EXPOSE 8080
# На этой проверке держится depends_on: service_healthy в compose.
HEALTHCHECK --interval=5s --timeout=2s --start-period=5s --retries=5 \
  CMD wget -qO- http://127.0.0.1:8080/healthz >/dev/null || exit 1
# Exec-форма: процесс получает PID 1 и сам принимает SIGTERM от docker stop.
ENTRYPOINT ["/usr/local/bin/service"]
