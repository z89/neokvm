"use strict";

const TABS = ["overview", "video", "console", "both", "power", "keys", "drive"];
const FEATURES = [
  ["video", "Video"],
  ["serial", "Serial console"],
  ["power", "Power"],
  ["keyboard", "Keys and mouse"],
  ["drive", "Virtual drive"],
];

const $ = (id) => document.getElementById(id);
const parking = $("parking");
const videoBox = $("video-box");
const consoleBox = $("console-box");
const consoleState = $("console-state");

let current = "overview";

// ---- tabs and visibility ----

function pickTab(name) {
  current = TABS.includes(name) ? name : "overview";
  if (location.hash.slice(1) !== current) history.replaceState(null, "", "#" + current);
  apply();
}

// A hidden browser tab keeps its video, console and keys links for
// HIDDEN_GRACE_MS, so a short trip to another tab or window reconnects
// nothing. After that they close, to spare the server and the network, and
// open again when the tab shows.
const HIDDEN_GRACE_MS = 5 * 60 * 1000;
let away = false;
let awayTimer = null;
// Set when the page is being left. The browser reports "hidden" after
// pagehide, and nothing may open again from a page on its way out.
let gone = false;

function trackVisibility() {
  if (document.visibilityState === "visible") {
    clearTimeout(awayTimer);
    awayTimer = null;
    away = false;
  } else if (!away && !awayTimer) {
    awayTimer = setTimeout(() => { awayTimer = null; away = true; apply(); }, HIDDEN_GRACE_MS);
  }
}
trackVisibility();

function apply() {
  const visible = document.visibilityState === "visible";
  for (const btn of document.querySelectorAll("#tabs button")) {
    btn.classList.toggle("active", btn.dataset.tab === current);
  }
  for (const t of TABS) $("tab-" + t).classList.toggle("active", t === current);

  const panel = $("tab-" + current);
  const vslot = panel.querySelector('[data-slot="video"]');
  const cslot = panel.querySelector('[data-slot="console"]');
  (vslot || parking).appendChild(videoBox);
  (cslot || parking).appendChild(consoleBox);

  const live = !away && !gone;
  setVideo(live && !!vslot);
  setConsole(live && !!cslot);
  if (window.KeysTab) {
    KeysTab.setActive(live && current === "keys");
    // Hidden, the page lets go of control and keeps its socket.
    KeysTab.setPaused(!visible);
  }
}

for (const btn of document.querySelectorAll("#tabs button")) {
  btn.addEventListener("click", () => pickTab(btn.dataset.tab));
}
window.addEventListener("hashchange", () => pickTab(location.hash.slice(1)));
// The status stream stays open while the tab is hidden.
document.addEventListener("visibilitychange", () => { trackVisibility(); apply(); });
window.addEventListener("pagehide", () => { gone = true; apply(); });

// ---- video ----

// The stream itself (H.264 or MJPEG) is run by picture.js.
let videoOn = false;

function setVideo(on) {
  if (on === videoOn) return;
  videoOn = on;
  KVMStream.set(on);
  fpsApply();
}

function reloadVideo() {
  KVMStream.reload();
}

$("video-reload").addEventListener("click", reloadVideo);

// ---- metrics switch and frames per second ----
//
// The switch in the top bar turns every measurement off: the frame counter
// here and the delay figures of the Keys and mouse tab, which reads the
// same box. With it off the server counts nothing and the page samples
// nothing.

const metricsBox = $("metrics-on");
const fpsNote = $("fps-note");
const fpsVal = $("fps-val");
const FPS_MS = 1000;
let fpsTimer = null;
let fpsPrev = null;
let fpsDrawnPrev = null;
window.VideoFps = null;

try { metricsBox.checked = localStorage.getItem("neokvm.metrics") !== "off"; } catch (err) { /* no storage */ }

function fpsText(v) {
  if (!v) return "video \u2013 fps";
  let card = "";
  if (v.card !== null) card = "card " + Math.round(v.card) + " fps";
  if (v.width && v.height) card += (card ? ", " : "") + v.width + "x" + v.height;
  return "video " + (v.sent === null ? "\u2013" : String(Math.round(v.sent))) + " fps" + (card ? " (" + card + ")" : "");
}

