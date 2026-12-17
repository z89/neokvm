"use strict";

// The picture of the target screen. H.264 over WebRTC is the main stream,
// MJPEG in an img is the fallback. Exactly one of #video-img and #video-rtc
// is shown, and the hidden one holds no stream.
//
// window.KVMPicture is for the Keys and mouse tab: el() is the element that
// shows the picture now, size() its own pixel size or null.
// window.KVMStream is for app.js: it switches the stream on and off.
(function () {
  const $ = (id) => document.getElementById(id);
  const img = $("video-img");
  const video = $("video-rtc");
  const sel = $("video-stream");
  const h264Opt = sel.querySelector('option[value="h264"]');

  // No picture this long after connecting: give up on H.264 for this page.
  const FIRST_MS = 5000;
  // No frame this long on a working connection: connect again.
  const STALL_MS = 3000;
  const TICK_MS = 1000;

  // The server counts the MJPEG pictures it sends to the stream with this id.
  const streamId = Math.random().toString(36).slice(2, 12);

  // Chromium draws a multipart picture only once the next part's headers
  // arrive, so the server sends them early when asked.
  const brands = navigator.userAgentData && navigator.userAgentData.brands;
  const chromium = brands ? brands.some((b) => b.brand === "Chromium") : /\b(Chrome|Chromium)\//.test(navigator.userAgent);

  let pref = "h264";
  try { if (localStorage.getItem("neokvm.stream") === "mjpeg") pref = "mjpeg"; } catch (err) { /* no storage */ }

  let on = false;
  let info = null;      // the server's answer on H.264, null until known
  let failNote = "";    // why H.264 was given up on this page, or ""
  let imgLive = false;

  let pc = null;
  let rvfc = null;
  let rtcTimer = null;
  let rtcSince = 0;     // when the connection began
  let rtcSeen = 0;      // when the last frame was drawn
  let rtcGot = false;   // a frame was drawn on this connection
  let frames = 0;       // frames drawn in H.264 mode, never reset

  function note(text) { $("video-state").textContent = text; }

  // The stream in use: "h264", "mjpeg", or null while the server's answer
  // on H.264 is still out.
  function mode() {
    if (pref === "mjpeg" || failNote) return "mjpeg";
    if (!info) return null;
    return info.available ? "h264" : "mjpeg";
  }

  function showChoice() {
    const avail = !info || info.available;
    h264Opt.disabled = !avail;
    h264Opt.title = avail ? "" : "H.264 not available: " + info.detail;
    sel.value = mode() || pref;
  }

  function show(m) {
    img.hidden = m !== "mjpeg";
    video.hidden = m !== "h264";
  }

  // ---- MJPEG ----

  function imgStart() {
    imgLive = true;
    img.src = "video/stream?id=" + streamId + "&t=" + Date.now() + (chromium ? "&advance_headers=1" : "");
  }

  function imgStop() {
    imgLive = false;
    img.removeAttribute("src");
  }

  img.addEventListener("error", () => {
    if (imgLive) note("stream not available, see Overview");
  });
  img.addEventListener("load", () => { if (imgLive) note(failNote); });

  // ---- H.264 over WebRTC ----

  function rtcStop() {
    clearInterval(rtcTimer);
    rtcTimer = null;
    if (rvfc !== null) video.cancelVideoFrameCallback(rvfc);
    rvfc = null;
    if (pc) pc.close();
    pc = null;
    video.srcObject = null;
  }

  function onFrame() {
    rvfc = null;
    if (!pc) return;
    frames++;
    rtcSeen = performance.now();
    if (!rtcGot) { rtcGot = true; note(""); }
    rvfc = video.requestVideoFrameCallback(onFrame);
  }

  // Lowest delay: play each frame as soon as it is decoded.
  function noDelay(r) {
    try { r.jitterBufferTarget = 0; } catch (err) { /* not supported */ }
    if ("playoutDelayHint" in r) {
      try { r.playoutDelayHint = 0; } catch (err) { /* not supported */ }
    }
  }

  function rtcFail(why) {
    failNote = why.length > 90 ? why.slice(0, 87) + "..." : why;
    failNote += ", using MJPEG";
    restart();
    note(failNote);
  }

  function rtcTick() {
    const now = performance.now();
    // A hidden tab draws no frames, so nothing counts as missing.
    if (document.hidden) { rtcSince = rtcSeen = now; return; }
    if (!rtcGot) {
      if (now - rtcSince > FIRST_MS) rtcFail("no H.264 picture in 5s");
    } else if ("requestVideoFrameCallback" in video && now - rtcSeen > STALL_MS) {
      rtcStart();
    }
  }

  async function rtcStart() {
    rtcStop();
    const conn = new RTCPeerConnection({ iceServers: [] });
    pc = conn;
    rtcGot = false;
    rtcSince = rtcSeen = performance.now();
    rtcTimer = setInterval(rtcTick, TICK_MS);
    const tr = conn.addTransceiver("video", { direction: "recvonly" });
    noDelay(tr.receiver);
    conn.ontrack = (e) => {
      if (conn !== pc) return;
      noDelay(e.receiver);
      video.srcObject = new MediaStream([e.track]);
      video.play().catch(() => {});
      if ("requestVideoFrameCallback" in video) {
        if (rvfc === null) rvfc = video.requestVideoFrameCallback(onFrame);
      } else {
        video.addEventListener("loadeddata", () => { if (conn === pc) { rtcGot = true; note(""); } }, { once: true });
      }
    };
    conn.onconnectionstatechange = () => {
      if (conn !== pc || conn.connectionState !== "failed") return;
      if (rtcGot) rtcStart(); else rtcFail("H.264 connection failed");
    };
    try {
      const offer = await conn.createOffer();
      await conn.setLocalDescription(offer);
      const r = await fetch("api/video/webrtc", {
        method: "POST",
        cache: "no-store",
        headers: { "Content-Type": "application/sdp" },
        body: conn.localDescription.sdp,
      });
      const text = await r.text();
      if (conn !== pc) return;
      if (r.status !== 201) throw new Error(text.trim() || r.statusText || String(r.status));
      await conn.setRemoteDescription({ type: "answer", sdp: text });
    } catch (err) {
      if (conn === pc) rtcFail("H.264 not connected: " + err.message);
    }
  }

  // ---- switching ----

  function restart() {
    rtcStop();
    imgStop();
    showChoice();
    const m = mode();
    if (!on || !m) return;
    show(m);
    if (m === "h264") rtcStart(); else imgStart();
  }

  sel.addEventListener("change", () => {
    pref = sel.value === "mjpeg" ? "mjpeg" : "h264";
    try { localStorage.setItem("neokvm.stream", pref); } catch (err) { /* no storage */ }
    // Picking H.264 again tries it again.
    if (pref === "h264" && failNote) { failNote = ""; note(""); }
    restart();
  });

  function setInfo(j) {
    info = { available: !!(j && j.available === true), detail: String((j && j.detail) || "no answer") };
    restart();
  }

  if (typeof RTCPeerConnection === "undefined") {
    setInfo({ available: false, detail: "this browser has no WebRTC" });
  } else {
    const opts = { cache: "no-store" };
    if (window.AbortSignal && AbortSignal.timeout) opts.signal = AbortSignal.timeout(3000);
    fetch("api/video/webrtc", opts).then((r) => r.json()).then(setInfo)
      .catch(() => setInfo({ available: false, detail: "server did not answer" }));
  }
  showChoice();

  window.KVMStream = {
    id: streamId,
    mode,
    // Frames drawn in H.264 mode so far, or null when they cannot be counted.
    frames() { return "requestVideoFrameCallback" in video ? frames : null; },
    // The WebRTC connection in words, for fault finding.
    state() { return pc ? pc.connectionState + "/" + pc.iceConnectionState : "none"; },
    set(v) {
      if (v === on) return;
      on = v;
      restart();
    },
    reload() { if (on) restart(); },
    // ustreamer was started again. The MJPEG stream is then dead. The H.264
    // connection is kept: the server restarts its encoder, and a stall
    // reconnects.
    restarted() { if (on && mode() === "mjpeg") restart(); },
  };

  function el() { return video.hidden ? img : video; }

  window.KVMPicture = {
    el,
    size() {
      const rtc = el() === video;
      const w = rtc ? video.videoWidth : img.naturalWidth;
      const h = rtc ? video.videoHeight : img.naturalHeight;
      return w && h ? { w, h } : null;
    },
  };
})();
