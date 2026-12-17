// Keys and mouse tab. Talks to /keys/ws as described in docs/keys-web.md.
// app.js calls KeysTab.setActive(true) while this tab is shown, and
// KeysTab.setActive(false) when another tab of the page is picked or the
// browser tab has been hidden for a long time. KeysTab.setPaused(true) says
// the browser tab is hidden: the page lets go of control and keeps its
// socket, and takes control again on KeysTab.setPaused(false).
(function () {
  "use strict";

  const KM = window.KeysMap;
  const KS = window.KeysStats;
  const byId = (id) => document.getElementById(id);
  const frame = document.querySelector("#video-box .video-frame");
  const img = byId("video-img");

  // The element that shows the picture now, the image or the video. picture.js
  // provides it; without picture.js the image is used.
  function picEl() {
    const P = window.KVMPicture;
    return (P && P.el && P.el()) || img;
  }

  // The picture's own size in pixels, or null when there is no picture.
  function picSize() {
    const P = window.KVMPicture;
    if (P && P.size) return P.size();
    return img.naturalWidth > 0 ? { w: img.naturalWidth, h: img.naturalHeight } : null;
  }

  const HB_MS = 250;
  const REOPEN_MS = 2000;
  const TAKE_MS = 500;
  const QUIET_MS = 400; // no "no control" note this long after the tab shows again
  const STEP_MS = 50;
  const MAX_MSGS = 8;
  const TEXT_MAX = 4096;
  const STATS_MS = 5000;     // the delay figures cover this long
  const STATS_DRAW_MS = 500; // how often they are drawn
  const PIC_W = 320;         // the picture is compared at this size
  const PIC_H = 180;
  const PIC_LIMIT = 20;      // a colour step below this is noise, of 255
  const PIC_STILL_MS = 250;
  const PIC_MAX_MS = 1000;
  const MOTION_MS = 4;       // at most one motion message this often
  const RESULT_MS = 4000;    // no delivery answer this long: say so
  const SCREEN_MS = 1500;    // the screen is watched this long after delivery
  const kbLockAvailable = !!(navigator.keyboard && navigator.keyboard.lock);

  let active = false;
  let ws = null;
  let reopenTimer = null;
  let state = null;
  let control = false;
  let lostReason = "";
  let hbTimer = null;
  // Control is taken automatically while the tab is active. After another
  // page took it, this page waits for the person to click the picture, so
  // two open pages never take it from each other forever.
  let takenAway = false;
  let lastTakeAt = 0;
  let paused = false;
  let quietUntil = 0;
  let takeTimer = null;

  // Local input state. Cleared on blur, on leaving the tab and on losing control.
  let mods = 0;
  let pressed = [];
  let lastBtn = 0;
  let mouseMode = 1;
  let pendAbs = null;
  let pendRel = { dx: 0, dy: 0 };
  let pendWheel = { v: 0, h: 0 };
  let motionTimer = 0;
  let motionAt = -Infinity; // when the last motion message went out
  const wheel = new KM.WheelCollector();
  let textRunning = false;
  let shortcutTimer = null;
  let shortcutGen = 0;
  let consumerTimer = null;
  let lastGuarded = "";

  // ---- messages ----

  const msgs = byId("keys-msgs");

  function addMsg(text, kind) {
    const last = msgs.lastElementChild;
    if (last && last.dataset.text === text) {
      const n = Number(last.dataset.count || 1) + 1;
      last.dataset.count = n;
      last.textContent = text + " (" + n + " times)";
      return;
    }
    const line = document.createElement("div");
    line.className = kind || "info";
    line.dataset.text = text;
    line.textContent = text;
    msgs.appendChild(line);
    while (msgs.childElementCount > MAX_MSGS) msgs.firstElementChild.remove();
  }

  // ---- websocket ----

  function open() {
    clearTimeout(reopenTimer);
    reopenTimer = null;
    if (ws) return;
    const proto = location.protocol === "https:" ? "wss:" : "ws:";
    let sock;
    try {
      sock = new WebSocket(proto + "//" + location.host + "/keys/ws");
    } catch (e) {
      scheduleReopen();
      return;
    }
    ws = sock;
    renderState();
    sock.onopen = () => { if (sock === ws) renderState(); };
    sock.onmessage = (e) => {
      if (sock !== ws || typeof e.data !== "string") return;
      let m;
      try { m = JSON.parse(e.data); } catch (err) { return; }
      onMessage(m);
    };
    sock.onclose = () => {
      if (sock !== ws) return;
      ws = null;
      state = null;
      if (control) lostControl("");
      renderAll();
      scheduleReopen();
    };
  }

  function scheduleReopen() {
    if (!active || reopenTimer) return;
    reopenTimer = setTimeout(() => {
      reopenTimer = null;
      if (active) open();
    }, REOPEN_MS);
  }

  function closeSocket() {
    clearTimeout(reopenTimer);
    reopenTimer = null;
    if (!ws) return;
    const sock = ws;
    ws = null;
    state = null;
    sock.close();
  }

  function isOpen() {
    return !!ws && ws.readyState === WebSocket.OPEN;
  }

  function send(obj) {
    if (!isOpen()) return false;
    ws.send(JSON.stringify(obj));
    return true;
  }

  // Input reaches the server only from the page with control, and not while
  // a text job runs (the server would answer BUSY), except release.
  function sendInput(obj) {
    if (!control) return false;
    if (textRunning && obj.t !== "release") return false;
    return send(obj);
  }

  function onMessage(m) {
    if (m.t === "hb" || m.t === "stats") {
      onStats(m);
      return;
    }
    if (m.t === "state") {
      applyState(m);
    } else if (onResultMsg(m)) {
      // the result line of a shortcut or media key shows it
    } else if (m.t === "ok") {
      if (m.for === "text") {
        textRunning = false;
        byId("keys-text-out").textContent = "typed " + (m.n | 0) + " characters";
      } else if (m.for === "guarded") {
        addMsg("guarded action sent: " + (lastGuarded || "done"), "ok");
      } else if (m.for === "layout") {
        addMsg("USB layout changed, the board is coming back on the bus", "ok");
      } else if (m.for === "reconnect") {
        addMsg("USB reconnect done", "ok");
      }
    } else if (m.t === "err") {
      addMsg((m.for ? m.for + " " : "") + m.code + ": " + m.msg, "err");
      if (m.for === "text") {
        textRunning = false;
        let out = m.code + ": " + m.msg;
        if (m.code === "CHAR" && typeof m.at === "number") out += " (character " + (m.at + 1) + ")";
        byId("keys-text-out").textContent = out;
      } else if (m.for === "mode") {
        setMouseMode(state && typeof state.mode === "number" ? state.mode : 1);
      }
    }
    renderControl();
  }

  // ---- control ----

  function applyState(m) {
    const had = control;
    state = m;
    control = !!m.control;
    if (control && !had) gotControl();
    if (!control && had) lostControl(m.reason || "");
    if (!control && m.reason === "taken") takenAway = true;
    if (typeof m.mode === "number") setMouseMode(m.mode);
    if (!control && !takenAway) wantControl();
    renderAll();
  }

  // Sends take, at most once per TAKE_MS, while the tab is active and the
  // page has no control.
  function wantControl() {
    if (!active || paused || control || !isOpen() || takeTimer) return;
    const wait = lastTakeAt + TAKE_MS - Date.now();
    if (wait > 0) {
      takeTimer = setTimeout(() => {
        takeTimer = null;
        if (!control && !takenAway) wantControl();
      }, wait);
      return;
    }
    lastTakeAt = Date.now();
    send({ t: "take" });
  }

  // The person asks for control back after another page took it.
  function takeBack() {
    takenAway = false;
    clearTimeout(takeTimer);
    takeTimer = null;
    wantControl();
  }

  function gotControl() {
    lostReason = "";
    takenAway = false;
    clearInterval(hbTimer);
    hbTimer = setInterval(() => { if (control) sendHb(); }, HB_MS);
  }

  const REASONS = {
    drop: "you released control",
    taken: "another page took control",
    silent: "the server heard nothing from this page for 1 second",
    link: "the link to the keys board was lost",
  };

  function lostControl(reason) {
    control = false;
    clearInterval(hbTimer);
    hbTimer = null;
    textRunning = false;
    clearLocal();
    // A loss the page takes back by itself keeps pointer lock, full screen
    // and keyboard lock, so the person carries on once control returns.
    if ((reason === "taken" || reason === "drop") && document.pointerLockElement === frame) {
      document.exitPointerLock();
    }
    lostReason = REASONS[reason] || (reason ? reason : "the connection to the server closed");
  }

  // ---- local state and release ----

  function clearLocal() {
    mods = 0;
    pressed = [];
    lastBtn = 0;
    pendAbs = null;
    pendRel = { dx: 0, dy: 0 };
    pendWheel = { v: 0, h: 0 };
    clearTimeout(motionTimer);
    motionTimer = 0;
    wheel.reset();
    cancelShortcut();
    stopMedia();
  }

  // Sends release when anything is held. With nothing held it only clears
  // the local state, so a running text job is not stopped by a focus change.
  function releaseHeld() {
    const held = mods !== 0 || pressed.length > 0 || lastBtn !== 0 ||
      shortcutTimer !== null || consumerTimer !== null;
    clearLocal();
    if (held && control) send({ t: "release" });
  }

  function releaseAll() {
    clearLocal();
    if (control) send({ t: "release" });
  }

  // ---- keyboard ----

  // Windowed, keys go to the target while the picture has focus. Full
  // screen, every key does, whatever element has focus.
  function fullScreen() {
    return document.fullscreenElement === frame;
  }

  function capturing(e) {
    return active && control && (e.target === frame || fullScreen());
  }

  function sameKeys(a, b) {
    return a.length === b.length && a.every((v, i) => v === b[i]);
  }

  function keyChange(code, down) {
    let nm = mods;
    const nk = pressed.slice();
    const bit = KM.MODS[code];
    if (bit !== undefined) {
      nm = down ? nm | bit : nm & ~bit;
    } else {
      const u = KM.CODES[code];
      if (u === undefined) return;
      const i = nk.indexOf(u);
      if (down) {
        // At most six keys. Further presses wait until one is released.
        if (i >= 0 || nk.length >= 6) return;
        nk.push(u);
      } else {
        if (i < 0) return;
        nk.splice(i, 1);
      }
    }
    if (nm === mods && sameKeys(nk, pressed)) return;
    if (down) {
      const why = KM.blockedReason(nm, nk);
      if (why) { addMsg(why, "err"); return; }
    }
    mods = nm;
    pressed = nk;
    if (sendInput({ t: "kbd", mods, keys: pressed.slice() }) && down && keyAt) noteInput("kbd", keyAt);
  }

  document.addEventListener("keydown", (e) => {
    if (active && !control && takenAway && (e.target === frame || fullScreen())) takeBack();
    if (!capturing(e)) return;
    e.preventDefault();
    e.stopPropagation();
    if (e.repeat || textRunning || shortcutTimer) return;
    keyAt = e.timeStamp;
    keyChange(e.code, true);
    keyAt = 0;
  }, true);

  document.addEventListener("keyup", (e) => {
    if (!capturing(e)) return;
    e.preventDefault();
    e.stopPropagation();
    if (textRunning) return;
    keyChange(e.code, false);
  }, true);

  frame.addEventListener("focus", renderHint);
  frame.addEventListener("blur", () => {
    if (active && fullScreen()) {
      // Full screen the picture keeps the focus.
      setTimeout(() => { if (active && fullScreen()) frame.focus({ preventScroll: true }); }, 0);
    } else if (active) {
      releaseHeld();
    }
    renderHint();
  });
  window.addEventListener("blur", () => { if (active) releaseHeld(); });
  window.addEventListener("pagehide", () => { if (active) setActive(false); });

  // ---- mouse ----

  // Motion goes out at once when MOTION_MS have passed since the last
  // motion message, else when they are over, so the screen refresh never
  // holds it back.
  function schedule() {
    if (motionTimer) return;
    const wait = motionAt + MOTION_MS - performance.now();
    if (wait <= 0) flushMotion();
    else motionTimer = setTimeout(flushMotion, wait);
  }

  // Sends the motion collected so far. Also called before every button
  // change so a click lands where the pointer is.
  function flushMotion() {
    clearTimeout(motionTimer);
    motionTimer = 0;
    let moved = false;
    if (pendAbs) {
      moved = sendInput({ t: "abs", x: pendAbs.x, y: pendAbs.y });
      pendAbs = null;
    }
    if (pendRel.dx || pendRel.dy) {
      const dx = Math.max(-32768, Math.min(32767, Math.round(pendRel.dx)));
      const dy = Math.max(-32768, Math.min(32767, Math.round(pendRel.dy)));
      pendRel = { dx: 0, dy: 0 };
      moved = sendInput({ t: "rel", dx, dy }) || moved;
    }
    if (moved && moveAt) noteInput("mouse", moveAt);
    moveAt = 0;
    if (pendWheel.v || pendWheel.h) {
      const v = KM.clampStep(pendWheel.v);
      const h = KM.clampStep(pendWheel.h);
      pendWheel = { v: 0, h: 0 };
      moved = sendInput({ t: "wheel", v, h }) || moved;
    }
    if (moved) motionAt = performance.now();
  }

  function setButtons(b) {
    if (b === lastBtn) return;
    flushMotion();
    lastBtn = b;
    sendInput({ t: "btn", b });
  }

  function onPointer(e) {
    if (!active) return;
    if (e.type === "pointerdown") frame.focus({ preventScroll: true });
    if (!control) {
      if (e.type === "pointerdown" && takenAway) takeBack();
      return;
    }
    e.preventDefault();
    if (textRunning) return;
    const b = e.type === "pointercancel" ? 0 : (e.buttons & 31);

    if (mouseMode === 0) {
      if (document.pointerLockElement !== frame) {
        if (e.type === "pointerdown") requestLock();
        return;
      }
      if (e.type === moveType) {
        pendRel.dx += e.movementX || 0;
        pendRel.dy += e.movementY || 0;
        if (!moveAt) moveAt = e.timeStamp;
        schedule();
      }
      setButtons(b);
      return;
    }

    if (e.type === "pointerdown") {
      try { frame.setPointerCapture(e.pointerId); } catch (err) { /* pointer already gone */ }
    }
    // With raw updates, pointermove only carries button changes.
    if (e.type === "pointermove" && moveType !== "pointermove") {
      setButtons(b);
      return;
    }
    const r = picEl().getBoundingClientRect();
    const sz = picSize();
    const p = KM.mapToAbs(e.clientX, e.clientY, r, sz ? sz.w : 0, sz ? sz.h : 0);
    // Hovering over the bars beside the picture moves nothing. While a
    // button is held the position is clamped to the picture's edge.
    if (r.width > 0 && r.height > 0 && (p.inside || b !== 0 || lastBtn !== 0)) {
      pendAbs = { x: p.x, y: p.y };
      if (!moveAt) moveAt = e.timeStamp;
      schedule();
    }
    setButtons(b);
  }

  // pointerrawupdate is not tied to the screen refresh. Browsers without it
  // (and pages without a secure context) use pointermove.
  const moveType = "onpointerrawupdate" in window ? "pointerrawupdate" : "pointermove";
  for (const type of new Set(["pointerdown", "pointermove", moveType, "pointerup", "pointercancel"])) {
    frame.addEventListener(type, onPointer);
  }

  // Back and forward buttons would move the browser through its history.
  for (const type of ["mousedown", "mouseup", "auxclick"]) {
    frame.addEventListener(type, (e) => { if (active && control) e.preventDefault(); });
  }
  frame.addEventListener("contextmenu", (e) => { if (active) e.preventDefault(); });
  frame.addEventListener("dragstart", (e) => { if (active) e.preventDefault(); });

  frame.addEventListener("wheel", (e) => {
    if (!active || !control) return;
    e.preventDefault();
    if (textRunning) return;
    if (mouseMode === 0 && document.pointerLockElement !== frame) return;
    const s = wheel.add(e.deltaX, e.deltaY, e.deltaMode);
    if (s.v || s.h) {
      pendWheel.v += s.v;
      pendWheel.h += s.h;
      schedule();
    }
  }, { passive: false });

  function requestLock() {
    try {
      const p = frame.requestPointerLock();
      if (p && p.catch) p.catch((err) => addMsg("pointer lock refused: " + err.message, "err"));
    } catch (err) {
      addMsg("pointer lock refused: " + err.message, "err");
    }
  }

  let wasLocked = false;
  document.addEventListener("pointerlockchange", () => {
    const locked = document.pointerLockElement === frame;
    if (wasLocked && !locked) {
      pendRel = { dx: 0, dy: 0 };
      pendWheel = { v: 0, h: 0 };
      wheel.reset();
      lastBtn = 0;
      sendInput({ t: "btn", b: 0 });
    }
    wasLocked = locked;
    renderHint();
  });

  // ---- mouse mode ----

  const modeSel = byId("keys-mode");

  function setMouseMode(m) {
    m = m === 0 ? 0 : 1;
    modeSel.value = String(m);
    if (m === mouseMode) return;
    flushMotion();
    mouseMode = m;
    pendAbs = null;
    pendRel = { dx: 0, dy: 0 };
    wheel.reset();
    if (m === 1 && document.pointerLockElement === frame) document.exitPointerLock();
    renderHint();
  }

  modeSel.addEventListener("change", () => {
    const m = Number(modeSel.value);
    if (!control) { modeSel.value = String(mouseMode); return; }
    setMouseMode(m);
    sendInput({ t: "mode", m });
  });

  // ---- full screen ----

  byId("keys-fullscreen").addEventListener("click", () => {
    if (document.fullscreenElement) {
      document.exitFullscreen().catch(() => {});
      return;
    }
    // Keyboard lock first, so Alt + Tab, Super and Control + W reach the page
    // while the picture is full screen.
    if (kbLockAvailable) {
      navigator.keyboard.lock().catch((err) => addMsg("keyboard lock refused: " + err.message, "err"));
    }
    frame.requestFullscreen()
      .then(() => frame.focus({ preventScroll: true }))
      .catch((err) => {
        if (kbLockAvailable) navigator.keyboard.unlock();
        addMsg("full screen refused: " + err.message, "err");
      });
  });

  document.addEventListener("fullscreenchange", () => {
    if (!document.fullscreenElement && kbLockAvailable) navigator.keyboard.unlock();
    if (active && fullScreen() && !control) takeBack();
    renderAll();
  });

  // ---- results ----
  //
  // A clicked or typed shortcut and a media key get one message line that
  // follows them through three stages: sent, then delivered to the target's
  // USB port or not (section 8 of docs/keys-web.md), then what the screen
  // did. A USB keyboard hears nothing back from the target's operating
  // system, so the screen is the only sign of an effect.

  const results = new Map(); // id to result, while one is open
  let resultN = 0;
  let shortcutRes = null; // the shortcut whose keys are still being sent
  let mediaRes = null;    // the media key that is still held

  function startResult(label) {
    resultN = (resultN % 1073741824) + 1;
    const line = document.createElement("div");
    msgs.appendChild(line);
    while (msgs.childElementCount > MAX_MSGS) msgs.firstElementChild.remove();
    const now = performance.now();
    const r = {
      id: resultN, label, line, sent: 0, acks: 0, waiting: 0, allSent: false, done: false,
      at: now, deliveredAt: 0, frames: 0, change: null, timer: 0,
      // A picture that changed just before says nothing about this input.
      moving: picLastChange !== null && now - picLastChange < PIC_STILL_MS,
    };
    setResult(r, "sending", "info");
    results.set(r.id, r);
    r.timer = setTimeout(() => fail(r, "no answer from the server, delivery unknown"), RESULT_MS);
    ensurePicLoop();
    return r;
  }

  function setResult(r, text, kind) {
    r.line.className = kind;
    r.line.textContent = r.label + ": " + text;
  }

  function endResult(r, text, kind) {
    if (r.done) return;
    r.done = true;
    clearTimeout(r.timer);
    results.delete(r.id);
    setResult(r, text, kind);
  }

  function fail(r, why) {
    endResult(r, "not delivered, " + why, "err");
  }

  // Why input cannot be sent from this page now, or null.
  function localReason() {
    if (!isOpen()) return "keys service not connected";
    if (!control) return noControlText();
    if (textRunning) return "text is being typed, press Stop first";
    return null;
  }

  function sendTracked(r, obj) {
    if (r.done) return false;
    obj.id = r.id;
    if (!sendInput(obj)) {
      fail(r, localReason() || "could not be sent");
      return false;
    }
    r.sent++;
    return true;
  }

  // Every message of r was sent and answered: delivered, or the target left
  // events in the board's queue.
  function checkResult(r) {
    if (r.done || !r.allSent || r.acks < r.sent) return;
    if (r.waiting > 0) {
      endResult(r, "the board took it, but the target's USB port did not collect " + r.waiting +
        (r.waiting === 1 ? " event" : " events") + " within 1s", "err");
      return;
    }
    r.deliveredAt = performance.now();
    clearTimeout(r.timer);
    if (r.change !== null) { screenResult(r); return; }
    setResult(r, "delivered to the target's USB port, checking the screen", "ok");
    r.timer = setTimeout(() => screenResult(r), SCREEN_MS);
  }

  function screenResult(r) {
    let s;
    let kind = "ok";
    if (r.moving) s = "screen not checked, the picture was changing already";
    else if (r.change !== null) s = "screen changed after " + Math.round(r.change) + " ms";
    else if (r.frames === 0) s = "screen not checked";
    else { s = "no change on the screen within 1.5s, the target may have ignored it"; kind = "info"; }
    endResult(r, "delivered to the target's USB port, " + s, kind);
  }

  // Server words for a refusal.
  function errReason(m) {
    const s = state || {};
    switch (m.code) {
      case "NO_CONTROL": return "this page does not have control";
      case "NO_LINK": return s.bridge === false ? "bridge down" : "board link down";
      case "NOT_READY": return s.suspended ? "target suspended" : "target USB not set up";
      case "BUSY":
        if (/waiting/.test(m.msg || "")) return "queue full";
        if (/text/i.test(m.msg || "")) return "text is being typed";
        return "board busy";
      case "BLOCKED": return "refused by a guard. " + (m.msg || "");
      case "STOPPED": return "stopped, control ended";
    }
    return (m.code || "error") + ": " + (m.msg || "");
  }

  // An answer that carries an id. Returns true when it belonged to a result.
  function onResultMsg(m) {
    if (typeof m.id !== "number" || (m.for !== "kbd" && m.for !== "consumer")) return false;
    const r = results.get(m.id);
    if (!r) return true;
    if (m.t === "err") { fail(r, errReason(m)); return true; }
    r.acks++;
    if ((m.queued | 0) > r.waiting) r.waiting = m.queued | 0;
    checkResult(r);
    return true;
  }

  // One compared frame of the picture at time now.
  function resultFrame(now, changed) {
    for (const r of results.values()) {
      if (now <= r.at) continue;
      r.frames++;
      if (changed && r.change === null) {
        r.change = now - r.at;
        if (r.deliveredAt) screenResult(r);
      }
    }
  }

  // ---- shortcuts ----

  // Ready-made shortcuts: [group, hint, container id, [[name, shortcut]]].
  const SHORTCUT_GROUPS = [
    ["General", "any system", "keys-sc-general", [
      ["Switch window", "alt+tab"], ["Close window", "alt+f4"], ["Close tab", "ctrl+w"], ["New tab", "ctrl+t"],
      ["Copy", "ctrl+c"], ["Paste", "ctrl+v"], ["Cut", "ctrl+x"], ["Undo", "ctrl+z"],
      ["Select all", "ctrl+a"], ["Find", "ctrl+f"], ["Full screen", "f11"], ["Screenshot", "printscreen"],
      ["Escape", "esc"], ["Super", "super"],
    ]],
    ["Windows", "", "keys-sc-windows", [
      ["Start menu", "super"], ["Task Manager", "ctrl+shift+esc"], ["Lock", "super+l"], ["Show desktop", "super+d"],
      ["File Explorer", "super+e"], ["Run", "super+r"], ["Settings", "super+i"], ["Snip an area", "super+shift+s"],
      ["Task view", "super+tab"], ["Switch input language", "super+space"],
    ]],
    ["Linux desktops", "", "keys-sc-linux", [
      ["Overview", "super"], ["Terminal", "ctrl+alt+t"], ["Lock", "super+l"], ["Run command", "alt+f2"],
      ["Workspace right", "ctrl+alt+right"], ["Workspace left", "ctrl+alt+left"], ["Workspace up", "super+pageup"],
      ["Workspace down", "super+pagedown"], ["App menu", "alt+f1"], ["Area screenshot", "shift+printscreen"],
    ]],
    ["macOS", "Super is Command", "keys-sc-macos", [
      ["Switch app", "super+tab"], ["Spotlight", "super+space"], ["Quit app", "super+q"], ["Close window", "super+w"],
      ["Copy", "super+c"], ["Paste", "super+v"], ["Cut", "super+x"], ["Undo", "super+z"],
      ["Select all", "super+a"], ["Find", "super+f"], ["Force quit", "super+alt+esc"], ["Lock screen", "ctrl+super+q"],
      ["Screenshot", "super+shift+3"], ["Area screenshot", "super+shift+4"], ["Mission Control", "ctrl+up"],
      ["Full screen", "ctrl+super+f"],
    ]],
  ];

  // Words of a parsed shortcut, "Control + Alt + F2".
  function shortcutName(p) {
    return KM.describe(p.mods.reduce((a, b) => a | b, 0), p.keys);
  }

  function cancelShortcut() {
    shortcutGen++;
    clearTimeout(shortcutTimer);
    shortcutTimer = null;
    if (shortcutRes) fail(shortcutRes, "stopped before every key was sent");
    shortcutRes = null;
  }

  // Every shortcut goes through here, clicked, built or typed, so the
  // guarded combinations are refused the same way for all of them.
  function runShortcut(text) {
    const p = KM.parseShortcut(text);
    if (!p.ok) { addMsg(p.error, "err"); return false; }
    const steps = KM.shortcutSteps(p);
    const r = startResult(shortcutName(p));
    for (const s of steps) {
      const why = KM.blockedReason(s.mods, s.keys);
      if (why) { fail(r, "refused by a guard. " + why); return false; }
    }
    const why = localReason();
    if (why) { fail(r, why); return false; }
    cancelShortcut();
    mods = 0;
    pressed = [];
    const gen = shortcutGen;
    shortcutRes = r;
    let i = 0;
    const step = () => {
      shortcutTimer = null;
      if (gen !== shortcutGen) return;
      const s = steps[i++];
      if (!sendTracked(r, { t: "kbd", mods: s.mods, keys: s.keys })) { shortcutRes = null; return; }
      if (i < steps.length) { shortcutTimer = setTimeout(step, STEP_MS); return; }
      shortcutRes = null;
      r.allSent = true;
      checkResult(r);
    };
    step();
    return true;
  }

  function shortcutButton(box, label, spec, title) {
    const b = document.createElement("button");
    b.textContent = label;
    b.title = title || shortcutName(KM.parseShortcut(spec));
    b.dataset.needsControl = "";
    b.addEventListener("click", () => runShortcut(spec));
    box.appendChild(b);
    return b;
  }

  function group(name, hint, id, cls, open) {
    const d = document.createElement("details");
    d.className = "sub";
    d.open = !!open;
    const sum = document.createElement("summary");
    sum.textContent = name;
    if (hint) {
      const h = document.createElement("span");
      h.className = "side-hint";
      h.textContent = hint;
      sum.appendChild(h);
    }
    const box = document.createElement("div");
    box.id = id;
    box.className = "keys-buttons" + (cls ? " " + cls : "");
    d.append(sum, box);
    byId("keys-shortcut-groups").appendChild(d);
    return box;
  }

  SHORTCUT_GROUPS.forEach(([name, hint, id, list], n) => {
    const box = group(name, hint, id, "", n === 0);
    for (const [label, spec] of list) shortcutButton(box, label, spec);
  });
  // Console switching: one short button each under a shared label.
  const fnBox = group("Console switching", "Control + Alt + F1 to F12", "keys-sc-console", "six");
  for (let i = 1; i <= 12; i++) shortcutButton(fnBox, "F" + i, "ctrl+alt+f" + i, "Control + Alt + F" + i);

  // The combination builder: toggle modifiers, then one click on a key sends
  // them together and clears the toggles.
  const BUILD_MODS = [["Control", "ctrl"], ["Alt", "alt"], ["Shift", "shift"], ["Super", "super"]];
  const buildMods = [];
  for (const [label, word] of BUILD_MODS) {
    const b = document.createElement("button");
    b.textContent = label;
    b.className = "toggle";
    b.setAttribute("aria-pressed", "false");
    b.addEventListener("click", () => {
      b.setAttribute("aria-pressed", String(b.getAttribute("aria-pressed") !== "true"));
    });
    byId("keys-build-mods").appendChild(b);
    buildMods.push([b, word]);
  }

  function buildKey(word) {
    const words = buildMods.filter(([b]) => b.getAttribute("aria-pressed") === "true").map(([, w]) => w);
    for (const [b] of buildMods) b.setAttribute("aria-pressed", "false");
    runShortcut(words.concat(word).join("+"));
  }

  const BUILD_NAMED = [
    ["Escape", "esc"], ["Tab", "tab"], ["Enter", "enter"], ["Space", "space"],
    ["Backspace", "backspace"], ["Delete", "delete"], ["Insert", "insert"], ["Print Screen", "printscreen"],
    ["Home", "home"], ["End", "end"], ["Page Up", "pageup"], ["Page Down", "pagedown"],
    ["Left", "left"], ["Up", "up"], ["Down", "down"], ["Right", "right"],
  ];
  const buildKeys = [];
  for (let i = 1; i <= 12; i++) buildKeys.push(["keys-build-fn", "F" + i, "f" + i]);
  for (const [label, word] of BUILD_NAMED) buildKeys.push(["keys-build-named", label, word]);
  for (const c of "abcdefghijklmnopqrstuvwxyz0123456789") buildKeys.push(["keys-build-chars", c.toUpperCase(), c]);
  for (const [box, label, word] of buildKeys) {
    const b = document.createElement("button");
    b.textContent = label;
    b.title = label;
    b.dataset.needsControl = "";
    b.addEventListener("click", () => buildKey(word));
    byId(box).appendChild(b);
  }

  const shortcutText = byId("keys-shortcut-text");
  byId("keys-shortcut-send").addEventListener("click", () => runShortcut(shortcutText.value));
  shortcutText.addEventListener("keydown", (e) => {
    if (e.key === "Enter") { e.preventDefault(); runShortcut(shortcutText.value); }
  });

  // ---- media keys ----

  const MEDIA = [
    ["Volume up", 0xe9],
    ["Volume down", 0xea],
    ["Mute", 0xe2],
    ["Play or pause", 0xcd],
    ["Next", 0xb5],
    ["Previous", 0xb6],
  ];

  function stopMedia() {
    clearTimeout(consumerTimer);
    consumerTimer = null;
    if (mediaRes) fail(mediaRes, "stopped before the key was let go");
    mediaRes = null;
  }

  const mediaBox = byId("keys-media");
  for (const [label, u] of MEDIA) {
    const b = document.createElement("button");
    b.textContent = label;
    b.dataset.needsControl = "";
    b.addEventListener("click", () => {
      stopMedia();
      const r = startResult(label);
      const why = localReason();
      if (why) { fail(r, why); return; }
      if (!sendTracked(r, { t: "consumer", u })) return;
      mediaRes = r;
      consumerTimer = setTimeout(() => {
        consumerTimer = null;
        mediaRes = null;
        if (!sendTracked(r, { t: "consumer", u: 0 })) return;
        r.allSent = true;
        checkResult(r);
      }, STEP_MS);
    });
    mediaBox.appendChild(b);
  }

  // ---- typed paste ----

  byId("keys-text-type").addEventListener("click", () => {
    const s = byId("keys-text").value;
    const n = Array.from(s).length;
    const out = byId("keys-text-out");
    if (n === 0) { out.textContent = "nothing to type"; return; }
    if (n > TEXT_MAX) { out.textContent = "at most " + TEXT_MAX + " characters, this text has " + n; return; }
    if (textRunning) { out.textContent = "already typing, press Stop first"; return; }
    if (sendInput({ t: "text", s, slow: byId("keys-text-slow").checked })) {
      textRunning = true;
      out.textContent = "typing " + n + " characters";
      renderControl();
    }
  });

  byId("keys-text-stop").addEventListener("click", () => {
    releaseAll();
  });

  // ---- guarded actions ----

  const GUARDED = [
    { action: 1, name: "Control + Alt + Delete", word: "RESTART",
      warn: "Can open the security screen, sign the user out or restart the computer at once." },
    { action: 2, name: "USB wake", word: "USBWAKE",
      warn: "Wakes a sleeping computer through the USB bus." },
    { action: 3, name: "System power key", word: "POWER",
      warn: "Can shut the computer down or put it to sleep, losing unsaved work." },
    { action: 4, name: "System sleep key", word: "SLEEP",
      warn: "Puts the computer to sleep. Running jobs stop until it wakes." },
    { action: 5, name: "System wake key", word: "WAKE",
      warn: "Wakes the computer from sleep." },
    { action: 6, name: "SysRq", word: "SYSRQ", sysrq: true,
      warn: "On linux SysRq + B restarts and SysRq + O powers off at once, without saving anything." },
  ];

  const guardedBox = byId("keys-guarded");
  const guardedRows = [];

  for (const g of GUARDED) {
    const row = document.createElement("div");
    row.className = "guarded-row";

    const name = document.createElement("div");
    name.className = "guarded-name";
    name.textContent = g.name;
    const warn = document.createElement("div");
    warn.className = "guarded-warn";
    warn.textContent = g.warn;

    const line = document.createElement("div");
    line.className = "keys-row";

    let keySel = null;
    if (g.sysrq) {
      keySel = document.createElement("select");
      keySel.title = "SysRq key";
      const none = document.createElement("option");
      none.value = "";
      none.textContent = "choose a key";
      keySel.appendChild(none);
      for (let u = 0x04; u <= 0x27; u++) {
        const o = document.createElement("option");
        o.value = String(u);
        o.textContent = "SysRq + " + KM.usageName(u);
        keySel.appendChild(o);
      }
      line.appendChild(keySel);
    }

    const input = document.createElement("input");
    input.type = "text";
    input.className = "guarded-word";
    input.autocomplete = "off";
    input.setAttribute("autocomplete", "off");
    input.setAttribute("autocorrect", "off");
    input.setAttribute("autocapitalize", "off");
    input.spellcheck = false;
    input.value = "";
    input.placeholder = "type " + g.word;
    input.setAttribute("aria-label", "Type " + g.word + " to enable " + g.name);

    const btn = document.createElement("button");
    btn.textContent = "Send";

    const update = () => {
      btn.disabled = !control || input.value !== g.word || (keySel !== null && keySel.value === "");
    };
    input.addEventListener("input", update);
    if (keySel) keySel.addEventListener("change", update);
    btn.addEventListener("click", () => {
      if (input.value !== g.word) return;
      if (keySel && keySel.value === "") return;
      const arg = keySel ? Number(keySel.value) : 0;
      const sent = sendInput({ t: "guarded", action: g.action, arg, word: input.value });
      input.value = "";
      update();
      if (sent) {
        lastGuarded = keySel ? "SysRq + " + KM.usageName(arg) : g.name;
        addMsg("sending " + lastGuarded, "info");
      }
    });

    line.append(input, btn);
    row.append(name, warn, line);
    guardedBox.appendChild(row);
    guardedRows.push({ input, update });
  }

  function clearGuarded() {
    for (const r of guardedRows) { r.input.value = ""; r.update(); }
  }

  // ---- side sections ----
  //
  // Every section starts closed. The ones the user opened are remembered.

  const SIDE_KEY = "neokvm.side.open";
  const sides = Array.from(document.querySelectorAll(".keys-side details.side"));
  try {
    const open = JSON.parse(localStorage.getItem(SIDE_KEY) || "[]");
    for (const d of sides) d.open = Array.isArray(open) && open.includes(d.id);
  } catch (err) { /* no storage */ }
  for (const d of sides) {
    d.addEventListener("toggle", () => {
      try { localStorage.setItem(SIDE_KEY, JSON.stringify(sides.filter((x) => x.open).map((x) => x.id))); } catch (err) { /* no storage */ }
    });
  }

  // ---- USB ----

  byId("keys-layout-apply").addEventListener("click", () => {
    const l = Number(byId("keys-layout").value);
    const name = l === 1 ? "simple" : "full";
    if (!confirm("Switch the keys board to the " + name + " USB layout? The board leaves the USB bus for 1 second, so the target sees its keyboard and mouse unplugged and plugged back in.")) return;
    sendInput({ t: "layout", l });
  });

  byId("keys-reconnect").addEventListener("click", () => {
    if (!confirm("Reconnect the keys board USB? The board leaves the USB bus for 1 second, so the target sees its keyboard and mouse unplugged and plugged back in.")) return;
    sendInput({ t: "reconnect" });
  });

  // ---- drawing ----

  function renderAll() {
    renderState();
    renderControl();
    renderHint();
  }

  function chip(box, text, lv, title) {
    const s = document.createElement("span");
    s.className = "chip" + (lv ? " lv-" + lv : "");
    s.textContent = text;
    if (title) s.title = title;
    box.appendChild(s);
  }

  const yesNo = (v) => (v ? "yes" : "no");
  const onOff = (v) => (v ? "on" : "off");

  // The status chips show one thing when all is well ("link ready") and
  // only what needs attention otherwise: the first broken stage of the
  // chain, a filling queue, other pages, the simple layout. The full list
  // is the tooltip of the link chip.
  function renderState() {
    const box = byId("keys-state");
    box.replaceChildren();
    if (!isOpen() || !state) {
      chip(box, ws ? "keys service connecting" : "keys service not connected, trying again", "bad");
    } else {
      const s = state;
      const all = "bridge " + (s.bridge ? "up" : "down") + ", board link " + (s.link ? "up" : "down") +
        ", set up by the target " + yesNo(s.configured) + ", target suspended " + yesNo(s.suspended) +
        ", firmware " + (s.fw ? String(s.fw) : "unknown");
      if (!s.bridge) chip(box, "bridge down", "bad", all);
      else if (!s.link) chip(box, "board link down", "bad", all);
      else if (!s.configured) chip(box, "target USB not set up", "bad", "The target has not set up the keyboard and mouse: lead unplugged, or target off. " + all);
      else if (s.suspended) chip(box, "target suspended", "ok", all);
      else chip(box, "link ready", "good", all);
      const lights = document.createElement("span");
      lights.className = "lights";
      lights.title = "Lock lights as the target sets them";
      for (const [name, on] of [["Num", s.num], ["Caps", s.caps], ["Scroll", s.scroll]]) {
        const l = document.createElement("span");
        l.className = "light" + (on ? " on" : "");
        l.textContent = name;
        l.dataset.on = onOff(on);
        lights.appendChild(l);
      }
      box.appendChild(lights);
      if ((s.queued | 0) > 0) chip(box, "queued " + (s.queued | 0), "ok", "Inputs waiting in the board's queue");
      if (s.busy) chip(box, "board busy", "ok");
      if ((s.others | 0) > 0) chip(box, "other pages " + (s.others | 0), "", "Other pages that have this tab open");
      if (s.simple) chip(box, "layout simple", "", "The simple USB layout is in use. Change it under USB keyboard and mouse in the side bar.");
    }
    if (!kbLockAvailable) chip(box, "no keyboard lock", "ok", "This browser cannot hold system keys such as Escape and Super in full screen, so they act on this computer and not on the target.");
    if (state && typeof state.simple === "boolean") byId("keys-layout").value = state.simple ? "1" : "0";
  }

  // Why keys do nothing while the tab is active and the page has no control.
  function noControlText() {
    if (!isOpen()) return "not connected to the server";
    if (takenAway) return "another page has control, click the picture to take it back";
    return "no control: " + (lostReason || "waiting for the server") + ", taking it back";
  }

  function renderControl() {
    const cs = byId("keys-control-state");
    const note = byId("keys-frame-note");
    if (control) {
      cs.textContent = textRunning ? "you have control, typing text" : "you have control";
      cs.className = "st-running";
    } else if (takenAway) {
      cs.textContent = "another page has control, click the picture to take it back";
      cs.className = "st-closed";
    } else {
      cs.textContent = lostReason ? "control lost: " + lostReason : "no control";
      cs.className = lostReason ? "st-closed" : "muted";
    }
    note.hidden = !active || control || paused || Date.now() < quietUntil;
    note.textContent = note.hidden ? "" : noControlText();
    for (const el of document.querySelectorAll("#tab-keys [data-needs-control]")) {
      el.disabled = !control;
    }
    // A typed word is good for one use and never outlives control.
    if (!control) { for (const r of guardedRows) r.input.value = ""; }
    for (const r of guardedRows) r.update();
  }

  function renderHint() {
    frame.classList.toggle("keys-capture", active && control);
    const hint = byId("keys-focus-hint");
    if (!control) { hint.textContent = ""; return; }
    if (mouseMode === 0) {
      hint.textContent = document.pointerLockElement === frame
        ? "mouse locked to the picture, press Escape to free it"
        : "click the picture to lock the mouse to it";
    } else {
      hint.textContent = document.activeElement === frame
        ? "keys and mouse go to the target"
        : "click the picture to send keys to the target";
    }
  }

  // ---- delay figures ----
  //
  // Three parts of an input's way to the keys board are measured: the time
  // in the browser (event to send), the network round trip (hb with n and
  // its echo) and the server's figure from the stats message (page message
  // to the board's answer). "Input to picture" is separate: the time from
  // an input to the next change of the picture, taken only when the picture
  // was still before, so it is an estimate that needs a quiet screen.

  const statsBox = byId("keys-stats");
  const frameStats = byId("keys-frame-stats");
  const metricsBox = byId("metrics-on");
  const roll = {};
  for (const k of ["rtt", "kbd", "mouse", "holdK", "holdM", "pic"]) roll[k] = new KS.Rolling(STATS_MS);
  const moveRate = new KS.Rate();
  const picRate = new KS.Rate();
  const picTimer = new KS.PictureTimer(PIC_STILL_MS, PIC_MAX_MS);
  const hbSent = new Map();
  let hbN = 0;
  let lockMs = null;
  let keyAt = 0;
  let moveAt = 0;
  let picCtx = null;
  let picPrev = null;
  let picRaf = 0;
  let picLastChange = null; // when the picture last changed, null when not watched
  let picCost = 0;
  let statsTimer = null;

  function sendHb() {
    if (!metricsBox.checked) {
      send({ t: "hb" });
      return;
    }
    hbN = (hbN + 1) % 1000000;
    hbSent.set(hbN, performance.now());
    if (hbSent.size > 16) hbSent.delete(hbSent.keys().next().value);
    send({ t: "hb", n: hbN });
  }

  function onStats(m) {
    const now = performance.now();
    if (m.t === "hb") {
      const t0 = hbSent.get(m.n);
      if (t0 === undefined) return;
      hbSent.delete(m.n);
      roll.rtt.add(now, 1, now - t0, now - t0);
      return;
    }
    for (const k of ["kbd", "mouse"]) {
      const l = m[k];
      if (l && l.n > 0) roll[k].add(now, l.n, l.avg, l.max);
    }
    if (m.lock && m.lock.n > 0) {
      // The server times a lock key from its arrival to the new light, so
      // the full way from this page and back adds one network round trip.
      const r = roll.rtt.fold(now);
      lockMs = m.lock.avg + (r ? r.avg : 0);
    }
  }

  // An input was sent. at is the time of the event that caused it.
  function noteInput(kind, at) {
    if (!metricsBox.checked) return;
    const now = performance.now();
    const hold = Math.max(0, now - at);
    roll[kind === "kbd" ? "holdK" : "holdM"].add(now, 1, hold, hold);
    if (kind === "mouse") moveRate.mark(now);
    picTimer.input(now, at);
  }

  // The picture is compared while the delay figures are on or a result
  // waits for the screen.
  function picNeeded() {
    return active && (metricsBox.checked || results.size > 0);
  }

  function ensurePicLoop() {
    if (!picRaf && picNeeded()) picRaf = requestAnimationFrame(picTick);
  }

  function picTick() {
    if (!picNeeded()) {
      picRaf = 0;
      picPrev = null;
      picLastChange = null;
      picTimer.reset();
      return;
    }
    picRaf = requestAnimationFrame(picTick);
    if (!control || paused || !picSize()) {
      picPrev = null;
      picLastChange = null;
      picTimer.reset();
      return;
    }
    const t0 = performance.now();
    let px;
    try {
      if (!picCtx) {
        const cv = document.createElement("canvas");
        cv.width = PIC_W;
        cv.height = PIC_H;
        picCtx = cv.getContext("2d", { willReadFrequently: true });
        picCtx.imageSmoothingQuality = "medium";
      }
      picCtx.drawImage(picEl(), 0, 0, PIC_W, PIC_H);
      px = picCtx.getImageData(0, 0, PIC_W, PIC_H).data;
    } catch (err) {
      return; // no frame to draw yet
    }
    const now = performance.now();
    const first = picPrev === null;
    const changed = KS.differs(px, picPrev, PIC_LIMIT);
    picPrev = px;
    if (first) return; // nothing to compare with yet
    if (changed) picRate.mark(now);
    resultFrame(now, changed);
    if (changed || picLastChange === null) picLastChange = now - (changed ? 0 : PIC_STILL_MS);
    const d = picTimer.frame(now, changed);
    if (d !== null) roll.pic.add(now, 1, d, d);
    picCost += (now - t0 - picCost) / 20;
  }

  // level names the colour of a value: good up to the first limit, ok up to
  // the second, bad above it. A missing value has none.
  function level(v, good, ok) {
    if (v === null || v === undefined || !isFinite(v)) return "none";
    return v <= good ? "good" : v <= ok ? "ok" : "bad";
  }

  // One figure of the panel. A big one is a tile with its name above the
  // value, a small one is a single line.
  function stat(k, icon, name, value, unit, note, lvl, small) {
    const el = document.createElement("div");
    el.className = "stat lv-" + (lvl || "plain") + (small ? " small" : "");
    el.dataset.k = k;
    const add = (cls, text) => {
      const part = document.createElement("span");
      part.className = cls;
      part.textContent = text;
      el.append(part, " ");
    };
    add("stat-name", icon + " " + name);
    add("stat-val", value);
    add("stat-unit", unit);
    if (note) add("stat-note", note);
    return el;
  }

  // A delay: the average as the value, the largest as the note.
  function delay(k, icon, name, v, good, ok, small, samples) {
    if (!v) return stat(k, icon, name, KS.ms(null), "ms", "", "none", small);
    const note = "max " + KS.ms(v.max) + " ms" + (samples ? " \u00b7 " + v.n + (v.n === 1 ? " sample" : " samples") : "");
    return stat(k, icon, name, KS.ms(v.avg), "ms", note, good ? level(v.avg, good, ok) : "plain", small);
  }

  function statsRows() {
    const now = performance.now();
    const f = {};
    for (const k in roll) f[k] = roll[k].fold(now);
    const vf = window.VideoFps;
    const sent = vf && vf.sent !== null ? vf.sent : null;
    const card = vf && vf.card !== null ? vf.card : null;
    let fpsNote = card !== null ? "card " + Math.round(card) + " fps" : "";
    if (vf && vf.width && vf.height) fpsNote += (fpsNote ? " \u00b7 " : "") + vf.width + "x" + vf.height;
    // No colour grade: identical pictures are skipped, so a low count on a
    // still screen is normal.
    const fpsLevel = sent === null ? "none" : "plain";
    const queued = state ? state.queued | 0 : 0;
    const big = [
      delay("kbd", "\u2328\ufe0f", "keyboard", KS.total(f.holdK, f.rtt, f.kbd), 20, 50),
      delay("mouse", "\ud83d\uddb1\ufe0f", "mouse", KS.total(f.holdM, f.rtt, f.mouse), 20, 50),
      delay("pic", "\ud83d\uddbc\ufe0f", "input to picture", f.pic, 100, 200, false, true),
      stat("fps", "\ud83c\udf9e\ufe0f", "video", sent === null ? KS.ms(null) : String(Math.round(sent)), "fps", fpsNote, fpsLevel),
      delay("rtt", "\ud83c\udf10", "network round trip", f.rtt, 10, 30),
    ];
    const small = [
      delay("srvk", "\ud83d\udd0c", "server to board, keys", f.kbd, 0, 0, true),
      delay("srvm", "\ud83d\udd0c", "server to board, mouse", f.mouse, 0, 0, true),
      stat("lock", "\ud83d\udca1", "lock key to light", KS.ms(lockMs), "ms", "", lockMs === null ? "none" : "plain", true),
      stat("rate", "\ud83d\uddb1\ufe0f", "mouse sent", String(moveRate.perSecond(now)), "per s", "", "plain", true),
      stat("picrate", "\ud83d\uddbc\ufe0f", "picture changes", String(picRate.perSecond(now)), "per s", "", "plain", true),
      stat("cost", "\u23f1\ufe0f", "picture check", KS.ms(picCost), "ms per frame", "", "plain", true),
      stat("queue", "\ud83d\udce5", "board queue", String(queued), "events", "", queued >= 16 ? "ok" : "plain", true),
    ];
    return [big, small].map((items, i) => {
      const row = document.createElement("div");
      row.className = "stat-row" + (i ? " small" : "");
      row.append(...items);
      return row;
    });
  }

  function renderStats() {
    const on = active && metricsBox.checked;
    const full = on && fullScreen();
    statsBox.hidden = !on;
    frameStats.hidden = !full;
    if (!on) return;
    statsBox.replaceChildren(...statsRows());
    if (full) frameStats.replaceChildren(...statsRows());
  }

  function statsOn(on) {
    clearInterval(statsTimer);
    statsTimer = null;
    cancelAnimationFrame(picRaf);
    picRaf = 0;
    picPrev = null;
    picTimer.reset();
    hbSent.clear();
    if (on) ensurePicLoop();
    if (on && metricsBox.checked) {
      statsTimer = setInterval(renderStats, STATS_DRAW_MS);
    } else {
      // Nothing old shows when the figures come back.
      for (const k in roll) roll[k].items.length = 0;
      lockMs = null;
    }
    renderStats();
  }

  metricsBox.addEventListener("change", () => statsOn(active));

  // ---- tab on and off ----

  function setActive(on) {
    if (on === active) return;
    active = on;
    if (on) {
      frame.tabIndex = 0;
      frame.classList.add("keys-on");
      img.draggable = false;
      open();
      statsOn(true);
    } else {
      statsOn(false);
      if (control) {
        releaseAll();
        send({ t: "drop" });
      }
      clearLocal();
      clearInterval(hbTimer);
      hbTimer = null;
      clearTimeout(takeTimer);
      takeTimer = null;
      control = false;
      takenAway = false;
      textRunning = false;
      lostReason = "";
      if (document.pointerLockElement === frame) document.exitPointerLock();
      closeSocket();
      clearGuarded();
      frame.removeAttribute("tabindex");
      frame.classList.remove("keys-on");
      img.draggable = true;
    }
    renderAll();
  }

  // A hidden browser tab gets no key or mouse events, so it could never
  // lift a held key: it gives control up and takes it again when shown.
  function setPaused(on) {
    if (on === paused) return;
    paused = on;
    if (!active) return;
    if (on) {
      clearTimeout(takeTimer);
      takeTimer = null;
      if (control) {
        releaseAll();
        send({ t: "drop" });
      }
    } else {
      lastTakeAt = 0;
      quietUntil = Date.now() + QUIET_MS;
      setTimeout(renderControl, QUIET_MS + 20);
      if (!control && !takenAway) wantControl();
    }
    renderAll();
  }

  window.KeysTab = { setActive, setPaused };
  renderAll();
  renderStats();
})();
