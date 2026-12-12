#!/bin/sh
# Резервная копия PC Power: база сайта + учётки устройств в Mosquitto.
#   ./backup.sh                 → backups/pcpower-ГГГГ-ММ-ДД_ЧЧММ.tar.gz
# По cron раз в сутки (crontab -e):
#   30 4 * * * cd /home/agent/pcpower/deploy && ./backup.sh >/dev/null
# Хранит 14 последних копий. Забирайте их и к себе: копия на том же сервере
# не спасёт, если сервер умрёт.
set -eu
cd "$(dirname "$0")"

STAMP=$(date +%Y-%m-%d_%H%M)
mkdir -p backups
TMP=$(mktemp -d backups/.tmp.XXXXXX)
trap 'rm -rf "$TMP"' EXIT

# 1. База сайта: согласованная копия на ходу (pcpower backup → VACUUM INTO)
docker compose exec -T server /pcpower backup /data/backup.db
docker compose cp server:/data/backup.db "$TMP/pcpower.db"

# 2. Прошивки
docker compose cp server:/data/fw "$TMP/fw" 2>/dev/null || mkdir -p "$TMP/fw"

# 3. Учётки устройств. Без этого файла все покупатели будут перепривязывать устройства!
docker compose cp mosquitto:/mosquitto/data/dynamic-security.json "$TMP/dynamic-security.json"

# 4. Настройки (без сертификатов — certbot выпустит новые)
cp .env "$TMP/env"

tar -czf "backups/pcpower-$STAMP.tar.gz" -C "$TMP" .
chmod 600 "backups/pcpower-$STAMP.tar.gz"
ls -1t backups/pcpower-*.tar.gz | tail -n +15 | xargs -r rm --
echo "backups/pcpower-$STAMP.tar.gz"
