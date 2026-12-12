#!/bin/sh
# Копирует сертификат Let's Encrypt для Mosquitto и перезапускает его.
# certbot вызывает скрипт после каждого продления, если положить его в
# /etc/letsencrypt/renewal-hooks/deploy/ (см. deploy/README.md).
# nginx берёт сертификат из /etc/letsencrypt сам, ему копия не нужна.
#
# Запуск вручную (первый раз): sudo DOMAIN=... PCPOWER_DIR=... ./certbot-deploy-hook.sh
set -eu

DOMAIN="${DOMAIN:-mosquitto.ribnik.net}"
PCPOWER_DIR="${PCPOWER_DIR:-/home/agent/pcpower}"
SRC="/etc/letsencrypt/live/$DOMAIN"
DST="$PCPOWER_DIR/deploy/certs"

# certbot передаёт продлённые домены в $RENEWED_DOMAINS — чужие пропускаем
case " ${RENEWED_DOMAINS:-$DOMAIN} " in *" $DOMAIN "*) ;; *) exit 0 ;; esac

mkdir -p "$DST"
cp -L "$SRC/fullchain.pem" "$DST/fullchain.pem"
cp -L "$SRC/privkey.pem"   "$DST/privkey.pem"
# Mosquitto в контейнере работает от uid/gid 1883: ключ читает только он и root
chown root:1883 "$DST"/*.pem
chmod 644 "$DST/fullchain.pem"
chmod 640 "$DST/privkey.pem"

cd "$PCPOWER_DIR/deploy"
docker compose restart mosquitto >/dev/null 2>&1 || true
echo "Сертификат $DOMAIN скопирован в $DST"
