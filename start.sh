#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")"

if [ ! -f dist/donate-server ]; then
  ./build.sh
fi

echo "🚀 Запускаем сервер донатов на http://localhost:3000 ..."
echo "   Форма отправки: http://localhost:3000"
echo "   Превью оверлея: http://localhost:3000/overlay"
echo ""
./dist/donate-server -sounds-dir ..
