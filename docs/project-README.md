# PC Power — удалённое включение ПК через Telegram

Устройство на ESP32 «нажимает» кнопку питания ПК по команде из Telegram-бота.
Прошивка одна для всех устройств: при продаже ничего вшивать вручную не нужно,
каждое устройство при первой настройке само регистрируется на сервере, а потом
обновляется по воздуху.

```
pc_power/pc_power.ino    прошивка ESP32
server/bot.py            Telegram-бот + HTTPS-сервер (регистрация и раздача прошивок)
server/requirements.txt  зависимости Python
```

Сервер: **mosquito.ribnik.net**
- `8883` — MQTT по TLS для устройств
- `8443` — HTTPS: `/api/provision` (регистрация) и `/fw/` (обновления)

## Как это работает

### Регистрация

1. Покупатель пишет боту `/add`, бот выдаёт одноразовый код (6 цифр, 15 минут).
2. ESP32 при первом включении поднимает Wi-Fi `PCPower-XXXXXX`. Покупатель
   подключается к нему с телефона, выбирает домашнюю сеть и вводит код.
3. ESP32 отправляет код на `https://mosquito.ribnik.net:8443/api/provision`. Сервер:
   - проверяет код и узнаёт, чей это Telegram-аккаунт;
   - создаёт в Mosquitto отдельного пользователя `pc-xxxxxxxxxxxx` со случайным
     паролем и доступом **только к своим топикам**;
   - возвращает логин и пароль, ESP32 сохраняет их во флеш.
4. Бот пишет «Устройство подключено» и показывает кнопки управления.

### Обновление по воздуху

1. Вы собираете прошивку с новой `FW_VERSION` и отправляете `.bin` боту.
2. Бот находит в файле метку `PCPWR_FW=2.1.0;`, проверяет, что это образ ESP32
   и версия новее текущей, кладёт файл в `/var/lib/pcpower/fw/` и обновляет
   `manifest.json` (версия, ссылка, размер, MD5).
3. Устройства читают манифест через 2 минуты после включения и потом раз в сутки,
   либо сразу по команде из бота (`/ota`, `/ota_all`).
4. Если версия новее, устройство скачивает файл, сверяет MD5, записывает
   прошивку во второй раздел флеша и перезагружается.
5. Новая прошивка должна подключиться к серверу за **5 минут** и не больше чем
   за **3 перезагрузки**. Иначе устройство само откатывается на прежнюю версию,
   запоминает неудачную и больше не ставит её автоматически.

Пока прошивка скачивается, светодиод мигает очень часто. На ПК обновление не
влияет: кнопка питания в это время не нажимается.

### Топики

| Топик | Направление | Значения |
|---|---|---|
| `pcpower/<id>/cmd` | бот → ESP32 | `ON`, `OFF`, `FORCE_OFF`, `PING`, `OTA` |
| `pcpower/<id>/state` | ESP32 → бот, retained | `on`, `off` |
| `pcpower/<id>/online` | ESP32 → бот, retained, LWT | `1`, `0` |
| `pcpower/<id>/info` | ESP32 → бот, retained | `{"fw":"2.1.0","ip":"…","rssi":-60,"ota":"…"}` |

### Защита

- Каждое устройство видит только свои топики: даже если покупатель вытащит
  пароль из флеша, чужим ПК он управлять не сможет.
- У каждой платы есть секретный ключ, который генерируется при первом запуске и
  не стирается сбросом. Перепривязать устройство можно только с самой платы.
- Коды одноразовые, живут 15 минут, после 10 неудачных попыток с одного IP
  сервер отвечает отказом на 10 минут.
- Прошивка скачивается только с сервера, сертификат которого подписан вашим CA,
  и проверяется по MD5. Загружать прошивки в бот могут только `ADMIN_IDS`.

## 1. Домен

В DNS зоны `ribnik.net` нужна A-запись:

```
mosquito.ribnik.net.  A  91.204.74.53
```

Проверка с любого компьютера:

```bash
nslookup mosquito.ribnik.net
```

## 2. Сертификат сервера с именем домена

ESP32 проверяет, что сертификат сервера выписан **именно на mosquito.ribnik.net**.
Нужно перевыпустить серверный сертификат тем же CA (`ca.key` / `ca.crt`), добавив
домен. IP тоже оставляем, чтобы старая тестовая прошивка продолжала работать.

