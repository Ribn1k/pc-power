"""
PC Power — Telegram-бот, сервер регистрации устройств и раздача обновлений.

Что делает:
  * /add в боте выдаёт одноразовый 6-значный код (живёт 15 минут);
  * ESP32 присылает этот код на HTTPS /api/provision, сервер создаёт для
    устройства отдельного пользователя в Mosquitto (dynamic security)
    с доступом только к своим топикам и привязывает его к Telegram-аккаунту;
  * бот показывает устройства пользователя, кнопки "Включить/Выключить",
    и присылает уведомления, когда ПК включился или выключился;
  * администратор отправляет боту файл прошивки .bin, сервер публикует его
    на https://<домен>:8443/fw/ и устройства обновляются по воздуху.

Топики устройства:
  pcpower/<device_id>/cmd     <- ON | OFF | FORCE_OFF | PING | OTA
  pcpower/<device_id>/state   -> on | off                      (retained)
  pcpower/<device_id>/online  -> 1 | 0 (LWT)                   (retained)
  pcpower/<device_id>/info    -> {"fw","ip","rssi","ota"}      (retained)
"""

import asyncio
import hashlib
import html
import io
import json
import logging
import os
import re
import secrets
import sqlite3
import ssl
import time
import uuid
from collections import Counter

import aiomqtt
from aiogram import Bot, Dispatcher, F
from aiogram.client.default import DefaultBotProperties
from aiogram.enums import ParseMode
from aiogram.exceptions import TelegramBadRequest
from aiogram.filters import Command, CommandObject, CommandStart
from aiogram.types import CallbackQuery, InlineKeyboardButton, InlineKeyboardMarkup, Message
from aiohttp import web

# ================= Настройки (переменные окружения) =================
BOT_TOKEN = os.environ["BOT_TOKEN"]
MQTT_HOST = os.getenv("MQTT_HOST", "127.0.0.1")
MQTT_PORT = int(os.getenv("MQTT_PORT", "1883"))
MQTT_USER = os.environ["MQTT_USER"]
MQTT_PASS = os.environ["MQTT_PASS"]
SERVER_NAME = os.getenv("SERVER_NAME", "mosquito.ribnik.net")
PUBLIC_MQTT_HOST = os.getenv("PUBLIC_MQTT_HOST", SERVER_NAME)
PUBLIC_MQTT_PORT = int(os.getenv("PUBLIC_MQTT_PORT", "8883"))
HTTP_PORT = int(os.getenv("HTTP_PORT", "8443"))
PUBLIC_BASE_URL = os.getenv("PUBLIC_BASE_URL", f"https://{SERVER_NAME}:{HTTP_PORT}")
# Сертификат Let's Encrypt; копируется сюда deploy-hook'ом certbot при каждом продлении
TLS_CERT = os.getenv("TLS_CERT", "/etc/pcpower/tls/fullchain.pem")
TLS_KEY = os.getenv("TLS_KEY", "/etc/pcpower/tls/privkey.pem")
DB_PATH = os.getenv("DB_PATH", "/var/lib/pcpower/pcpower.db")
FW_DIR = os.getenv("FW_DIR", "/var/lib/pcpower/fw")
ADMIN_IDS = {int(x) for x in os.getenv("ADMIN_IDS", "").replace(" ", "").split(",") if x}

PAIR_CODE_TTL = 15 * 60
ROOT = "pcpower"
DYNSEC_TOPIC = "$CONTROL/dynamic-security/v1"
DYNSEC_RESPONSE = DYNSEC_TOPIC + "/response"
MAX_FW_SIZE = 0x1E0000          # раздел приложения в схеме "Minimal SPIFFS (1.9MB APP with OTA)"
OTA_BROADCAST_DELAY = 0.5       # пауза между командами OTA, чтобы не качали все разом

DEVICE_ID_RE = re.compile(r"^pc-[0-9a-f]{12}$")
DEVICE_KEY_RE = re.compile(r"^[0-9a-f]{32}$")
PAIR_CODE_RE = re.compile(r"^\d{6}$")
FW_TAG_RE = re.compile(rb"PCPWR_FW=(\d+\.\d+\.\d+);")

