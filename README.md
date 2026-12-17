# Фейк-донаты поверх игры (Mac сервер + Windows `.exe`)

## Что внутри
- `server/main.go` — сервер на Mac: веб-форма отправки донатов, превью оверлея, генерация русской озвучки (`say -v Milena`) и склейка со звуком уведомления (`ffmpeg`).
- `client-win/main.go` — лёгкий Windows-клиент (`DonateOverlay.exe`, ~3 МБ): прозрачное click-through окно поверх игры (работает в режиме **«Окно без рамок»**), не перехватывает клики, само переподключается и проигрывает звук + озвучку.

## Как собрать
```bash
./build.sh
```
Или сразу зашить внутрь `.exe` адрес твоего туннеля / GitHub Gist:
```bash
SERVER_URL="https://твой-адрес.trycloudflare.com" ./build.sh
# или с маяком на GitHub Gist:
GIST_ID="твой_gist_id" ./build.sh
```
Готовый файл `dist/DonateOverlay.exe` сразу можно кидать другу.

## Как запустить на Mac и связать с другом
1. Запусти сервер:
   ```bash
   ./start.sh
   ```
2. В другом окне терминала открой туннель наружу (Cloudflare Tunnel):
   ```bash
   brew install cloudflared
   cloudflared tunnel --url http://localhost:3000
   ```
3. Полученную ссылку `https://....trycloudflare.com` кидай друзьям — по ней открывается форма отправки доната.
4. Другу:
   - Если `GIST_ID` или `SERVER_URL` уже вшит в `.exe` — просто запускает `DonateOverlay.exe`.
   - Если нужно поменять адрес вручную без пересборки — рядом с `DonateOverlay.exe` создаётся файл `server.txt`, куда вставляется ссылка `https://....trycloudflare.com` (или запуск `DonateOverlay.exe -server https://...`).
   - В настройках игры у друга должен быть режим **«Окно без рамок» (Borderless Windowed)**, а в Discord — стрим **«Весь экран»**.