// The pill shows the rounded figure and the full line as its tooltip. It
// gets no good or bad colour: the streamer skips identical pictures, so a
// low count on a still screen is normal.
function fpsShow(v, on) {
  fpsNote.hidden = !on;
  fpsNote.className = "pill lv-" + (v && v.sent !== null ? "plain" : "none");
  fpsNote.title = on ? fpsText(v) : "";
  fpsVal.textContent = v && v.sent !== null ? String(Math.round(v.sent)) : "\u2013";
}

// In H.264 mode the sent figure is the frames the video element really drew.
function fpsDrawn() {
  const n = KVMStream.mode() === "h264" ? KVMStream.frames() : null;
  if (n === null) { fpsDrawnPrev = null; return null; }
  const now = performance.now();
  const p = fpsDrawnPrev;
  fpsDrawnPrev = { n, t: now };
  return p && n >= p.n && now > p.t ? (n - p.n) * 1000 / (now - p.t) : null;
}

async function fpsPoll() {
  if (document.hidden) { fpsDrawnPrev = null; return; }
  const h264 = KVMStream.mode() === "h264";
  const drawn = fpsDrawn();
  let v = null;
  try {
    const r = await fetch("api/video/stats?id=" + KVMStream.id, { cache: "no-store" });
    const s = await r.json();
    let sent = null;
    if (h264) {
      sent = drawn;
    } else if (fpsPrev && fpsPrev.known && s.known && s.ms > fpsPrev.ms && s.frames >= fpsPrev.frames) {
      sent = (s.frames - fpsPrev.frames) * 1000 / (s.ms - fpsPrev.ms);
    }
    fpsPrev = s;
    const src = s.source || {};
    v = {
      sent,
      card: typeof src.captured_fps === "number" ? src.captured_fps : null,
      width: src.width || 0,
      height: src.height || 0,
    };
  } catch (err) {
    fpsPrev = null;
  }
  if (!fpsTimer) return;
  window.VideoFps = v;
  fpsShow(v, true);
}

function fpsApply() {
  const on = videoOn && metricsBox.checked;
  if (on === (fpsTimer !== null)) return;
  clearInterval(fpsTimer);
  fpsTimer = null;
  fpsPrev = null;
  fpsDrawnPrev = null;
  window.VideoFps = null;
  fpsShow(null, on);
  if (on) {
    fpsTimer = setInterval(fpsPoll, FPS_MS);
    fpsPoll();
  }
}

metricsBox.addEventListener("change", () => {
  try { localStorage.setItem("neokvm.metrics", metricsBox.checked ? "on" : "off"); } catch (err) { /* no storage */ }
  fpsApply();
});

// ---- video mode ----

const modeSel = $("video-mode");

function showMode(m) {
  if (m && m.size && m.fps) modeSel.value = m.size + "@" + m.fps;
}

fetch("api/video/mode", { cache: "no-store" }).then((r) => r.json()).then(showMode).catch(() => {});

modeSel.addEventListener("change", async () => {
  const [size, fps] = modeSel.value.split("@");
  const out = $("video-power");
  modeSel.disabled = true;
  out.textContent = "changing the video mode";
  try {
    const r = await fetch("api/video/mode", {
      method: "POST",
      cache: "no-store",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ size, fps: Number(fps) }),
    });
    const j = await r.json();
    out.textContent = j.ok ? "asked the card for " + j.size + " at " + j.fps + " fps" : "mode not changed: " + j.detail;
    showMode(j);
  } catch (err) {
    out.textContent = "mode not changed: " + err.message;
  } finally {
    modeSel.disabled = false;
  }
});

// The capture-port and replug keys of the status stream drive the tooltip
// of the restart button and the replug button (docs/events.md).
function showCapturePort() {
  const f = held["capture-port"];
  $("video-power-cycle").title = f ? "Capture card: " + f.detail : "Capture card socket unknown";
}

function showReplug() {
  const btn = $("video-replug");
  const f = held.replug;
  if (!cardBusy) btn.disabled = !(f && f.state === "ok");
  btn.title = f ? f.detail : "replug state unknown";
}