log = logging.getLogger("pcpower")


def vtuple(v: str) -> tuple[int, ...]:
    try:
        return tuple(int(x) for x in v.split("."))
    except (ValueError, AttributeError):
        return (0,)


# ================= База данных =================
class Storage:
    def __init__(self, path: str):
        os.makedirs(os.path.dirname(os.path.abspath(path)), exist_ok=True)
        self.db = sqlite3.connect(path)
        self.db.row_factory = sqlite3.Row
        self.db.executescript(
            """
            CREATE TABLE IF NOT EXISTS devices (
                device_id  TEXT PRIMARY KEY,
                owner_id   INTEGER NOT NULL,
                key_hash   TEXT NOT NULL,
                name       TEXT NOT NULL,
                fw         TEXT,
                created_at INTEGER NOT NULL
            );
            CREATE TABLE IF NOT EXISTS pair_codes (
                code       TEXT PRIMARY KEY,
                owner_id   INTEGER NOT NULL,
                expires_at INTEGER NOT NULL
            );
            """
        )

    def new_pair_code(self, owner_id: int) -> str:
        now = int(time.time())
        self.db.execute("DELETE FROM pair_codes WHERE expires_at < ? OR owner_id = ?", (now, owner_id))
        while True:
            code = f"{secrets.randbelow(10**6):06d}"
            try:
                self.db.execute(
                    "INSERT INTO pair_codes VALUES (?, ?, ?)", (code, owner_id, now + PAIR_CODE_TTL)
                )
                self.db.commit()
                return code
            except sqlite3.IntegrityError:
                continue

    def take_pair_code(self, code: str) -> int | None:
        """Одноразовый код: удаляется при первом использовании."""
        row = self.db.execute("SELECT owner_id, expires_at FROM pair_codes WHERE code = ?", (code,)).fetchone()
        if not row:
            return None
        self.db.execute("DELETE FROM pair_codes WHERE code = ?", (code,))
        self.db.commit()
        return row["owner_id"] if row["expires_at"] >= time.time() else None

    def get_device(self, device_id: str):
        return self.db.execute("SELECT * FROM devices WHERE device_id = ?", (device_id,)).fetchone()

    def user_devices(self, owner_id: int):
        return self.db.execute(
            "SELECT * FROM devices WHERE owner_id = ? ORDER BY created_at", (owner_id,)
        ).fetchall()

    def all_devices(self):
        return self.db.execute("SELECT * FROM devices ORDER BY created_at").fetchall()

    def save_device(self, device_id: str, owner_id: int, key_hash: str, fw: str):
        if self.get_device(device_id):
            self.db.execute(
                "UPDATE devices SET owner_id = ?, fw = ? WHERE device_id = ?", (owner_id, fw, device_id)
            )
        else:
            self.db.execute(
                "INSERT INTO devices VALUES (?, ?, ?, ?, ?, ?)",
                (device_id, owner_id, key_hash, f"ПК {device_id[-6:].upper()}", fw, int(time.time())),
            )
        self.db.commit()

    def set_fw(self, device_id: str, fw: str):
        self.db.execute("UPDATE devices SET fw = ? WHERE device_id = ?", (fw, device_id))
        self.db.commit()

    def rename(self, device_id: str, name: str):
        self.db.execute("UPDATE devices SET name = ? WHERE device_id = ?", (name, device_id))
        self.db.commit()

    def delete(self, device_id: str):
        self.db.execute("DELETE FROM devices WHERE device_id = ?", (device_id,))
        self.db.commit()


# ================= Прошивки =================
def manifest_path() -> str:
    return os.path.join(FW_DIR, "manifest.json")


def read_manifest() -> dict | None:
    try:
        with open(manifest_path(), encoding="utf-8") as f:
            return json.load(f)
    except (OSError, ValueError):
        return None


def write_atomic(path: str, data: bytes):
    tmp = path + ".tmp"
    with open(tmp, "wb") as f:
        f.write(data)
    os.replace(tmp, path)


