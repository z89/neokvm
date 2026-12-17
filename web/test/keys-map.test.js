// Node tests for web/keys-map.js. Run with: node --test web/test/
"use strict";

const test = require("node:test");
const assert = require("node:assert/strict");
const KM = require("../keys-map.js");

test("letters, digits and common keys map to HID usages", () => {
  assert.equal(KM.CODES.KeyA, 0x04);
  assert.equal(KM.CODES.KeyZ, 0x1d);
  assert.equal(KM.CODES.Digit1, 0x1e);
  assert.equal(KM.CODES.Digit9, 0x26);
  assert.equal(KM.CODES.Digit0, 0x27);
  assert.equal(KM.CODES.Enter, 0x28);
  assert.equal(KM.CODES.Escape, 0x29);
  assert.equal(KM.CODES.Backspace, 0x2a);
  assert.equal(KM.CODES.Tab, 0x2b);
  assert.equal(KM.CODES.Space, 0x2c);
  assert.equal(KM.CODES.Slash, 0x38);
  assert.equal(KM.CODES.CapsLock, 0x39);
  assert.equal(KM.CODES.PrintScreen, 0x46);
  assert.equal(KM.CODES.Pause, 0x48);
  assert.equal(KM.CODES.Delete, 0x4c);
  assert.equal(KM.CODES.ArrowUp, 0x52);
  assert.equal(KM.CODES.ContextMenu, 0x65);
});

test("function keys F1 to F24", () => {
  assert.equal(KM.CODES.F1, 0x3a);
  assert.equal(KM.CODES.F12, 0x45);
  assert.equal(KM.CODES.F13, 0x68);
  assert.equal(KM.CODES.F24, 0x73);
});

test("keypad and international keys", () => {
  assert.equal(KM.CODES.NumLock, 0x53);
  assert.equal(KM.CODES.NumpadEnter, 0x58);
  assert.equal(KM.CODES.Numpad1, 0x59);
  assert.equal(KM.CODES.Numpad9, 0x61);
  assert.equal(KM.CODES.Numpad0, 0x62);
  assert.equal(KM.CODES.NumpadDecimal, 0x63);
  assert.equal(KM.CODES.IntlBackslash, 0x64);
  assert.equal(KM.CODES.IntlRo, 0x87);
  assert.equal(KM.CODES.IntlYen, 0x89);
  assert.equal(KM.CODES.Convert, 0x8a);
  assert.equal(KM.CODES.NonConvert, 0x8b);
  assert.equal(KM.CODES.KanaMode, 0x88);
  assert.equal(KM.CODES.Lang1, 0x90);
});

test("modifiers are bits, not keys, and the power key is not mapped", () => {
  assert.equal(KM.MODS.ControlLeft, 0x01);
  assert.equal(KM.MODS.ShiftLeft, 0x02);
  assert.equal(KM.MODS.AltLeft, 0x04);
  assert.equal(KM.MODS.MetaLeft, 0x08);
  assert.equal(KM.MODS.ControlRight, 0x10);
  assert.equal(KM.MODS.ShiftRight, 0x20);
  assert.equal(KM.MODS.AltRight, 0x40);
  assert.equal(KM.MODS.MetaRight, 0x80);
  for (const m of Object.keys(KM.MODS)) assert.equal(KM.CODES[m], undefined);
  assert.equal(KM.CODES.Power, undefined);
  for (const u of Object.values(KM.CODES)) {
    assert.ok(u >= 0x04 && u <= 0xdd, "usage in range " + u);
    assert.notEqual(u, 0x66);
  }
});

test("parseShortcut reads modifiers and keys in order", () => {
  assert.deepEqual(KM.parseShortcut("ctrl+shift+esc"), { ok: true, mods: [0x01, 0x02], keys: [0x29] });
  assert.deepEqual(KM.parseShortcut(" Ctrl + Alt + F1 "), { ok: true, mods: [0x01, 0x04], keys: [0x3a] });
  assert.deepEqual(KM.parseShortcut("super"), { ok: true, mods: [0x08], keys: [] });
  assert.deepEqual(KM.parseShortcut("altgr+q"), { ok: true, mods: [0x40], keys: [0x14] });
  assert.deepEqual(KM.parseShortcut("alt+f24"), { ok: true, mods: [0x04], keys: [0x73] });
  assert.deepEqual(KM.parseShortcut("ctrl+/"), { ok: true, mods: [0x01], keys: [0x38] });
  assert.deepEqual(KM.parseShortcut("ShiftRight+NumpadEnter"), { ok: true, mods: [0x20], keys: [0x58] });
  assert.deepEqual(KM.parseShortcut("win+0"), { ok: true, mods: [0x08], keys: [0x27] });
});

test("parseShortcut refuses bad input", () => {
  assert.equal(KM.parseShortcut("").ok, false);
  assert.equal(KM.parseShortcut("ctrl++").ok, false);
  assert.equal(KM.parseShortcut("ctrl+nosuchkey").ok, false);
  assert.equal(KM.parseShortcut("f25").ok, false);
  assert.equal(KM.parseShortcut("a+b+c+d+e+f+g").ok, false);
  assert.equal(KM.parseShortcut("a+b+c+d+e+f").ok, true);
});

test("shortcutSteps presses modifiers one by one, then keys, then releases", () => {
  const steps = KM.shortcutSteps(KM.parseShortcut("ctrl+shift+esc"));
  assert.deepEqual(steps, [
    { mods: 0x01, keys: [] },
    { mods: 0x03, keys: [] },
    { mods: 0x03, keys: [0x29] },
    { mods: 0, keys: [] },
  ]);
  assert.deepEqual(KM.shortcutSteps(KM.parseShortcut("f11")), [
    { mods: 0, keys: [0x44] },
    { mods: 0, keys: [] },
  ]);
});