// One capture card action at a time: both buttons stay off while either runs.
let cardBusy = false;

$("video-replug").addEventListener("click", async () => {
  const btn = $("video-replug");
  const out = $("video-power");
  cardBusy = true;
  btn.disabled = true;
  $("video-power-cycle").disabled = true;
  out.textContent = "replugging the screen";
  try {
    const r = await fetch("api/video/replug", { method: "POST", cache: "no-store" });
    const text = await r.text();
    let m;
    try { m = JSON.parse(text); } catch (e) { m = { ok: false, detail: text.trim() || r.statusText }; }
    out.textContent = (m.ok ? "screen replug done: " : "screen replug failed: ") + m.detail;
  } catch (e) {
    out.textContent = "screen replug failed: server not reachable";
  } finally {
    cardBusy = false;
    $("video-power-cycle").disabled = false;
    showReplug();
  }
});

$("video-power-cycle").addEventListener("click", async () => {
  const btn = $("video-power-cycle");
  const out = $("video-power");
  cardBusy = true;
  btn.disabled = true;
  $("video-replug").disabled = true;
  out.textContent = "switching the capture card USB socket off and on";
  try {
    const r = await fetch("api/video/power-cycle", { method: "POST", cache: "no-store" });
    const text = await r.text();
    let m;
    try { m = JSON.parse(text); } catch (e) { m = { ok: false, detail: text.trim() || r.statusText }; }
    out.textContent = (m.ok ? "USB socket restart done: " : "USB socket restart failed: ") + m.detail;
  } catch (e) {
    out.textContent = "USB socket restart failed: server not reachable";
  } finally {
    cardBusy = false;
    btn.disabled = false;
    showCapturePort(); showReplug();
  }
});

// ---- console ----

let term = null;
let fitAddon = null;
let ws = null;
let armed = false;
// True while the earlier output that the server sends on joining is being
// drawn. Earlier output can hold questions to the terminal (such as "where
// is the cursor"). They were answered when they were first printed, so the
// answers the terminal makes while redrawing them must not reach the target.
let replaying = false;
let replayPending = 0;
let replayStateSeen = false;
let replayGen = 0;
const enc = new TextEncoder();

function replayStep() {
  if (replayStateSeen && replayPending === 0) replaying = false;
}

function ensureTerm() {
  if (term) return;
  term = new Terminal({
    cursorBlink: true,
    fontSize: 13,
    fontFamily: "monospace",
    scrollback: 5000,
    theme: { background: "#000000" },
  });
  fitAddon = new FitAddon.FitAddon();
  term.loadAddon(fitAddon);
  term.open($("term"));
  term.onData((d) => {
    // The server drops bytes from unarmed connections as well.
    if (replaying) return;
    if (armed && ws && ws.readyState === WebSocket.OPEN) ws.send(enc.encode(d));
  });
  new ResizeObserver(fitTerm).observe($("term"));
}

function fitTerm() {
  if (!term || consoleBox.parentElement === parking) return;
  try { fitAddon.fit(); } catch (e) { /* box not laid out yet */ }
}

function connect() {
  disconnect();
  ensureTerm();
  term.reset();
  armed = false;
  replaying = true;
  replayPending = 0;
  replayStateSeen = false;
  const gen = ++replayGen;
  consoleState.textContent = "connecting";
  const proto = location.protocol === "https:" ? "wss:" : "ws:";
  const sock = new WebSocket(proto + "//" + location.host + "/serial/ws");
  sock.binaryType = "arraybuffer";
  ws = sock;
  // Typing is always allowed: every connection asks the server to accept its keys.
  sock.onopen = () => { if (sock === ws) sock.send(JSON.stringify({ type: "arm" })); };
  sock.onmessage = (e) => {
    if (sock !== ws) return;
    if (typeof e.data === "string") {
      let m;
      try { m = JSON.parse(e.data); } catch (err) { return; }
      if (m.type === "state") {
        armed = !!m.armed;
        consoleState.textContent = m.device + ": " + m.port + (m.detail ? ", " + m.detail : "");
        // The server sends the earlier output first and a state message
        // after it, so the first state message marks the end of it.
        replayStateSeen = true;
        replayStep();
      }
    } else if (replaying) {
      replayPending++;
      term.write(new Uint8Array(e.data), () => {
        if (gen !== replayGen) return;
        replayPending--;
        replayStep();
      });
    } else {
      term.write(new Uint8Array(e.data));
    }
  };
  sock.onclose = () => {
    if (sock !== ws) return;
    ws = null;
    armed = false;
    consoleState.textContent = "disconnected, press Reconnect";
  };
}