def publish_firmware(data: bytes, version: str) -> dict:
    """Сохранить .bin и обновить манифест, который читают устройства."""
    os.makedirs(FW_DIR, exist_ok=True)
    name = f"pc_power-{version}.bin"
    write_atomic(os.path.join(FW_DIR, name), data)
    manifest = {
        "version": version,
        "url": f"{PUBLIC_BASE_URL}/fw/{name}",
        "md5": hashlib.md5(data).hexdigest(),
        "size": len(data),
        "published_at": int(time.time()),
    }
    # манифест пишется последним: устройство не увидит новую версию, пока файл не готов
    write_atomic(manifest_path(), json.dumps(manifest, ensure_ascii=False, indent=2).encode())
    return manifest


# ================= MQTT =================
class Mqtt:
    def __init__(self):
        self.client: aiomqtt.Client | None = None
        self.ready = asyncio.Event()
        self.pending: dict[str, asyncio.Future] = {}
        self.state: dict[str, str] = {}    # device_id -> on/off
        self.online: dict[str, str] = {}   # device_id -> 1/0
        self.info: dict[str, dict] = {}    # device_id -> {"fw", "ip", "rssi", "ota"}

    async def run(self):
        while True:
            try:
                async with aiomqtt.Client(
                    hostname=MQTT_HOST,
                    port=MQTT_PORT,
                    username=MQTT_USER,
                    password=MQTT_PASS,
                    identifier="pcpower-bot",
                ) as client:
                    self.client = client
                    for kind in ("state", "online", "info"):
                        await client.subscribe(f"{ROOT}/+/{kind}", qos=1)
                    await client.subscribe(DYNSEC_RESPONSE, qos=1)
                    self.ready.set()
                    log.info("MQTT connected")
                    async for msg in client.messages:
                        try:
                            await self._handle(msg)
                        except Exception:
                            log.exception("MQTT message handling failed")
            except aiomqtt.MqttError as e:
                log.warning("MQTT disconnected: %s, retry in 5 s", e)
            finally:
                self.ready.clear()
                self.client = None
            await asyncio.sleep(5)

    async def _handle(self, msg: aiomqtt.Message):
        topic = msg.topic.value
        payload = msg.payload.decode(errors="replace") if isinstance(msg.payload, (bytes, bytearray)) else str(msg.payload)

        if topic == DYNSEC_RESPONSE:
            for r in json.loads(payload).get("responses", []):
                fut = self.pending.get(r.get("correlationData"))
                if fut and not fut.done():
                    fut.set_result(r)
            return

        parts = topic.split("/")
        if len(parts) != 3 or parts[0] != ROOT:
            return
        device_id, kind = parts[1], parts[2]

        if kind == "info":
            try:
                data = json.loads(payload)
            except ValueError:
                return
            old = self.info.get(device_id, {})
            self.info[device_id] = data
            if data.get("fw") and data.get("fw") != old.get("fw"):
                storage.set_fw(device_id, str(data["fw"])[:16])
            ota = str(data.get("ota", ""))
            if not msg.retain and ota != old.get("ota", "") and ota.startswith(("failed", "rolled back")):
                await notify_admins(f"OTA <code>{device_id}</code>: {html.escape(ota)}")
            return

        cache = {"state": self.state, "online": self.online}.get(kind)
        if cache is None:
            return
        old = cache.get(device_id)
        cache[device_id] = payload
        # retained-сообщения приходят при старте бота — о них не уведомляем
        if not msg.retain and old is not None and old != payload:
            await notify_change(device_id, kind, payload)

    async def publish(self, topic: str, payload: str):
        if not self.client:
            raise RuntimeError("MQTT is not connected")
        await self.client.publish(topic, payload, qos=1)

    async def dynsec(self, commands: list[dict]) -> list[dict]:
        """Отправить команды плагину dynamic security и дождаться ответов."""
        await asyncio.wait_for(self.ready.wait(), 10)
        loop = asyncio.get_running_loop()
        futures = []
        for cmd in commands:
            corr = uuid.uuid4().hex
            cmd["correlationData"] = corr
            fut = loop.create_future()
            self.pending[corr] = fut
            futures.append(fut)
        try:
            await self.publish(DYNSEC_TOPIC, json.dumps({"commands": commands}))
            return await asyncio.wait_for(asyncio.gather(*futures), 10)
        finally:
            for cmd in commands:
                self.pending.pop(cmd["correlationData"], None)


