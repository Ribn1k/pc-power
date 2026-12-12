# PC Power — старый сервер (Telegram-бот на Python)

> **Устарел.** Его заменил сервер на Go в [`../../server`](../../server/README.md),
> развёртывание — [`../../deploy`](../../deploy/README.md). Здесь лежит снимок
> для справки: в нём старый домен `mosquito.ribnik.net` (сейчас `mosquitto.ribnik.net`) и нет скриптов `deploy/`,
> на которые ссылается текст ниже.

Всё, что работает на сервере `mosquito.ribnik.net`, и установка одной командой.

```
server/
├── bot.py                       Telegram-бот + HTTPS: регистрация, прошивки, /health
├── requirements.txt
└── deploy/
    ├── install.sh               установка и повторная настройка
    ├── update.sh                обновить бота после правок bot.py
    ├── mosquitto.conf           → /etc/mosquitto/conf.d/pcpower.conf
    ├── pcpower.service          → служба бота
    ├── pcpower.env.example      описание всех настроек
    ├── certbot-deploy-hook.sh   раздаёт сертификат после продления
    ├── backup.sh                резервная копия
    └── pcpower-backup.{service,timer}   запуск копии каждую ночь
```

## Как всё устроено

```
                         ┌──────────────────────── сервер ─────────────────────────┐
 ESP32 ── MQTT/TLS :8883 ──▶ Mosquitto ◀── MQTT :1883 (127.0.0.1) ── бот (bot.py) ◀──▶ Telegram
 ESP32 ── HTTPS    :8443 ───────────────────────────────────────────▶ бот
                         │      ▲                                     │
                         │      └ учётки устройств (dynamic security) ┘
                         │  certbot ── сертификат Let's Encrypt ──▶ Mosquitto и бот
                         └─────────────────────────────────────────────────────────┘
```

| Часть | Что делает | Где данные |
|---|---|---|
| Mosquitto | принимает устройства, у каждого своя учётка и доступ только к своим топикам | `/var/lib/mosquitto/dynamic-security.json` |
| Бот | Telegram, регистрация устройств (`/api/provision`), раздача прошивок (`/fw/`), `/health` | `/var/lib/pcpower/` |
| certbot | получает и продлевает сертификат Let's Encrypt | `/etc/letsencrypt/` → копия в `/etc/pcpower/tls/` |
| Резервные копии | каждую ночь архив всех данных | `/var/backups/pcpower/` |

Протокол между устройством и сервером — в `API.md`.

## Установка

