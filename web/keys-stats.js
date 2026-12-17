// Pure helpers for the delay figures of the Keys and mouse tab. No DOM
// access, so node can load this file for the tests in web/test/. In the
// browser it sets window.KeysStats, in node it is the module's exports.
(function (root, factory) {
  "use strict";
  const api = factory();
  if (typeof module === "object" && module.exports) module.exports = api;
  else root.KeysStats = api;
})(typeof self !== "undefined" ? self : this, function () {
  "use strict";

  // Rolling keeps delay samples for the last ms milliseconds. One entry is
  // n samples with their average and largest value.
  function Rolling(ms) {
    this.ms = ms;
    this.items = [];
  }

  Rolling.prototype.add = function (now, n, avg, max) {
    if (n > 0) this.items.push({ at: now, n, sum: avg * n, max });
  };

  // fold returns { n, avg, max } over the window, or null when it is empty.
  Rolling.prototype.fold = function (now) {
    while (this.items.length && now - this.items[0].at > this.ms) this.items.shift();
    let n = 0, sum = 0, max = 0;
    for (const i of this.items) {
      n += i.n;
      sum += i.sum;
      if (i.max > max) max = i.max;
    }
    return n ? { n, avg: sum / n, max } : null;
  };

  // Rate counts events in the last second.
  function Rate() {
    this.at = [];
  }

  Rate.prototype.mark = function (now) { this.at.push(now); };

  Rate.prototype.perSecond = function (now) {
    while (this.at.length && now - this.at[0] > 1000) this.at.shift();
    return this.at.length;
  };

  // differs says whether two RGBA pixel arrays of the same size differ by
  // more than limit in red, green or blue anywhere.
  function differs(a, b, limit) {
    if (!a || !b || a.length !== b.length) return false;
    for (let i = 0; i < a.length; i += 4) {
      if (Math.abs(a[i] - b[i]) > limit || Math.abs(a[i + 1] - b[i + 1]) > limit ||
          Math.abs(a[i + 2] - b[i + 2]) > limit) return true;
    }
    return false;
  }

  // PictureTimer times an input until the picture changes. A measurement
  // starts only when the picture has been still for stillMs, so a change
  // that was coming anyway is not counted, and is dropped after maxMs.
  function PictureTimer(stillMs, maxMs) {
    this.stillMs = stillMs;
    this.maxMs = maxMs;
    this.reset();
  }

  PictureTimer.prototype.reset = function () {
    this.lastChange = null; // null until a first frame was compared
    this.from = null;
  };

  // input is called when an input was sent. at is when it happened.
  PictureTimer.prototype.input = function (now, at) {
    if (this.from !== null && now - this.from > this.maxMs) this.from = null;
    if (this.from === null && this.lastChange !== null && now - this.lastChange >= this.stillMs) this.from = at;
  };

  // frame is called for every compared frame. It returns the delay in
  // milliseconds when this frame ends a measurement, else null.
  PictureTimer.prototype.frame = function (now, changed) {
    if (this.lastChange === null) this.lastChange = now - this.stillMs;
    if (!changed) return null;
    let out = null;
    if (this.from !== null) {
      const d = now - this.from;
      if (d >= 0 && d <= this.maxMs) out = d;
      this.from = null;
    }
    this.lastChange = now;
    return out;
  };

  // total adds the three parts of an input's way to the board: the time in
  // the browser, half the network round trip and the server's own figure.
  function total(hold, rtt, srv) {
    if (!hold || !rtt || !srv) return null;
    return { n: srv.n, avg: hold.avg + rtt.avg / 2 + srv.avg, max: hold.max + rtt.max / 2 + srv.max };
  }

  function ms(v) {
    if (v === null || v === undefined || !isFinite(v)) return "–";
    return v < 10 ? v.toFixed(1) : String(Math.round(v));
  }

  return { Rolling, Rate, differs, PictureTimer, total, ms };
});