storage = Storage(DB_PATH)
mqtt = Mqtt()
bot = Bot(BOT_TOKEN, default=DefaultBotProperties(parse_mode=ParseMode.HTML))
dp = Dispatcher()


# ================= Mosquitto: учётки устройств =================
def device_acls(device_id: str) -> list[dict]:
    base = f"{ROOT}/{device_id}"
    return [
        {"acltype": "publishClientSend", "topic": f"{base}/state", "allow": True},
        {"acltype": "publishClientSend", "topic": f"{base}/online", "allow": True},
        {"acltype": "publishClientSend", "topic": f"{base}/info", "allow": True},
        {"acltype": "subscribePattern", "topic": f"{base}/cmd", "allow": True},
    ]


async def create_device_account(device_id: str, password: str):
    role = f"dev_{device_id}"
    # Роль пересоздаётся каждый раз, чтобы у старых устройств обновлялись права
    results = await mqtt.dynsec(
        [
            {"command": "deleteClient", "username": device_id},   # нет такого — не страшно
            {"command": "deleteRole", "rolename": role},          # нет такой — не страшно
            {"command": "createRole", "rolename": role, "acls": device_acls(device_id)},
            {"command": "createClient", "username": device_id, "password": password, "roles": [{"rolename": role}]},
        ]
    )
    for r in results[2:]:
        if r.get("error"):
            raise RuntimeError(f"{r.get('command')} failed: {r['error']}")


async def delete_device_account(device_id: str):
    await mqtt.dynsec(
        [
            {"command": "deleteClient", "username": device_id},
            {"command": "deleteRole", "rolename": f"dev_{device_id}"},
        ]
    )


# ================= HTTPS: регистрация устройства =================
class FailLimiter:
    """Не больше 10 неудачных попыток с одного IP за 10 минут."""

    def __init__(self, limit=10, window=600):
        self.limit, self.window = limit, window
        self.fails: dict[str, list[float]] = {}

    def _recent(self, ip):
        now = time.time()
        lst = [t for t in self.fails.get(ip, []) if now - t < self.window]
        self.fails[ip] = lst
        return lst

    def blocked(self, ip) -> bool:
        return len(self._recent(ip)) >= self.limit

    def fail(self, ip):
        self._recent(ip).append(time.time())


limiter = FailLimiter()


async def health_handler(request: web.Request) -> web.Response:
    """Для мониторинга (UptimeRobot и т.п.): 200, если бот подключён к Mosquitto."""
    ok = mqtt.ready.is_set()
    return web.json_response(
        {"ok": ok, "mqtt": ok, "devices_online": sum(1 for v in mqtt.online.values() if v == "1")},
        status=200 if ok else 503,
    )


