FROM golang:1.23-bookworm AS builder
WORKDIR /src
COPY go.mod ./
COPY server ./server
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /donate-server ./server

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg curl ca-certificates espeak-ng && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY --from=builder /donate-server /app/donate-server
COPY sounds /app/sounds

ENV PORT=10000
EXPOSE 10000
CMD ["/app/donate-server", "-sounds-dir", "/app/sounds"]