Нужно:
- сервер с Ubuntu 22.04+ или Debian 12+ и доступом по SSH (хватит 1 ядра и 1 ГБ памяти);
- A-запись `mosquito.ribnik.net` → IP сервера;
- токен бота от [@BotFather](https://t.me/BotFather);
- ваш Telegram ID (узнать у [@userinfobot](https://t.me/userinfobot));
- свободный порт 80 (по нему Let's Encrypt проверяет домен).

Скопируйте папку `server` на сервер и запустите установщик:

```bash
scp -r server root@mosquito.ribnik.net:/root/pcpower-server
ssh root@mosquito.ribnik.net
cd /root/pcpower-server
sudo ./deploy/install.sh
```

Скрипт спросит домен, e-mail, токен бота и ваш Telegram ID, а затем сам:
1. проверит, что домен указывает на этот сервер;
2. поставит Mosquitto, certbot и Python;
3. получит сертификат и настроит его автопродление;
4. настроит Mosquitto: локальный порт 1883 для бота, TLS-порт 8883 для устройств;
5. создаст администратора брокера и учётку бота со случайными паролями;
6. поставит бота как службу и включит ночные резервные копии;
7. откроет порты в ufw (если он включён) и проверит, что всё отвечает.

В конце будет «Готово» и список проверок. Напишите боту `/start`: вам как
администратору будут видны команды для прошивок.

Запускать скрипт повторно безопасно: учётки устройств, пароли и база
сохраняются. Так же меняются настройки — например, новый токен бота.

## Повседневная работа

| Задача | Команда |
|---|---|
| Логи бота | `journalctl -u pcpower -f` |
| Логи брокера | `journalctl -u mosquitto -f` |
| Перезапустить бота | `systemctl restart pcpower` |
| Состояние служб | `systemctl status pcpower mosquitto` |
| Изменить настройки | `nano /etc/pcpower/pcpower.env`, затем `systemctl restart pcpower` |
| Обновить бота | скопировать новый `bot.py` в папку и `sudo ./deploy/update.sh` |
| Все сообщения устройств | `mosquitto_sub -h 127.0.0.1 -u pcbot -P "$(sed -n 's/^MQTT_PASS=//p' /etc/pcpower/pcpower.env)" -t 'pcpower/#' -v` |
| Проверить продление сертификата | `certbot renew --dry-run` |
| Сделать копию сейчас | `systemctl start pcpower-backup` |

`update.sh` проверяет синтаксис `bot.py` до установки, а если бот после
обновления не запустился, возвращает прежнюю версию.

## Мониторинг

`https://mosquito.ribnik.net:8443/health` отвечает:
- `200 {"ok": true, "mqtt": true, "devices_online": 12}` — всё работает;
- `503` — бот работает, но потерял связь с Mosquitto;
- нет ответа — бот или сервер лежит.

Добавьте этот адрес в бесплатный UptimeRobot (тип «HTTP(s)», проверка раз в
5 минут) и порт `8883` (тип «Port»). Он напишет на почту или в Telegram, если
сервер упадёт или истечёт сертификат.

## Резервные копии

Каждую ночь `backup.sh` складывает в `/var/backups/pcpower/pcpower-ДАТА.tar.gz`:

| Что | Зачем |
|---|---|
| `dynamic-security.json` | логины и пароли всех устройств — **без него все покупатели будут перепривязывать устройства** |
| `pcpower.db` | кто владелец какого устройства, названия |
| `fw/` | опубликованные прошивки и манифест |
| `/etc/pcpower`, `/etc/mosquitto`, `/etc/letsencrypt` | настройки, токен бота, сертификат |

Хранятся 14 дней. **Копии на том же сервере не спасут, если он умрёт**, поэтому
забирайте их к себе. Например, с домашнего компьютера (Linux/macOS, или WSL на
Windows) раз в день по расписанию:

```bash
rsync -a root@mosquito.ribnik.net:/var/backups/pcpower/ ~/pcpower-backups/
```

В архиве токен бота и пароли — храните его так же бережно, как пароли.

## Восстановление на новом сервере

1. Создайте сервер, переведите A-запись домена на его IP.
2. Скопируйте туда папку `server` и последний архив.
3. Распакуйте и разложите данные **до** установки:

```bash
tar -xzf pcpower-ДАТА.tar.gz -C /root
mkdir -p /var/lib/mosquitto /var/lib/pcpower /etc/pcpower
cp /root/pcpower/dynamic-security.json /var/lib/mosquitto/
cp /root/pcpower/pcpower.db /var/lib/pcpower/
cp -a /root/pcpower/fw /var/lib/pcpower/
cp -a /root/pcpower/etc-pcpower/. /etc/pcpower/
cp -a /root/pcpower/etc-letsencrypt /etc/letsencrypt   # необязательно, certbot выпустит новый
```

4. Запустите `sudo ./deploy/install.sh`. Он увидит существующие данные и
   пароли и не будет их пересоздавать.

Устройства ищут сервер по имени и подключатся сами, как только DNS обновится.

## Переход со старой настройки

Если на сервере уже был Mosquitto со своим CA и пользователем `esp32home`,
установщик:
- сохранит старую настройку в `/etc/mosquitto.bak-ДАТА`;
- отключит старые файлы в `conf.d` (добавит к ним `.disabled`);
- перейдёт на dynamic security, поэтому старые пользователи из `password_file`
  перестанут работать.

Платы со старой прошивкой (`hswebtls.ino`, версии до 2.2.0) подключались по IP
и доверяли старому CA, с Let's Encrypt они работать не будут. Перепрошейте
их по USB на 2.2.0+ и привяжите заново через `/add`.

## Если что-то не так

| Симптом | Что проверить |
|---|---|
| Установщик: «не находится в DNS» | A-запись домена, подождите 5–30 минут после создания |
| Установщик: «порт 80 занят» | что там работает (`ss -ltnp 'sport = :80'`); для nginx — команда `--webroot` из сообщения |
| Бот не отвечает в Telegram | `journalctl -u pcpower -n 50`: неверный `BOT_TOKEN`, нет связи с Mosquitto |
| Устройство не регистрируется | `curl https://mosquito.ribnik.net:8443/health`, открыт ли порт 8443 у хостера (не только в ufw) |
| Устройство «не в сети» | `journalctl -u mosquitto -n 50`, открыт ли 8883, монитор порта на плате |
| Mosquitto не стартует | `mosquitto -c /etc/mosquitto/mosquitto.conf -v` покажет строку с ошибкой |

Многие хостеры закрывают порты ещё и в своей панели (security groups,
firewall). Проверьте, что там открыты 80, 8443 и 8883.