async def provision_handler(request: web.Request) -> web.Response:
    ip = request.remote or "?"
    if limiter.blocked(ip):
        return web.json_response({"error": "too_many_attempts"}, status=429)

    try:
        data = await request.json()
        device_id = str(data["device_id"])
        device_key = str(data["device_key"])
        pair_code = str(data["pair_code"]).strip()
        fw = str(data.get("fw", ""))[:16]
    except Exception:
        limiter.fail(ip)
        return web.json_response({"error": "bad_request"}, status=400)

    if not (DEVICE_ID_RE.match(device_id) and DEVICE_KEY_RE.match(device_key) and PAIR_CODE_RE.match(pair_code)):
        limiter.fail(ip)
        return web.json_response({"error": "bad_request"}, status=400)

    owner_id = storage.take_pair_code(pair_code)
    if owner_id is None:
        limiter.fail(ip)
        log.info("Provision %s: bad code from %s", device_id, ip)
        return web.json_response({"error": "bad_code"}, status=403)

    key_hash = hashlib.sha256(device_key.encode()).hexdigest()
    existing = storage.get_device(device_id)
    if existing and not secrets.compare_digest(existing["key_hash"], key_hash):
        # кто-то пытается присвоить чужой device_id
        limiter.fail(ip)
        log.warning("Provision %s: key mismatch from %s", device_id, ip)
        await safe_send(owner_id, "Не удалось подключить устройство: оно уже зарегистрировано. Обратитесь в поддержку.")
        return web.json_response({"error": "key_mismatch"}, status=403)

    password = secrets.token_urlsafe(24)
    try:
        await create_device_account(device_id, password)
    except Exception:
        log.exception("Provision %s: broker error", device_id)
        return web.json_response({"error": "broker_error"}, status=503)

    old_owner = existing["owner_id"] if existing else None
    storage.save_device(device_id, owner_id, key_hash, fw)
    dev = storage.get_device(device_id)
    log.info("Provision %s: OK, owner %s", device_id, owner_id)

    if old_owner and old_owner != owner_id:
        await safe_send(old_owner, f"Устройство «{html.escape(dev['name'])}» привязано к другому аккаунту.")
    await safe_send(owner_id, f"Устройство «{html.escape(dev['name'])}» подключено!")
    await send_device_card(owner_id, dev)

    return web.json_response(
        {
            "mqtt_user": device_id,
            "mqtt_pass": password,
            "mqtt_host": PUBLIC_MQTT_HOST,
            "mqtt_port": PUBLIC_MQTT_PORT,
        }
    )


# ================= Telegram: общее =================
async def safe_send(chat_id: int, text: str, **kwargs):
    try:
        await bot.send_message(chat_id, text, **kwargs)
    except Exception:
        log.exception("Telegram send to %s failed", chat_id)


async def notify_admins(text: str):
    for admin_id in ADMIN_IDS:
        await safe_send(admin_id, text)


def is_admin(user_id: int) -> bool:
    return user_id in ADMIN_IDS


def device_text(dev) -> str:
    did = dev["device_id"]
    online = mqtt.online.get(did) == "1"
    pc = {"on": "включён", "off": "выключен"}.get(mqtt.state.get(did), "неизвестно")
    fw = mqtt.info.get(did, {}).get("fw") or dev["fw"] or "?"
    return (
        f"<b>{html.escape(dev['name'])}</b>\n"
        f"Устройство: {'в сети' if online else 'не в сети'}\n"
        f"ПК: {pc}\n"
        f"Прошивка: {html.escape(str(fw))}\n"
        f"<code>{did}</code>"
    )


def device_kb(did: str) -> InlineKeyboardMarkup:
    b = lambda text, act: InlineKeyboardButton(text=text, callback_data=f"d:{did}:{act}")
    return InlineKeyboardMarkup(
        inline_keyboard=[
            [b("Включить", "on"), b("Выключить", "off")],
            [b("Обновить", "refresh"), b("Принудительно выкл.", "force")],
            [b("Удалить устройство", "del")],
        ]
    )


def confirm_kb(did: str, act: str) -> InlineKeyboardMarkup:
    return InlineKeyboardMarkup(
        inline_keyboard=[
            [
                InlineKeyboardButton(text="Да", callback_data=f"d:{did}:{act}yes"),
                InlineKeyboardButton(text="Отмена", callback_data=f"d:{did}:cancel"),
            ]
        ]
    )


async def send_device_card(chat_id: int, dev):
    await safe_send(chat_id, device_text(dev), reply_markup=device_kb(dev["device_id"]))


async def notify_change(device_id: str, kind: str, value: str):
    dev = storage.get_device(device_id)
    if not dev:
        return
    name = html.escape(dev["name"])
    if kind == "state":
        text = f"ПК «{name}» включился" if value == "on" else f"ПК «{name}» выключился"
    else:
        text = f"Устройство «{name}» снова в сети" if value == "1" else f"Устройство «{name}» потеряло связь"
    await safe_send(dev["owner_id"], text)


