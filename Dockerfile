# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS builder

ARG VERSION=""
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN if [ -n "$VERSION" ]; then LDFLAGS="-s -w -X main.version=${VERSION}"; else LDFLAGS="-s -w"; fi \
    && CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath -ldflags="$LDFLAGS" -o /out/finrelay .

FROM alpine:3.21

RUN apk add --no-cache ca-certificates \
    && addgroup -S -g 10001 finrelay \
    && adduser -S -D -H -u 10001 -G finrelay finrelay \
    && mkdir -p /data \
    && chown -R finrelay:finrelay /data

COPY --from=builder /out/finrelay /usr/local/bin/finrelay

ENV FINRELAY_DELIVERY_PORT=7000 \
    FINRELAY_ADMIN_PORT=7001 \
    FINRELAY_DATA_DIR=/data \
    FINRELAY_LOG_LEVEL=info

VOLUME ["/data"]
EXPOSE 7000 7001

USER finrelay

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- "http://127.0.0.1:${FINRELAY_DELIVERY_PORT:-7000}/health" > /dev/null || exit 1

ENTRYPOINT ["/usr/local/bin/finrelay"]