```bash
cd /etc/mosquitto/certs

openssl req -new -key server.key -out server.csr -subj "/CN=mosquito.ribnik.net"

cat > san.ext <<'EOF'
subjectAltName = DNS:mosquito.ribnik.net, IP:91.204.74.53
extendedKeyUsage = serverAuth
EOF

openssl x509 -req -in server.csr -CA ca.crt -CAkey ca.key -CAcreateserial \
  -out server.crt -days 825 -sha256 -extfile san.ext

# проверить: должны быть DNS:mosquito.ribnik.net и IP:91.204.74.53
openssl x509 -in server.crt -noout -subject -ext subjectAltName

sudo systemctl restart mosquitto pcpower
```

Корневой CA не меняется, поэтому прошивку под новый сертификат пересобирать
не нужно. Сохраните копию `ca.key` вне сервера: без него нельзя будет выпустить
новый сертификат, и все устройства перестанут подключаться.

## 3. Mosquitto: dynamic security

Учётки устройств создаются плагином dynamic security (Mosquitto 2.0+).

```bash
# путь к плагину (Debian/Ubuntu)
find / -name "mosquitto_dynamic_security.so" 2>/dev/null

# создать файл конфигурации и админа (спросит пароль)
sudo mosquitto_ctrl dynsec init /var/lib/mosquitto/dynamic-security.json admin
sudo chown mosquitto:mosquitto /var/lib/mosquitto/dynamic-security.json
```

`/etc/mosquitto/mosquitto.conf` (строки `password_file`, `acl_file`,
`allow_anonymous` убрать: пользователями теперь управляет плагин):

```conf
per_listener_settings false
plugin /usr/lib/x86_64-linux-gnu/mosquitto_dynamic_security.so
plugin_opt_config_file /var/lib/mosquitto/dynamic-security.json

# только для бота, снаружи недоступен
listener 1883 127.0.0.1

# для устройств
listener 8883
cafile   /etc/mosquitto/certs/ca.crt
certfile /etc/mosquitto/certs/server.crt
keyfile  /etc/mosquitto/certs/server.key
```

```bash
sudo systemctl restart mosquitto
```

Пользователь для бота (`-P` — пароль админа из `dynsec init`):

```bash
C="mosquitto_ctrl -h 127.0.0.1 -p 1883 -u admin -P ПАРОЛЬ_АДМИНА dynsec"
$C createRole pcbot
$C addRoleACL pcbot publishClientSend 'pcpower/+/cmd'    allow
$C addRoleACL pcbot subscribePattern  'pcpower/+/state'  allow
$C addRoleACL pcbot subscribePattern  'pcpower/+/online' allow
$C addRoleACL pcbot subscribePattern  'pcpower/+/info'   allow
$C createClient pcbot            # спросит пароль для бота
$C addClientRole pcbot pcbot
$C addClientRole pcbot admin     # чтобы бот мог создавать учётки устройств
```

Если роль `pcbot` уже создана по прошлой инструкции, достаточно добавить одну строку:
`$C addRoleACL pcbot subscribePattern 'pcpower/+/info' allow`.

Если старые устройства на `esp32home` / `rrr` ещё работают, перенесите их:

```bash
$C createRole legacy
$C addRoleACL legacy publishClientSend 'rrr/#' allow
$C addRoleACL legacy subscribePattern  'rrr/#' allow
$C createClient esp32home
$C addClientRole esp32home legacy
```

## 4. Доступ бота к сертификату и порт

```bash
sudo groupadd -f pcpower
sudo chgrp pcpower /etc/mosquitto/certs/server.key
sudo chmod 640 /etc/mosquitto/certs/server.key
sudo ufw allow 8443/tcp
```

## 5. Бот

