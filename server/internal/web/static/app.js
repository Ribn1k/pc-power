// Немного JS: живое обновление статусов, подтверждения и копирование.
// Без фреймворков — сайт работает и без него, просто статусы обновятся по F5.

// Подтверждение опасных действий: <form data-confirm="Текст?">
document.addEventListener("submit", (e) => {
  const msg = e.target.dataset.confirm;
  if (msg && !confirm(msg)) e.preventDefault();
});

// Кнопка «Копировать»: <button data-copy="#id">
document.addEventListener("click", (e) => {
  const btn = e.target.closest("[data-copy]");
  if (!btn) return;
  const el = document.querySelector(btn.dataset.copy);
  navigator.clipboard.writeText(el.textContent).then(() => {
    btn.textContent = "Скопировано";
  });
});

function rssiLabel(v) {
  if (!v) return "—";
  const q = v >= -60 ? "отличный" : v >= -70 ? "хороший" : v >= -80 ? "слабый" : "очень слабый";
  return `${q} (${v} дБм)`;
}

function applyDevice(card, d) {
  const set = (f, fn) => card.querySelectorAll(`[data-f="${f}"]`).forEach(fn);
  card.classList.toggle("offline", !d.online);
  set("online", (el) => {
    el.textContent = d.online ? "на связи" : "не в сети";
    el.classList.toggle("is-on", d.online);
  });
  set("state", (el) => {
    const s = d.online ? d.state || "unknown" : "unknown";
    el.dataset.state = s;
    el.querySelector(".pc-text").textContent =
      s === "on" ? "ПК включён" : s === "off" ? "ПК выключен" : "Неизвестно";
  });
  set("fw", (el) => (el.textContent = d.fw || "—"));
  set("rssi", (el) => (el.textContent = rssiLabel(d.rssi)));
  set("ip", (el) => (el.textContent = d.ip || "—"));
}

async function refresh() {
  let list;
  try {
    const r = await fetch("/ui/devices.json", { cache: "no-store" });
    if (r.status === 401) return location.assign("/login");
    if (!r.ok) return;
    list = await r.json();
  } catch {
    return; // сеть моргнула — попробуем в следующий раз
  }

  // Страница «Добавить»: ждём появления нового устройства
  const pair = document.getElementById("pair");
  if (pair) {
    const known = new Set(pair.dataset.known.split(",").filter(Boolean));
    const fresh = list.find((d) => !known.has(d.id));
    if (fresh) return location.assign("/devices/" + fresh.id);
    if (Date.now() / 1000 > +pair.dataset.expires) {
      document.getElementById("pair-status").textContent = "Код истёк — обновите страницу и получите новый.";
      pair.style.opacity = 0.4;
    }
    return;
  }

  const byId = Object.fromEntries(list.map((d) => [d.id, d]));
  document.querySelectorAll("[data-dev]").forEach((card) => {
    const d = byId[card.dataset.dev];
    if (d) applyDevice(card, d);
  });
  const online = document.getElementById("st-online");
  if (online) {
    online.textContent = list.filter((d) => d.online).length;
    document.getElementById("st-on").textContent = list.filter((d) => d.online && d.state === "on").length;
  }
}

if (document.querySelector("[data-dev], #pair")) {
  refresh();
  setInterval(refresh, 4000);
}
