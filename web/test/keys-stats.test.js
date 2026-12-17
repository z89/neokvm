// Node tests for web/keys-stats.js. Run with: node --test web/test/
"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const KS = require("../keys-stats.js");

test("Rolling folds weighted samples and forgets old ones", () => {
  const r = new KS.Rolling(5000);
  assert.equal(r.fold(0), null);
  r.add(0, 2, 10, 14);
  r.add(1000, 1, 40, 40);
  r.add(1000, 0, 99, 99);
  assert.deepEqual(r.fold(1000), { n: 3, avg: 20, max: 40 });
  assert.deepEqual(r.fold(5500), { n: 1, avg: 40, max: 40 });
  assert.equal(r.fold(7000), null);
});

test("Rate counts the last second", () => {
  const r = new KS.Rate();
  for (const t of [0, 100, 900, 1050]) r.mark(t);
  assert.equal(r.perSecond(1050), 3);
  assert.equal(r.perSecond(3000), 0);
});

test("differs ignores small noise and alpha", () => {
  const a = new Uint8ClampedArray([10, 10, 10, 255, 200, 200, 200, 255]);
  const b = new Uint8ClampedArray([14, 6, 10, 0, 200, 200, 200, 255]);
  assert.equal(KS.differs(a, b, 20), false);
  b[5] = 240;
  assert.equal(KS.differs(a, b, 20), true);
  assert.equal(KS.differs(a, null, 20), false);
});

test("PictureTimer times an input after a still picture", () => {
  const p = new KS.PictureTimer(250, 1000);
  p.input(5, 5);
  assert.equal(p.from, null, "no frame compared yet");
  assert.equal(p.frame(10, false), null);
  p.input(20, 18);
  assert.equal(p.frame(60, false), null);
  assert.equal(p.frame(98, true), 80);
  // The picture just changed, so an input now starts nothing.
  p.input(120, 119);
  assert.equal(p.frame(150, true), null);
  // Still again for 250ms.
  p.input(420, 418);
  p.input(450, 449);
  assert.equal(p.frame(500, true), 82, "the first input of the burst counts");
});

test("PictureTimer drops a measurement with no change in time", () => {
  const p = new KS.PictureTimer(250, 1000);
  p.frame(0, false);
  p.input(10, 10);
  assert.equal(p.frame(1500, true), null);
  p.input(1800, 1800);
  assert.equal(p.frame(1850, true), 50);
  p.input(2200, 2200);
  p.input(3300, 3300);
  assert.equal(p.frame(3340, true), 40, "a stale wait is replaced");
});

test("total adds browser, half the round trip and the server figure", () => {
  const t = KS.total({ avg: 1, max: 2 }, { avg: 6, max: 10 }, { n: 4, avg: 3, max: 5 });
  assert.deepEqual(t, { n: 4, avg: 7, max: 12 });
  assert.equal(KS.total(null, { avg: 6, max: 10 }, { n: 1, avg: 3, max: 5 }), null);
});

test("ms formats a figure", () => {
  assert.equal(KS.ms(3.14159), "3.1");
  assert.equal(KS.ms(96.6), "97");
  assert.equal(KS.ms(null), "–");
});