1. Создайте бота у [@BotFather](https://t.me/BotFather), получите токен.
2. Узнайте свой Telegram ID (например, у [@userinfobot](https://t.me/userinfobot)) —
   он нужен для `ADMIN_IDS`.
3. Установите:

```bash
sudo useradd -r -m -d /opt/pcpower -g pcpower pcpower
sudo -u pcpower python3 -m venv /opt/pcpower/venv
sudo cp server/bot.py server/requirements.txt /opt/pcpower/
sudo -u pcpower /opt/pcpower/venv/bin/pip install -r /opt/pcpower/requirements.txt
sudo mkdir -p /var/lib/pcpower/fw && sudo chown -R pcpower:pcpower /var/lib/pcpower
```

4. `/etc/pcpower.env` (права `600`, владелец `pcpower`):

```env
BOT_TOKEN=123456:ABC...
MQTT_USER=pcbot
MQTT_PASS=пароль_бота
SERVER_NAME=mosquito.ribnik.net
ADMIN_IDS=111111111
```

5. `/etc/systemd/system/pcpower.service`:

```ini
[Unit]
Description=PC Power bot
After=network-online.target mosquitto.service

[Service]
User=pcpower
Group=pcpower
EnvironmentFile=/etc/pcpower.env
WorkingDirectory=/opt/pcpower
ExecStart=/opt/pcpower/venv/bin/python bot.py
Restart=always
RestartSec=5

[Install]
WantedBy=multi-user.target
```

```bash
sudo systemctl daemon-reload
sudo systemctl enable --now pcpower
journalctl -u pcpower -f
```

Проверка, что HTTPS работает (до первой публикации прошивки будет 404):

```bash
curl --cacert /etc/mosquitto/certs/ca.crt https://mosquito.ribnik.net:8443/fw/manifest.json
```

## 6. Прошивка

Arduino IDE:
- плата **ESP32 Dev Module**;
- **Tools → Partition Scheme → Minimal SPIFFS (1.9MB APP with OTA/190KB SPIFFS)**;
- библиотеки: WiFiManager (tzapu) 2.0.17+, PubSubClient 2.8+, ArduinoJson 7.x.

В начале `pc_power.ino` поменяйте `BOT_NAME` на имя вашего бота.

> **Схему разделов можно поменять только прошивкой по проводу.** Все
> устройства, которые уходят покупателям, должны быть прошиты со схемой
> «Minimal SPIFFS». Со стандартной схемой на прошивку остаётся 1,2 МБ, и
> следующие версии могут перестать помещаться для обновления по воздуху.

Первая прошивка каждой платы — по USB. Тестовую плату на старой версии 2.0.0
тоже нужно один раз перепрошить по проводу: в 2.0.0 обновления по воздуху нет.

## 7. Выпуск обновления

1. В `pc_power.ino` увеличьте `FW_VERSION`, например `2.1.0` → `2.1.1`.
2. **Sketch → Export Compiled Binary.** В папке скетча появится
   `build/…/pc_power.ino.bin`. Нужен именно этот файл, а не `*.merged.bin`,
   `*.bootloader.bin` или `*.partitions.bin`.
3. Отправьте файл боту из аккаунта администратора. Бот ответит версией и MD5.
4. Обновите сначала своё тестовое устройство: `/ota XXXXXX`. Через пару минут
   в `/fw` должна появиться новая версия.
5. Если всё в порядке, нажмите «Разослать всем сейчас» или отправьте `/ota_all`.
   Можно ничего не делать: устройства обновятся сами в течение суток.

Команды администратора:

| Команда | Что делает |
|---|---|
| файл `.bin` | опубликовать прошивку |
| `/fw` | опубликованная версия, сколько устройств на какой версии, ошибки обновления |
| `/ota XXXXXX` | обновить одно устройство (последние символы ID) |
| `/ota_all` | разослать команду обновления всем устройствам в сети |

Если на каком-то устройстве обновление не удалось или откатилось, бот пришлёт
администратору сообщение.

### Светодиод

| Состояние | Что значит |
|---|---|
| Быстро мигает | Режим настройки, ждёт подключения к `PCPower-XXXXXX` |
| Очень часто мигает | Скачивается обновление |
| Медленно мигает | Нет связи с сервером, переподключается |
| Не горит, коротко вспыхивает | Всё работает, вспышка — пришла команда |

## Инструкция для покупателя

1. Подключите устройство к материнской плате и к питанию USB.
2. Напишите боту `@YourPcPowerBot` команду `/add`, запомните код.
3. Подключитесь телефоном к Wi-Fi `PCPower-XXXXXX`. Откроется страница настройки
   (если не открылась, зайдите на `192.168.4.1`).
4. Нажмите «Configure WiFi», выберите домашнюю сеть, введите пароль и код из бота.
5. Через несколько секунд бот напишет «Устройство подключено».

Команды бота: `/devices` — мои устройства, `/add` — добавить ещё одно,
`/rename XXXXXX Название` — переименовать.

**Сменили роутер или продаёте устройство:** удерживайте кнопку BOOT 5 секунд,
светодиод начнёт быстро мигать — повторите настройку с шага 2. Если удалить
устройство в боте, оно само вернётся в режим настройки.
