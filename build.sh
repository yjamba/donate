#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

mkdir -p dist

# Опционально можно передать адрес или ID GitHub Gist:
# SERVER_URL="https://my-tunnel.trycloudflare.com" GIST_ID="abc123" ./build.sh
SERVER_URL="${SERVER_URL:-http://localhost:3000}"
GIST_ID="${GIST_ID:-}"

echo "🔨 Собираем сервер для Mac (dist/donate-server)..."
go build -o dist/donate-server ./server

echo "🪟 Собираем Windows оверлей (dist/DonateOverlay.exe)..."
GOOS=windows GOARCH=amd64 go build \
  -ldflags="-H=windowsgui -s -w -X main.DefaultServerURL=${SERVER_URL} -X main.GistID=${GIST_ID}" \
  -o dist/DonateOverlay.exe ./client-win

ls -lh dist/
echo "✅ Готово! Файлы лежат в $(pwd)/dist/"
