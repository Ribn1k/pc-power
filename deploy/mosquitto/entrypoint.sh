#!/bin/sh
# При первом запуске создаёт базу dynamic security с учёткой сервера
# PC Power ($MQTT_USER, роль admin), затем запускает Mosquitto как обычно.
set -e

DYNSEC=/mosquitto/data/dynamic-security.json

if [ ! -f "$DYNSEC" ]; then
    if [ -z "$MQTT_USER" ] || [ -z "$MQTT_PASS" ]; then
        echo "MQTT_USER и MQTT_PASS должны быть заданы в .env" >&2
        exit 1
    fi
    echo "Создаю $DYNSEC с администратором $MQTT_USER"
    mosquitto_ctrl dynsec init "$DYNSEC" "$MQTT_USER" "$MQTT_PASS"
fi

if [ ! -f /mosquitto/certs/fullchain.pem ]; then
    echo "Нет сертификата в deploy/certs/ — см. deploy/README.md, раздел «Сертификат»" >&2
    exit 1
fi

# стандартный entrypoint образа выставит владельца /mosquitto/data
exec /docker-entrypoint.sh mosquitto -c /mosquitto/config/mosquitto.conf