# ================= Telegram: пользователь =================
HELP = (
    "Я включаю и выключаю ваш компьютер удалённо.\n\n"
    "<b>Как подключить устройство</b>\n"
    "1. Отправьте /add — я пришлю код.\n"
    "2. Подключите устройство к питанию, на телефоне подключитесь к Wi-Fi сети <b>PCPower-XXXXXX</b>.\n"
    "3. На открывшейся странице выберите домашний Wi-Fi, введите пароль и код.\n\n"
    "/devices — мои устройства\n"
    "/add — подключить новое устройство\n"
    "/rename XXXXXX Название — переименовать (XXXXXX — последние 6 символов ID)"
)

ADMIN_HELP = (
    "\n\n<b>Администратор</b>\n"
    "Пришлите файл .bin — опубликую новую прошивку.\n"
    "/fw — текущая прошивка и версии на устройствах\n"
    "/ota_all — разослать обновление всем устройствам в сети\n"
    "/ota XXXXXX — обновить одно устройство"
)


@dp.message(CommandStart())
@dp.message(Command("help"))
async def cmd_start(message: Message):
    await message.answer(HELP + (ADMIN_HELP if is_admin(message.from_user.id) else ""))


@dp.message(Command("add"))
async def cmd_add(message: Message):
    code = storage.new_pair_code(message.from_user.id)
    await message.answer(
        f"Ваш код: <code>{code}</code>\n"
        f"Действует {PAIR_CODE_TTL // 60} минут.\n\n"
        "Подключитесь с телефона к Wi-Fi сети <b>PCPower-XXXXXX</b>, выберите домашнюю сеть "
        "и введите этот код. Когда устройство подключится, я напишу."
    )


@dp.message(Command("devices"))
async def cmd_devices(message: Message):
    devices = storage.user_devices(message.from_user.id)
    if not devices:
        await message.answer("У вас пока нет устройств. Отправьте /add, чтобы подключить.")
        return
    for dev in devices:
        await message.answer(device_text(dev), reply_markup=device_kb(dev["device_id"]))


@dp.message(Command("rename"))
async def cmd_rename(message: Message, command: CommandObject):
    args = (command.args or "").split(maxsplit=1)
    if len(args) != 2:
        await message.answer("Формат: /rename XXXXXX Новое название")
        return
    suffix, name = args[0].lower(), args[1].strip()[:40]
    matches = [d for d in storage.user_devices(message.from_user.id) if d["device_id"].endswith(suffix)]
    if len(matches) != 1:
        await message.answer("Устройство не найдено. Посмотрите ID в /devices.")
        return
    storage.rename(matches[0]["device_id"], name)
    await message.answer(f"Готово: «{html.escape(name)}»")


async def edit_card(cb: CallbackQuery, dev, markup=None):
    try:
        await cb.message.edit_text(device_text(dev), reply_markup=markup or device_kb(dev["device_id"]))
    except TelegramBadRequest:
        pass  # текст не изменился


