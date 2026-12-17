FROM golang:1.23-bookworm AS builder
WORKDIR /src
COPY go.mod ./
COPY server ./server
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o /donate-server ./server

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    ffmpeg curl ca-certificates && \
    rm -rf /var/lib/apt/lists/*

# Install Piper TTS (fast offline neural Russian voice)
RUN mkdir -p /opt/piper && \
    curl -fL "https://github.com/rhasspy/piper/releases/download/2023.11.14-2/piper_linux_x86_64.tar.gz" \
    | tar -xz -C /opt/piper --strip-components=1 && \
    curl -fL "https://huggingface.co/rhasspy/piper-voices/resolve/main/ru/ru_RU/irina/medium/ru_RU-irina-medium.onnx" \
    -o /opt/piper/ru_RU-irina-medium.onnx && \
    curl -fL "https://huggingface.co/rhasspy/piper-voices/resolve/main/ru/ru_RU/irina/medium/ru_RU-irina-medium.onnx.json" \
    -o /opt/piper/ru_RU-irina-medium.onnx.json

WORKDIR /app
COPY --from=builder /donate-server /app/donate-server
COPY sounds /app/sounds

ENV PORT=10000
ENV LD_LIBRARY_PATH=/opt/piper
EXPOSE 10000
CMD ["/app/donate-server", "-sounds-dir", "/app/sounds"]
