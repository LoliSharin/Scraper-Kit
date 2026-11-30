FROM golang:1.24-alpine AS builder

WORKDIR /src

# Allow Go toolchain auto-download if go.mod specifies a newer minor version.
ENV GOTOOLCHAIN=auto
ENV CGO_ENABLED=0

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/scraper ./cmd/scraper

FROM alpine:3.21

RUN apk add --no-cache ca-certificates tzdata

WORKDIR /app
COPY --from=builder /out/scraper /app/scraper
COPY configs /app/configs

VOLUME ["/app/data"]

ENTRYPOINT ["/app/scraper"]
CMD ["-config", "/app/config.yaml"]