@dp.callback_query(F.data.startswith("d:"))
async def on_button(cb: CallbackQuery):
    try:
        _, did, action = cb.data.split(":", 2)
    except ValueError:
        await cb.answer()
        return
    dev = storage.get_device(did)
    if not dev or dev["owner_id"] != cb.from_user.id:
        await cb.answer("Устройство не найдено", show_alert=True)
        return

    online = mqtt.online.get(did) == "1"
    state = mqtt.state.get(did)

    async def send(cmd: str, ok_text: str):
        if not online:
            await cb.answer("Устройство не в сети", show_alert=True)
            return
        try:
            await mqtt.publish(f"{ROOT}/{did}/cmd", cmd)
            await cb.answer(ok_text)
        except Exception:
            log.exception("Publish failed")
            await cb.answer("Сервер временно недоступен", show_alert=True)

    if action == "on":
        if state == "on":
            await cb.answer("ПК уже включён")
        else:
            await send("ON", "Включаю…")
    elif action == "off":
        if state == "off":
            await cb.answer("ПК уже выключен")
        else:
            await send("OFF", "Выключаю…")
    elif action == "force":
        await cb.message.edit_reply_markup(reply_markup=confirm_kb(did, "force"))
        await cb.answer("Принудительное выключение может привести к потере несохранённых данных")
    elif action == "forceyes":
        await send("FORCE_OFF", "Принудительно выключаю…")
        await edit_card(cb, dev)
    elif action == "refresh":
        if online:
            try:
                await mqtt.publish(f"{ROOT}/{did}/cmd", "PING")
                await asyncio.sleep(1.5)
            except Exception:
                pass
        await edit_card(cb, dev)
        await cb.answer()
    elif action == "del":
        await cb.message.edit_reply_markup(reply_markup=confirm_kb(did, "del"))
        await cb.answer("Удалить устройство из аккаунта?")
    elif action == "delyes":
        try:
            await delete_device_account(did)
        except Exception:
            log.exception("Delete failed")
            await cb.answer("Сервер временно недоступен", show_alert=True)
            return
        storage.delete(did)
        mqtt.state.pop(did, None)
        mqtt.online.pop(did, None)
        mqtt.info.pop(did, None)
        await cb.message.edit_text(
            f"Устройство «{html.escape(dev['name'])}» удалено. "
            "Оно само перейдёт в режим настройки, и его можно подключить заново через /add."
        )
        await cb.answer()
    elif action == "cancel":
        await edit_card(cb, dev)
        await cb.answer()
    else:
        await cb.answer()


# ================= Telegram: администратор, OTA =================
def ota_all_kb() -> InlineKeyboardMarkup:
    return InlineKeyboardMarkup(
        inline_keyboard=[[InlineKeyboardButton(text="Разослать всем сейчас", callback_data="ota:all")]]
    )


@dp.message(F.document)
async def on_firmware_upload(message: Message):
    if not is_admin(message.from_user.id):
        return
    doc = message.document
    if not (doc.file_name or "").lower().endswith(".bin"):
        await message.answer("Пришлите файл прошивки с расширением .bin.")
        return
    if doc.file_size and doc.file_size > MAX_FW_SIZE:
        await message.answer(f"Файл больше {MAX_FW_SIZE // 1024} КБ и не поместится в раздел OTA.")
        return

    buf = io.BytesIO()
    await bot.download(doc, destination=buf)
    data = buf.getvalue()

    if not data or data[0] != 0xE9:
        await message.answer(
            "Это не образ приложения ESP32. Нужен файл <code>pc_power.ino.bin</code> "
            "(не <code>merged</code>, не <code>bootloader</code>, не <code>partitions</code>)."
        )
        return
    m = FW_TAG_RE.search(data)
    if not m:
        await message.answer("В файле нет метки <code>PCPWR_FW=…</code>. Это точно прошивка PC Power?")
        return
    version = m.group(1).decode()
    current = read_manifest()
    if current and vtuple(version) <= vtuple(current.get("version", "0")):
        await message.answer(
            f"Версия {version} не новее опубликованной {html.escape(current['version'])}. "
            "Увеличьте <code>FW_VERSION</code> в прошивке и соберите заново."
        )
        return

    manifest = publish_firmware(data, version)
    log.info("Firmware %s published by %s", version, message.from_user.id)
    await message.answer(
        f"Прошивка <b>{version}</b> опубликована ({manifest['size'] // 1024} КБ, MD5 <code>{manifest['md5']}</code>).\n"
        "Устройства сами проверят обновление в течение суток. "
        "Сначала можно обновить одно своё устройство: /ota XXXXXX",
        reply_markup=ota_all_kb(),
    )


async def broadcast_ota(admin_id: int):
    targets = [d["device_id"] for d in storage.all_devices() if mqtt.online.get(d["device_id"]) == "1"]
    await safe_send(admin_id, f"Отправляю команду обновления на {len(targets)} устройств…")
    sent = 0
    for did in targets:
        try:
            await mqtt.publish(f"{ROOT}/{did}/cmd", "OTA")
            sent += 1
        except Exception:
            log.exception("OTA publish to %s failed", did)
        await asyncio.sleep(OTA_BROADCAST_DELAY)
    await safe_send(admin_id, f"Команда отправлена на {sent} устройств. Версии можно посмотреть через /fw.")