function disconnect() {
  if (!ws) return;
  const sock = ws;
  ws = null;
  armed = false;
  sock.close();
}

let consoleOn = false;

function setConsole(on) {
  if (on) {
    ensureTerm();
    requestAnimationFrame(fitTerm);
  }
  if (on === consoleOn) return;
  consoleOn = on;
  if (on) {
    connect();
  } else {
    disconnect();
    consoleState.textContent = "";
  }
}

$("console-reconnect").addEventListener("click", () => { if (consoleOn) connect(); });

// ---- overview ----

// Status comes pushed from GET api/events (docs/events.md). Each message
// holds the keys that changed and is merged into held.
const held = {};
const rows = {};

(function buildRows() {
  const body = $("status").tBodies[0];
  body.replaceChildren();
  for (const [key, label] of FEATURES) {
    const tr = body.insertRow();
    tr.insertCell().textContent = label;
    const s = tr.insertCell();
    const d = tr.insertCell();
    rows[key] = { s, d };
    showRow(key);
  }
})();

function showRow(key) {
  const f = held[key] || { state: "unknown", detail: "" };
  rows[key].s.textContent = f.state;
  rows[key].s.className = "st-" + f.state;
  rows[key].d.textContent = f.detail;
}

function clock() {
  const d = new Date();
  return [d.getHours(), d.getMinutes(), d.getSeconds()].map((n) => String(n).padStart(2, "0")).join(":");
}

const VIDEO_UP_MS = 1200;
let lastVideo = null;

function onStatus(e) {
  let m;
  try { m = JSON.parse(e.data); } catch (err) { return; }
  if (!m || typeof m !== "object") return;
  for (const key of Object.keys(m)) {
    const f = m[key];
    if (!f || typeof f !== "object") continue;
    held[key] = { state: String(f.state), detail: String(f.detail) };
    if (rows[key]) showRow(key);
  }
  if ("capture-port" in m) showCapturePort();
  if ("replug" in m) showReplug();
  if (m.video) {
    const v = held.video;
    if (v.state !== "running") {
      $("video-state").textContent = "video " + v.state + ": " + v.detail;
    } else if (lastVideo && (lastVideo.state !== "running" || lastVideo.detail !== v.detail)) {
      // ustreamer was started again, so an MJPEG stream is dead. It needs
      // a moment before it answers.
      setTimeout(() => KVMStream.restarted(), VIDEO_UP_MS);
    }
    lastVideo = v;
  }
  $("status-note").textContent = "live, last change " + clock();
}

// The browser reconnects by itself after a lost connection. After an answer
// that is not 200 it gives up, so the page then opens a new stream itself.
let events = null;
let leaving = false;
function openEvents() {
  const es = new EventSource("api/events");
  events = es;
  es.addEventListener("open", () => { $("status-note").textContent = "live"; });
  es.addEventListener("message", onStatus);
  es.addEventListener("error", () => {
    $("status-note").textContent = "server not reachable, reconnecting";
    if (es.readyState !== EventSource.CLOSED || leaving) return;
    setTimeout(() => { if (!leaving && events === es) openEvents(); }, 1000);
  });
}
openEvents();
// A page left for another one ends its stream, so it does not hold one of
// the browser's few connections to the server. A page brought back from the
// back and forward cache starts again as a new page.
window.addEventListener("pagehide", () => { leaving = true; events.close(); });
window.addEventListener("pageshow", (e) => { if (e.persisted) location.reload(); });
showCapturePort();
showReplug();
pickTab(location.hash.slice(1));

// The build the server runs, to compare with what push-run.sh printed.
fetch("api/build").then((r) => r.json()).then((b) => {
  $("build-note").textContent = "server build " + b.build;
}).catch(() => {});