test("blockedReason matches the board's guard rule", () => {
  assert.ok(KM.blockedReason(0x05, [0x4c]));
  assert.ok(KM.blockedReason(0x50, [0x63]));
  assert.ok(KM.blockedReason(0x11 | 0x04, [0x04, 0x4c]));
  assert.ok(KM.blockedReason(0x04, [0x46]));
  assert.ok(KM.blockedReason(0x40, [0x46]));
  assert.ok(KM.blockedReason(0, [0x66]));
  assert.equal(KM.blockedReason(0x01, [0x4c]), null);
  assert.equal(KM.blockedReason(0x04, [0x4c]), null);
  assert.equal(KM.blockedReason(0, [0x46]), null);
  assert.equal(KM.blockedReason(0x01, [0x46]), null);
  assert.equal(KM.blockedReason(0x05, [0x3a]), null);
  // Each step of a refused shortcut is checked, so the last press is caught.
  const steps = KM.shortcutSteps(KM.parseShortcut("ctrl+alt+del"));
  assert.ok(steps.some((s) => KM.blockedReason(s.mods, s.keys)));
  const sysrq = KM.shortcutSteps(KM.parseShortcut("alt+printscreen"));
  assert.ok(sysrq.some((s) => KM.blockedReason(s.mods, s.keys)));
});

test("describe spells out combinations", () => {
  assert.equal(KM.describe(0x05, [0x4c]), "Control + Alt + Delete");
  assert.equal(KM.describe(0x01, [0x3a]), "Control + F1");
  assert.equal(KM.describe(0x08, []), "Super");
  assert.equal(KM.usageName(0x05), "B");
  assert.equal(KM.usageName(0x27), "0");
  assert.equal(KM.usageName(0x73), "F24");
});

test("mapToAbs with no bars covers 0 to 32767", () => {
  const r = { left: 10, top: 20, width: 1920, height: 1080 };
  assert.deepEqual(KM.mapToAbs(10, 20, r, 1920, 1080), { x: 0, y: 0, inside: true });
  assert.deepEqual(KM.mapToAbs(1930, 1100, r, 1920, 1080), { x: 32767, y: 32767, inside: true });
  const mid = KM.mapToAbs(10 + 960, 20 + 540, r, 1920, 1080);
  assert.equal(mid.x, 16384);
  assert.equal(mid.y, 16384);
});

test("mapToAbs allows for bars at the sides", () => {
  // A 16:9 picture in a 1000x1000 box: drawn 1000x562.5, 218.75 above and below.
  const r = { left: 0, top: 0, width: 1000, height: 1000 };
  const top = KM.mapToAbs(500, 218.75, r, 1920, 1080);
  assert.equal(top.y, 0);
  assert.equal(top.x, 16384);
  assert.equal(top.inside, true);
  const bottom = KM.mapToAbs(1000, 781.25, r, 1920, 1080);
  assert.deepEqual(bottom, { x: 32767, y: 32767, inside: true });
  const bar = KM.mapToAbs(500, 100, r, 1920, 1080);
  assert.equal(bar.inside, false);
  assert.equal(bar.y, 0);
  // A 4:3 picture in a wide box: bars left and right.
  const w = { left: 0, top: 0, width: 1600, height: 600 };
  assert.deepEqual(KM.mapToAbs(400, 0, w, 800, 600), { x: 0, y: 0, inside: true });
  assert.deepEqual(KM.mapToAbs(1200, 600, w, 800, 600), { x: 32767, y: 32767, inside: true });
  assert.equal(KM.mapToAbs(100, 300, w, 800, 600).inside, false);
});

test("mapToAbs without a picture size uses the whole box, and an empty box maps nothing", () => {
  const r = { left: 0, top: 0, width: 200, height: 100 };
  assert.deepEqual(KM.mapToAbs(200, 100, r, 0, 0), { x: 32767, y: 32767, inside: true });
  assert.equal(KM.mapToAbs(5, 5, { left: 0, top: 0, width: 0, height: 0 }, 0, 0).inside, false);
});

test("WheelCollector makes whole steps, positive v is up", () => {
  const w = new KM.WheelCollector();
  assert.deepEqual(w.add(0, 100, 0), { v: -1, h: 0 });
  assert.deepEqual(w.add(0, -100, 0), { v: 1, h: 0 });
  assert.deepEqual(w.add(0, 3, 1), { v: -1, h: 0 });
  assert.deepEqual(w.add(0, -1, 2), { v: 1, h: 0 });
  assert.deepEqual(w.add(100, 0, 0), { v: 0, h: 1 });
});

test("WheelCollector collects small deltas until they make a step", () => {
  const w = new KM.WheelCollector();
  for (let i = 0; i < 4; i++) assert.equal(w.add(0, 24, 0).v, 0);
  assert.equal(w.add(0, 24, 0).v, -1);
  // 20 pixels are left over. A change of direction drops them.
  assert.equal(w.add(0, -90, 0).v, 0);
  assert.equal(w.add(0, -10, 0).v, 1);
  // Line deltas of 1 take three events per step.
  const l = new KM.WheelCollector();
  assert.equal(l.add(0, 1, 1).v, 0);
  assert.equal(l.add(0, 1, 1).v, 0);
  assert.equal(l.add(0, 1, 1).v, -1);
});

test("WheelCollector clamps to 127 steps and reset drops the rest", () => {
  const w = new KM.WheelCollector();
  assert.equal(w.add(0, -100000, 0).v, 127);
  assert.equal(w.add(0, 100000, 0).v, -127);
  w.add(0, 50, 0);
  w.reset();
  assert.equal(w.add(0, 50, 0).v, 0);
});
