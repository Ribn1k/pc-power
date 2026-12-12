# Развёртывание PC Power на сервере

Всё работает в двух Docker-контейнерах:

```
                    ┌──────────────────────────── сервер ────────────────────────────┐
 браузер ── :443  ──┤                                                                │
 ESP32   ── :8443 ──┼─▶ nginx (на хосте, TLS) ──▶ 127.0.0.1:8090 ──▶ [server]       │
                    │                                                  │ MQTT :1883 │
 ESP32   ── :8883 ──┼──────────────── MQTT/TLS ─────────────────▶ [mosquitto] ◀──┘  │
                    │   certbot ── сертификат ──▶ nginx и deploy/certs/ (mosquitto)  │
                    └────────────────────────────────────────────────────────────────┘
```

| Что | Где | Зачем |
|---|---|---|
| `server` | контейнер из `../server`, том `server-data` | сайт, API, регистрация устройств, прошивки. База `pcpower.db` |
| `mosquitto` | `eclipse-mosquitto:2`, том `mosquitto-data` | брокер. `dynamic-security.json` — учётки всех устройств |
| nginx + certbot | на хосте | HTTPS для сайта на 443 и 8443 (адрес из прошивки) |

## Что нужно

- Сервер с Docker (Compose v2), nginx и certbot. Хватит 1 ядра и 1 ГБ памяти.
- A-запись домена → IP сервера. Прошивка обращается к серверу по имени
  (`SERVER_HOST` в `firmware/src/main.cpp`), сейчас это `mosquitto.ribnik.net`.
- Открытые порты: 80, 443, 8443, 8883. Проверьте и firewall в панели хостера.

## Установка

```bash
# 1. код
git clone <репозиторий> ~/pcpower
cd ~/pcpower/deploy

# 2. настройки
cp .env.example .env
sed -i "s/^MQTT_PASS=.*/MQTT_PASS=$(openssl rand -hex 24)/" .env
nano .env                         # DOMAIN, ADMIN_LOGINS

# 3. сертификат (порт 80 должен быть свободен или отдан nginx)
sudo certbot certonly --nginx -d ВАШ.ДОМЕН
sudo cp certbot-deploy-hook.sh /etc/letsencrypt/renewal-hooks/deploy/pcpower.sh
sudo sed -i "s|^DOMAIN=.*|DOMAIN=\"\${DOMAIN:-ВАШ.ДОМЕН}\"|; s|^PCPOWER_DIR=.*|PCPOWER_DIR=\"\${PCPOWER_DIR:-$HOME/pcpower}\"|" \
  /etc/letsencrypt/renewal-hooks/deploy/pcpower.sh
sudo /etc/letsencrypt/renewal-hooks/deploy/pcpower.sh   # первая копия в deploy/certs/

# 4. nginx
sudo cp nginx/pcpower.conf /etc/nginx/sites-available/pcpower
sudo sed -i 's/DOMAIN/ВАШ.ДОМЕН/g' /etc/nginx/sites-available/pcpower
sudo ln -s /etc/nginx/sites-available/pcpower /etc/nginx/sites-enabled/
sudo nginx -t && sudo systemctl reload nginx

# 5. запуск
docker compose up -d --build
docker compose ps                 # server должен стать (healthy)
curl https://ВАШ.ДОМЕН/health     # {"ok":true,"mqtt":true,...}
```

Откройте `https://ВАШ.ДОМЕН`, зарегистрируйтесь логином из `ADMIN_LOGINS` —
в меню появится «Администрирование».

При первом запуске Mosquitto сам создаёт `dynamic-security.json` с учёткой
сервера (`MQTT_USER`), а сервер выдаёт себе права на топики `pcpower/…`.
В логе один раз будет `disconnected: administrative action` — это Mosquitto
переподключает сервер с новыми правами, так и должно быть.

## Повседневное

| Задача | Команда (из `~/pcpower/deploy`) |
|---|---|
| Состояние | `docker compose ps` |
| Логи | `docker compose logs -f server` / `docker compose logs -f mosquitto` |
| Обновить после `git pull` | `docker compose up -d --build` |
| Перезапустить | `docker compose restart server` |
| Все сообщения устройств | `docker compose exec mosquitto mosquitto_sub -u "$(sed -n 's/^MQTT_USER=//p' .env)" -P "$(sed -n 's/^MQTT_PASS=//p' .env)" -t 'pcpower/#' -v` |
| Резервная копия | `./backup.sh` |
| Проверить продление сертификата | `sudo certbot renew --dry-run` |

## Резервные копии

`./backup.sh` складывает в `backups/pcpower-ДАТА.tar.gz`:

| Файл | Что это |
|---|---|
| `pcpower.db` | аккаунты, устройства, история, API-токены (копия на ходу через `VACUUM INTO`) |
| `dynamic-security.json` | **учётки всех устройств** — без него все будут перепривязывать платы |
| `fw/` | опубликованные прошивки |
| `env` | настройки и пароль MQTT |

Хранятся 14 последних. Раз в сутки по cron:

```
30 4 * * * cd /home/agent/pcpower/deploy && ./backup.sh >/dev/null
```

Копии на том же сервере не спасут, если он умрёт — забирайте их к себе:
`rsync -a vps-agent:pcpower/deploy/backups/ ~/pcpower-backups/`.

### Восстановление

```bash
docker compose up -d                       # создаст пустые тома
docker compose stop
tar -xzf pcpower-ДАТА.tar.gz -C /tmp/restore
docker compose cp /tmp/restore/pcpower.db server:/data/pcpower.db
docker compose cp /tmp/restore/fw server:/data/
docker compose cp /tmp/restore/dynamic-security.json mosquitto:/mosquitto/data/
docker compose start
```

## Переезд со старого сервера (bot.py)

Устройства хранят логин и пароль MQTT, выданные старым сервером. Чтобы они
подключились к новому без перепривязки:

1. На старом сервере взять `/var/lib/mosquitto/dynamic-security.json`.
2. Положить его в том `mosquitto-data` **до первого запуска** (см. «Восстановление»)
   и указать в `.env` учётку бота из старого `/etc/pcpower/pcpower.env`
   (`MQTT_USER`, `MQTT_PASS`) и `MQTT_ROLE` — роль этой учётки.
3. Перевести A-запись домена на новый сервер.

Платы подключатся сами. Но в базе сайта их ещё нет: владельцы в старой базе —
Telegram ID, а не аккаунты. Пока Telegram не добавлен в сайт, устройство
привязывается заново кодом из «Добавить» (учётка в брокере при этом пересоздаётся).

## Если что-то не так

| Симптом | Что проверить |
|---|---|
| `server` не `healthy` | `docker compose logs server`: нет связи с Mosquitto, неверный `MQTT_PASS` |
| mosquitto перезапускается | `docker compose logs mosquitto`: нет `deploy/certs/fullchain.pem`, ключ нечитаем (группа 1883, права 640) |
| Сайт 502 | контейнер `server` не запущен или `SITE_PORT` не совпадает с `upstream` в nginx |
| «bad origin» при отправке форм | в nginx должно быть `proxy_set_header Host $http_host;` |
| Плата «не в сети» | открыт ли 8883 у хостера, `docker compose logs mosquitto` |
| Плата не регистрируется | `curl https://ВАШ.ДОМЕН:8443/health`, открыт ли 8443 |
| Всех блокирует «слишком много попыток» | `TRUST_PROXY=1` и nginx передаёт `X-Real-IP` |