@dp.message(Command("ota_all"))
async def cmd_ota_all(message: Message):
    if not is_admin(message.from_user.id):
        return
    if not read_manifest():
        await message.answer("Прошивка ещё не опубликована. Пришлите файл .bin.")
        return
    asyncio.create_task(broadcast_ota(message.from_user.id))


@dp.callback_query(F.data == "ota:all")
async def on_ota_all(cb: CallbackQuery):
    if not is_admin(cb.from_user.id):
        await cb.answer()
        return
    await cb.message.edit_reply_markup(reply_markup=None)
    await cb.answer("Рассылаю")
    asyncio.create_task(broadcast_ota(cb.from_user.id))


@dp.message(Command("ota"))
async def cmd_ota_one(message: Message, command: CommandObject):
    if not is_admin(message.from_user.id):
        return
    suffix = (command.args or "").strip().lower()
    matches = [d for d in storage.all_devices() if suffix and d["device_id"].endswith(suffix)]
    if len(matches) != 1:
        await message.answer("Формат: /ota XXXXXX (последние символы ID устройства)")
        return
    did = matches[0]["device_id"]
    if mqtt.online.get(did) != "1":
        await message.answer("Устройство не в сети.")
        return
    await mqtt.publish(f"{ROOT}/{did}/cmd", "OTA")
    await message.answer(f"Команда отправлена на <code>{did}</code>. Результат будет виден в /fw через минуту-две.")


@dp.message(Command("fw"))
async def cmd_fw(message: Message):
    if not is_admin(message.from_user.id):
        return
    manifest = read_manifest()
    lines = [
        f"Опубликована: <b>{html.escape(manifest['version'])}</b>" if manifest else "Прошивка ещё не опубликована"
    ]
    devices = storage.all_devices()
    versions = Counter((mqtt.info.get(d["device_id"], {}).get("fw") or d["fw"] or "?") for d in devices)
    online = sum(1 for d in devices if mqtt.online.get(d["device_id"]) == "1")
    lines.append(f"Устройств: {len(devices)}, в сети: {online}")
    for ver, count in sorted(versions.items(), key=lambda kv: vtuple(kv[0]), reverse=True):
        lines.append(f"  {html.escape(ver)}: {count}")
    problems = [
        (did, info.get("ota"))
        for did, info in mqtt.info.items()
        if str(info.get("ota", "")).startswith(("failed", "rolled back"))
    ]
    if problems:
        lines.append("\nПроблемы с обновлением:")
        lines += [f"  <code>{did}</code>: {html.escape(str(ota))}" for did, ota in problems[:20]]
    await message.answer("\n".join(lines))


# ================= Запуск =================
async def main():
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    if not ADMIN_IDS:
        log.warning("ADMIN_IDS is empty: firmware upload is disabled")
    os.makedirs(FW_DIR, exist_ok=True)

    mqtt_task = asyncio.create_task(mqtt.run())

    ssl_ctx = ssl.create_default_context(ssl.Purpose.CLIENT_AUTH)
    ssl_ctx.load_cert_chain(TLS_CERT, TLS_KEY)
    app = web.Application(client_max_size=4096)
    app.router.add_get("/health", health_handler)
    app.router.add_post("/api/provision", provision_handler)
    app.router.add_static("/fw/", FW_DIR, show_index=False)
    runner = web.AppRunner(app)
    await runner.setup()
    await web.TCPSite(runner, "0.0.0.0", HTTP_PORT, ssl_context=ssl_ctx).start()
    log.info("HTTPS on :%d (provisioning + firmware)", HTTP_PORT)

    try:
        await dp.start_polling(bot)
    finally:
        mqtt_task.cancel()
        await runner.cleanup()


if __name__ == "__main__":
    asyncio.run(main())
