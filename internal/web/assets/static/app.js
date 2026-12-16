// RumahNet dashboard: fetches the JSON API every 30 s and fills the page.
// Values are written with textContent only; nothing from the API is parsed as HTML.
"use strict";

const REFRESH_MS = 30000;
const SVG = "http://www.w3.org/2000/svg";
const num = new Intl.NumberFormat("id-ID", { maximumFractionDigits: 2 });
const num1 = new Intl.NumberFormat("id-ID", { minimumFractionDigits: 1, maximumFractionDigits: 1 });
const num2 = new Intl.NumberFormat("id-ID", { minimumFractionDigits: 2, maximumFractionDigits: 2 });
// 24-hour times with colons everywhere (id-ID Intl would write 19.05.42), so
// the live clock and every data timestamp read the same way side by side.
const two = (n) => String(n).padStart(2, "0");
const shortClock = { format: (d) => `${two(d.getHours())}:${two(d.getMinutes())}` };
const clock = { format: (d) => `${shortClock.format(d)}:${two(d.getSeconds())}` };
const dayMonth = new Intl.DateTimeFormat("id-ID", { day: "numeric", month: "short" });
const dayClock = { format: (d) => `${dayMonth.format(d)} ${shortClock.format(d)}` };
const dateLine = new Intl.DateTimeFormat("id-ID", { weekday: "short", day: "numeric", month: "short" });
const zoneFmt = new Intl.DateTimeFormat("id-ID", { timeZoneName: "short" });
const monthName = new Intl.DateTimeFormat("id-ID", { month: "long", year: "numeric" });

const $ = (id) => document.getElementById(id);
let range = "24h";
let busy = false;
let limits = null;
let lastHistory = null;

function setText(id, text) { $(id).textContent = text; }
function fmt(v, f = num) { return v === null || v === undefined ? "-" : f.format(v); }

function bytes(n) {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  let v = n;
  while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
  return (i === 0 ? String(v) : num.format(v)) + " " + units[i];
}

function duration(sec) {
  const d = Math.floor(sec / 86400);
  const h = Math.floor((sec % 86400) / 3600);
  const m = Math.floor((sec % 3600) / 60);
  if (d > 0) return `${d} hari ${h} jam`;
  if (h > 0) return `${h} jam ${m} menit`;
  return `${m} menit`;
}

