# syntax=docker/dockerfile:1

FROM golang:1.24-alpine AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o /out/sov ./cmd/sov

FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 sov

COPY --from=build /out/sov /usr/local/bin/sov

USER sov
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/sov"]
CMD ["-config", "/etc/sov/config.yaml"]