function ago(date) {
  const sec = Math.floor((Date.now() - date.getTime()) / 1000);
  if (sec < 1) return "baru saja"; // also absorbs a browser clock slightly behind the server
  if (sec < 60) return `${sec} detik lalu`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min} menit lalu`;
  return `${Math.floor(min / 60)} jam lalu`;
}

function zoneName(d) {
  const part = zoneFmt.formatToParts(d).find((p) => p.type === "timeZoneName");
  return part ? part.value : "";
}

// Live clock: one pending timeout at most, scheduled for the next second
// boundary so the display never drifts, and none while the tab is hidden.
let dataAt = null; // collected_at of the snapshot shown on the page
let tickTimer = 0;

function tick() {
  const now = new Date();
  const el = $("now");
  el.textContent = clock.format(now);
  el.dateTime = now.toISOString();
  setText("now-meta", [zoneName(now), dateLine.format(now)].filter(Boolean).join(" · "));
  setText("updated-age", dataAt ? ago(dataAt) : "");
  tickTimer = setTimeout(tick, 1000 - (Date.now() % 1000));
}

function startClock() { clearTimeout(tickTimer); tick(); }
function stopClock() { clearTimeout(tickTimer); tickTimer = 0; }

function monthLabel(key) {
  const [y, m] = key.split("-").map(Number);
  return monthName.format(new Date(y, m - 1, 1));
}

async function getJSON(url) {
  const res = await fetch(url, { cache: "no-store", credentials: "same-origin" });
  if (res.status === 401) {
    window.location.assign("/login");
    throw new Error("login required");
  }
  if (!res.ok) throw new Error(`${url}: HTTP ${res.status}`);
  return res.json();
}

// ruler places the marker inside [lo, hi] and the allowed band inside it.
function ruler(id, value, lo, hi, bandLo, bandHi) {
  const el = $(id);
  const band = el.querySelector(".band");
  const mark = el.querySelector(".mark");
  const pos = (v) => Math.min(100, Math.max(0, ((v - lo) / (hi - lo)) * 100));
  band.style.left = pos(bandLo) + "%";
  band.style.width = (pos(bandHi) - pos(bandLo)) + "%";
  el.classList.toggle("has-value", value !== null && value !== undefined);
  if (value === null || value === undefined) return false;
  mark.style.left = pos(value) + "%";
  const out = value < bandLo || value > bandHi;
  el.classList.toggle("is-out", out);
  return out;
}

// The API reports an error kind only; the full error stays in the log.
const ERROR_TEXT = {
  timeout: "ONT tidak menjawab sebelum batas waktu",
  unreachable: "koneksi Telnet ke ONT gagal",
  no_data: "ONT tidak mengirim data",
  auth: "ONT menolak login",
};

const HEALTH = {
  starting: ["is-warn", "Menunggu poll pertama", () => "Collector baru berjalan. Data muncul setelah poll pertama berhasil."],
  auth_failed: ["is-bad", "Login Telnet ONT ditolak", (st) => {
    const next = st.login_paused_until ? ` Percobaan login berikutnya pukul ${shortClock.format(new Date(st.login_paused_until))}.` : "";
    return "Periksa ONT_USERNAME dan ONT_PASSWORD di .env, lalu restart collector." + next;
  }],
  ont_unreachable: ["is-bad", "ONT tidak terjangkau", (st) =>
    `Poll terakhir gagal: ${ERROR_TEXT[st.last_error_kind] || "tanpa keterangan"}. Detail ada di log collector.`],
  stale: ["is-bad", "Data usang", (st) => st.last_ok_at
    ? `Poll terakhir berhasil ${ago(new Date(st.last_ok_at))}. Nilai di bawah bukan kondisi sekarang.`
    : "Belum ada poll yang berhasil."],
};

function issues(snap) {
  const out = [];
  if (!snap || !limits) return out;
  const o = snap.optic;
  if (o && o.link_status && o.link_status.toLowerCase() !== "ok") out.push(`link optik ${o.link_status}`);
  if (o && o.rx_power_dbm !== null && (o.rx_power_dbm < limits.rx_min_dbm || o.rx_power_dbm > limits.rx_max_dbm)) out.push("RxPower di luar batas");
  const t = snap.temperatures;
  if (t && t.soc_c !== null && t.soc_c >= limits.soc_max_c) out.push("SoC terlalu panas");
  if (t && t.optic_c !== null && t.optic_c >= limits.optic_max_c) out.push("modul optik terlalu panas");
  if (snap.errors && snap.errors.length) out.push(`${snap.errors.length} bagian data gagal dibaca`);
  return out;
}

const WAN_CLASS = {
  rfc1918: "Privat RFC 1918 (CGNAT ISP)",
  rfc6598: "Shared RFC 6598 (CGNAT)",
  public: "Publik",
  none: "Tidak ada IPv4",
  other: "Khusus (tidak dirutekan)",
};
const WAN_TAG = {
  rfc1918: "CGNAT · RFC 1918",
  rfc6598: "CGNAT · RFC 6598",
  public: "IP publik",
  other: "Alamat khusus",
};

function wanSummary(w) {
  if (!w) return "";
  const ip = w.ipv4 ? w.ipv4.trim() : "";
  const tag = WAN_TAG[w.ipv4_class] || (w.behind_cgnat ? "CGNAT" : "");
  if (!ip) return "WAN tanpa IPv4";
  return tag ? `WAN IPv4 ${ip} (${tag})` : `WAN IPv4 ${ip}`;
}

function renderState(st) {
  const box = $("state");
  let cls, title, detail;
  if (HEALTH[st.health]) {
    const h = HEALTH[st.health];
    [cls, title, detail] = [h[0], h[1], h[2](st)];
  } else {
    const found = issues(st.snapshot);
    if (found.length) {
      cls = "is-warn";
      title = "Perlu dicek";
      detail = found.join(", ") + ".";
    } else {
      cls = "is-ok";
      title = "Jalur internet normal";
      const wanInfo = wanSummary(st.snapshot && st.snapshot.wan);
      detail = `Poll terakhir berhasil pukul ${clock.format(new Date(st.last_ok_at))}` + (wanInfo ? ` · ${wanInfo}.` : ".");
    }
  }
  box.className = "state " + cls;
  setText("state-title", title);
  setText("state-detail", detail);
  $("retry").hidden = true;
}

function renderSnapshot(st) {
  const snap = st.snapshot;
  const stale = st.health !== "ok";
  const asOf = snap ? `${stale ? "Nilai terakhir dari " : "Per "}${clock.format(new Date(snap.collected_at))}` : "";
  for (const panel of document.querySelectorAll("[data-live]")) {
    panel.classList.toggle("is-stale", stale && !!snap);
    panel.querySelector("[data-as-of]").textContent = snap ? asOf : "Belum ada data";
  }
  const o = (snap && snap.optic) || {};
  const t = (snap && snap.temperatures) || {};
  const w = (snap && snap.wan) || null;
  const d = (snap && snap.device) || null;
  const v = (snap && snap.version) || null;
  const lim = limits || { rx_min_dbm: -25, rx_max_dbm: -8, soc_max_c: 82, optic_max_c: 60 };

  setText("rx", fmt(o.rx_power_dbm));
  setText("tx", fmt(o.tx_power_dbm));
  setText("link", o.link_status || "-");
  $("link").classList.toggle("is-bad-text", !!o.link_status && o.link_status.toLowerCase() !== "ok");
  const rxOut = ruler("rx-ruler", o.rx_power_dbm, -32, 0, lim.rx_min_dbm, lim.rx_max_dbm);
  const hint = $("rx-hint");
  hint.textContent = `Batas alert ${num.format(lim.rx_min_dbm)} sampai ${num.format(lim.rx_max_dbm)} dBm.` + (rxOut ? " Nilai sekarang di luar batas." : "");
  hint.classList.toggle("is-bad", rxOut);

  setText("soc", fmt(t.soc_c, num1));
  setText("optic", fmt(t.optic_c, num1));
  ruler("soc-ruler", t.soc_c, 20, 100, 20, lim.soc_max_c);
  ruler("optic-ruler", t.optic_c, 20, 80, 20, lim.optic_max_c);
  setText("wifi", t.wifi_c && t.wifi_c.length ? t.wifi_c.map((c) => num1.format(c) + " °C").join(" / ") : "-");

  const wanIP = w && w.ipv4 ? w.ipv4.trim() : "";
  const wanTag = w ? (WAN_TAG[w.ipv4_class] || (w.behind_cgnat ? "CGNAT" : "")) : "";
  setText("wan-status", w ? w.status || "-" : "-");
  setText("wan-ip", w ? (wanIP || "Tidak ada IPv4") : "-");
  const badge = $("wan-badge");
  badge.textContent = wanIP && wanTag ? wanTag : "";
  badge.hidden = !(wanIP && wanTag);
  badge.classList.toggle("is-public", Boolean(w && wanIP && w.ipv4_class === "public"));
  setText("wan-class", w ? WAN_CLASS[w.ipv4_class] || w.ipv4_class || "-" : "-");
  setText("wan-cgnat", w ? (w.behind_cgnat ? "Tidak, di balik CGNAT" : w.ipv4_class === "public" ? "Ya, IP publik" : "Tidak") : "-");

  setText("model", d ? d.model || "-" : "-");
  setText("firmware", v ? v.main_software || "-" : "-");
  setText("uptime", d ? duration(d.uptime_seconds) : "-");
  setText("poll-ms", !snap ? "-" : snap.duration_ms < 1000 ? `${snap.duration_ms} ms` : `${num.format(snap.duration_ms / 1000)} detik`);
  renderSpeed(st);
}

// Why there is no speed figure; keys are the API's throughput_unavailable values.
const SPEED_GAP = {
  first_sample: "Butuh dua poll berhasil berturut-turut. Angka muncul setelah poll berikutnya.",
  rebooted: "ONT baru reboot dan counter mulai dari nol. Angka muncul lagi setelah poll berikutnya.",
  counter_anomaly: "Counter ONT turun tidak wajar, jadi selisih ini dilewati.",
  clock: "Jam komputer collector bergeser, jadi selisih ini dilewati.",
  gap: "Jeda antar-poll terlalu panjang untuk dibilang kecepatan sekarang.",
  implausible: "Hasil hitung melebihi kapasitas link, jadi selisih ini dilewati.",
  no_sample: "Poll terakhir gagal atau tidak memuat counter trafik, jadi belum ada selisih untuk dihitung.",
};

// speed splits bits per second into a figure and its unit (decimal units, like ISP plans).
function speed(bps) {
  if (bps >= 1e6) return [num2.format(bps / 1e6), "Mbps"];
  if (bps >= 1e3) return [num1.format(bps / 1e3), "Kbps"];
  return [String(Math.round(bps)), "bps"];
}

function renderSpeed(st) {
  const ok = typeof st.throughput_rx_bps === "number" && typeof st.throughput_tx_bps === "number";
  const win = ok && st.throughput_window_sec > 0 ? Math.round(st.throughput_window_sec) : 0;
  setText("speed-window", win ? `(~${win} dtk)` : "(~60 dtk)");
  for (const [key, id] of [["throughput_rx_bps", "speed-rx"], ["throughput_tx_bps", "speed-tx"]]) {
    const [value, unit] = ok ? speed(st[key]) : ["—", ""];
    setText(id, value);
    setText(id + "-unit", unit);
  }
  const why = ok ? "" : SPEED_GAP[st.throughput_unavailable] || "Belum tersedia.";
  setText("speed-note", ok
    ? `Rata-rata dari selisih counter PON selama ${win} detik antara dua poll terakhir, bukan kecepatan per detik.`
    : why);
}

function renderTraffic(tr) {
  const m = tr.month;
  setText("traffic-month", monthLabel(m.month));
  const counted = m.updated_at !== undefined;
  $("usage").hidden = !counted;
  $("traffic-state").hidden = counted;
  if (!counted) {
    setText("traffic-state", "Belum ada trafik tercatat bulan ini. Poll berhasil pertama menjadi titik awal, lalu angka bertambah di poll berikutnya.");
  } else {
    setText("dl", bytes(m.rx_bytes));
    setText("ul", bytes(m.tx_bytes));
    setText("total", bytes(m.rx_bytes + m.tx_bytes));
  }
  const ev = $("traffic-events");
  const parts = [];
  if (m.resets) parts.push(`ONT reboot ${m.resets} kali`);
  if (m.wraps) parts.push(`counter 32-bit wrap ${m.wraps} kali`);
  ev.hidden = !counted;
  if (counted) {
    ev.textContent = `Dihitung dari counter PON ONT, zona waktu ${tr.time_zone}. ` +
      (parts.length ? `Bulan ini: ${parts.join(", ")}; semuanya sudah dikoreksi.` : "Tidak ada reboot atau wrap bulan ini.") +
      ` Terakhir diperbarui ${clock.format(new Date(m.updated_at))}.`;
  }

  const body = $("archive");
  body.replaceChildren();
  for (const a of tr.archive) {
    const row = document.createElement("tr");
    for (const text of [monthLabel(a.month), bytes(a.rx_bytes), bytes(a.tx_bytes), bytes(a.rx_bytes + a.tx_bytes), String(a.resets), String(a.wraps)]) {
      const td = document.createElement("td");
      td.textContent = text;
      row.append(td);
    }
    body.append(row);
  }
  $("archive-wrap").hidden = tr.archive.length === 0;
  $("archive-empty").hidden = tr.archive.length !== 0;
}

function el(name, attrs, text) {
  const e = document.createElementNS(SVG, name);
  for (const [k, v] of Object.entries(attrs)) e.setAttribute(k, v);
  if (text !== undefined) e.textContent = text;
  return e;
}

// chart draws one or more series as SVG lines, breaking the line where
// samples are missing for more than two buckets.
function chart(container, h, series, opts) {
  // Drawn at the container's pixel width so axis text stays 11px on phones.
  const W = Math.max(280, Math.round(container.clientWidth || 640));
  const H = W < 500 ? 170 : 200;
  const L = 44, R = 10, T = 10, B = 26;
  const from = new Date(h.from).getTime();
  const to = new Date(h.to).getTime();
  const vals = [];
  for (const s of series) for (const p of h.points) if (p[s.key] !== null) vals.push(p[s.key]);
  const svg = el("svg", { viewBox: `0 0 ${W} ${H}`, role: "img" });
  if (!vals.length) {
    container.replaceChildren();
    return false;
  }
  let lo = Math.min(...vals);
  let hi = Math.max(...vals);
  // A limit joins the scale only when the data comes near it; far-away
  // limits would flatten the line into a stripe.
  const near = (opts.limits || []).filter((l) => l >= lo - opts.near && l <= hi + opts.near);
  lo = Math.min(lo, ...near);
  hi = Math.max(hi, ...near);
  if (hi - lo < opts.minSpan) { const mid = (hi + lo) / 2; lo = mid - opts.minSpan / 2; hi = mid + opts.minSpan / 2; }
  const pad = (hi - lo) * 0.08;
  lo -= pad; hi += pad;
  const x = (t) => L + ((t - from) / (to - from)) * (W - L - R);
  const y = (v) => T + (1 - (v - lo) / (hi - lo)) * (H - T - B);

  for (const v of [lo + pad, (lo + hi) / 2, hi - pad]) {
    svg.append(el("line", { class: "grid-line", x1: L, x2: W - R, y1: y(v), y2: y(v) }));
    svg.append(el("text", { class: "axis", x: L - 6, y: y(v) + 4, "text-anchor": "end" }, num1.format(v)));
  }
  const tf = h.range === "7d" ? dayClock : shortClock;
  [[from, "start"], [(from + to) / 2, "middle"], [to, "end"]].forEach(([t, anchor]) => {
    svg.append(el("text", { class: "axis", x: x(t), y: H - 6, "text-anchor": anchor }, tf.format(new Date(t))));
  });
  for (const l of near) svg.append(el("line", { class: "limit", x1: L, x2: W - R, y1: y(l), y2: y(l) }));
  const gap = h.step_seconds * 1000 * 2.5;
  for (const s of series) {
    let d = "";
    let prev = null;
    for (const p of h.points) {
      const v = p[s.key];
      const t = new Date(p.t).getTime();
      if (v === null) { prev = null; continue; }
      d += (prev === null || t - prev > gap ? "M" : "L") + x(t).toFixed(1) + " " + y(v).toFixed(1) + " ";
      prev = t;
    }
    if (d) svg.append(el("path", { class: "line" + (s.dash ? " line-dash" : ""), d }));
  }
  const last = h.points[h.points.length - 1];
  svg.setAttribute("aria-label", opts.label + ": " + series.map((s) =>
    `${s.name} terakhir ${last[s.key] === null ? "tidak ada" : num1.format(last[s.key])}`).join(", ") +
    `, rentang ${num1.format(Math.min(...vals))} sampai ${num1.format(Math.max(...vals))}`);
  container.replaceChildren(svg);
  return true;
}

function renderHistory(h) {
  lastHistory = h;
  for (const fig of document.querySelectorAll(".chart")) fig.hidden = false; // measure real widths
  const lim = limits || { rx_min_dbm: -25, rx_max_dbm: -8, soc_max_c: 82 };
  const hasRx = chart($("chart-rx"), h, [{ key: "rx_power_dbm", name: "RxPower" }],
    { limits: [lim.rx_min_dbm, lim.rx_max_dbm], near: 3, minSpan: 4, label: "RxPower dBm" });
  const hasTemp = chart($("chart-temp"), h,
    [{ key: "soc_temp_c", name: "SoC" }, { key: "optic_temp_c", name: "modul optik", dash: true }],
    { limits: [lim.soc_max_c], near: 10, minSpan: 10, label: "Suhu °C" });
  setText("rx-caption", `RxPower (dBm). Batas alert ${num.format(lim.rx_min_dbm)} sampai ${num.format(lim.rx_max_dbm)} dBm, digambar sebagai garis merah saat nilai mendekatinya.`);
  setText("temp-limit", `Garis merah: batas alert SoC ${num.format(lim.soc_max_c)} °C, tampil saat suhu mendekatinya.`);
  const state = $("trend-state");
  state.hidden = hasRx || hasTemp;
  state.textContent = "Belum ada riwayat untuk rentang ini. Grafik terisi setelah beberapa poll berhasil.";
  for (const fig of document.querySelectorAll(".chart")) fig.hidden = !(hasRx || hasTemp);
}

function showError(err) {
  const box = $("state");
  box.className = "state is-bad";
  setText("state-title", "Dashboard tidak bisa menghubungi collector");
  setText("state-detail", `Data di halaman ini mungkin sudah lama. Mencoba lagi otomatis tiap 30 detik. (${err.message})`);
  $("retry").hidden = false;
  for (const panel of document.querySelectorAll("[data-live]")) panel.classList.add("is-stale");
}

async function refresh() {
  if (busy) return;
  busy = true;
  try {
    const [st, tr, h] = await Promise.all([getJSON("/api/status"), getJSON("/api/traffic"), getJSON(`/api/history?range=${range}`)]);
    limits = st.limits;
    renderState(st);
    renderSnapshot(st);
    renderTraffic(tr);
    renderHistory(h);
    dataAt = st.snapshot ? new Date(st.snapshot.collected_at) : null;
    setText("updated", dataAt ? clock.format(dataAt) : "belum ada poll berhasil");
    setText("updated-age", dataAt ? ago(dataAt) : "");
    $("data-clock").classList.toggle("is-old", Boolean(st.stale));
  } catch (err) {
    if (err.message !== "login required") showError(err);
  } finally {
    busy = false;
  }
}

async function loadRange(next) {
  range = next;
  for (const b of document.querySelectorAll("[data-range]")) b.setAttribute("aria-pressed", String(b.dataset.range === range));
  try {
    renderHistory(await getJSON(`/api/history?range=${range}`));
  } catch (err) {
    if (err.message !== "login required") showError(err);
  }
}

document.addEventListener("DOMContentLoaded", () => {
  for (const b of document.querySelectorAll("[data-range]")) b.addEventListener("click", () => loadRange(b.dataset.range));
  $("retry").addEventListener("click", refresh);
  document.addEventListener("visibilitychange", () => {
    if (document.hidden) { stopClock(); return; }
    startClock();
    refresh();
  });
  let resizeTimer = 0;
  window.addEventListener("resize", () => {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(() => { if (lastHistory) renderHistory(lastHistory); }, 150);
  });
  startClock();
  refresh();
  setInterval(() => { if (!document.hidden) refresh(); }, REFRESH_MS);
});
