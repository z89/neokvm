// Pure helpers for the Keys and mouse tab. No DOM access, so node can load
// this file for the tests in web/test/. In the browser it sets
// window.KeysMap, in node it is the module's exports.
(function (root, factory) {
  "use strict";
  const api = factory();
  if (typeof module === "object" && module.exports) module.exports = api;
  else root.KeysMap = api;
})(typeof self !== "undefined" ? self : this, function () {
  "use strict";

  // KeyboardEvent.code to USB HID keyboard usage (page 0x07). Physical keys,
  // so the target's own keyboard layout decides which character comes out.
  const CODES = {};
  const letters = "ABCDEFGHIJKLMNOPQRSTUVWXYZ";
  for (let i = 0; i < 26; i++) CODES["Key" + letters[i]] = 0x04 + i;
  for (let i = 1; i <= 9; i++) CODES["Digit" + i] = 0x1d + i;
  CODES.Digit0 = 0x27;
  for (let i = 1; i <= 12; i++) CODES["F" + i] = 0x39 + i;
  for (let i = 13; i <= 24; i++) CODES["F" + i] = 0x68 + (i - 13);
  for (let i = 1; i <= 9; i++) CODES["Numpad" + i] = 0x58 + i;
  CODES.Numpad0 = 0x62;
  Object.assign(CODES, {
    Enter: 0x28, Escape: 0x29, Backspace: 0x2a, Tab: 0x2b, Space: 0x2c,
    Minus: 0x2d, Equal: 0x2e, BracketLeft: 0x2f, BracketRight: 0x30,
    Backslash: 0x31, IntlHash: 0x32, Semicolon: 0x33, Quote: 0x34,
    Backquote: 0x35, Comma: 0x36, Period: 0x37, Slash: 0x38,
    CapsLock: 0x39, PrintScreen: 0x46, ScrollLock: 0x47, Pause: 0x48,
    Insert: 0x49, Home: 0x4a, PageUp: 0x4b, Delete: 0x4c, End: 0x4d,
    PageDown: 0x4e, ArrowRight: 0x4f, ArrowLeft: 0x50, ArrowDown: 0x51,
    ArrowUp: 0x52, NumLock: 0x53, NumpadDivide: 0x54,
    NumpadMultiply: 0x55, NumpadSubtract: 0x56, NumpadAdd: 0x57,
    NumpadEnter: 0x58, NumpadDecimal: 0x63, IntlBackslash: 0x64,
    ContextMenu: 0x65, NumpadEqual: 0x67, Help: 0x75, Select: 0x77,
    Again: 0x79, Undo: 0x7a, Cut: 0x7b, Copy: 0x7c, Paste: 0x7d,
    Find: 0x7e, NumpadComma: 0x85, IntlRo: 0x87, KanaMode: 0x88,
    IntlYen: 0x89, Convert: 0x8a, NonConvert: 0x8b, Lang1: 0x90,
    Lang2: 0x91, Lang3: 0x92, Lang4: 0x93, Lang5: 0x94,
    NumpadParenLeft: 0xb6, NumpadParenRight: 0xb7,
  });
  // The power key (0x66) is left out on purpose. It is a guarded action.

  // Modifier keys go into the modifier byte, never into the key list.
  const MODS = {
    ControlLeft: 0x01, ShiftLeft: 0x02, AltLeft: 0x04, MetaLeft: 0x08,
    ControlRight: 0x10, ShiftRight: 0x20, AltRight: 0x40, MetaRight: 0x80,
    // Older Firefox names for the Super keys.
    OSLeft: 0x08, OSRight: 0x80,
  };

  const MOD_NAMES = [
    [0x01, "Control"], [0x02, "Shift"], [0x04, "Alt"], [0x08, "Super"],
    [0x10, "Right Control"], [0x20, "Right Shift"], [0x40, "Right Alt"],
    [0x80, "Right Super"],
  ];

  const KEY_NAMES = {
    0x28: "Enter", 0x29: "Escape", 0x2a: "Backspace", 0x2b: "Tab",
    0x2c: "Space", 0x2d: "-", 0x2e: "=", 0x2f: "[", 0x30: "]", 0x31: "\\",
    0x32: "Non-US #", 0x33: ";", 0x34: "'", 0x35: "`", 0x36: ",",
    0x37: ".", 0x38: "/", 0x39: "Caps Lock", 0x46: "Print Screen",
    0x47: "Scroll Lock", 0x48: "Pause", 0x49: "Insert", 0x4a: "Home",
    0x4b: "Page Up", 0x4c: "Delete", 0x4d: "End", 0x4e: "Page Down",
    0x4f: "Right", 0x50: "Left", 0x51: "Down", 0x52: "Up",
    0x53: "Num Lock", 0x58: "Keypad Enter", 0x63: "Keypad Delete",
    0x64: "Non-US \\", 0x65: "Menu",
  };

  // Display name of one keyboard usage, for messages and labels.
  function usageName(u) {
    if (KEY_NAMES[u]) return KEY_NAMES[u];
    if (u >= 0x04 && u <= 0x1d) return letters[u - 0x04];
    if (u >= 0x1e && u <= 0x26) return String(u - 0x1d);
    if (u === 0x27) return "0";
    if (u >= 0x3a && u <= 0x45) return "F" + (u - 0x39);
    if (u >= 0x68 && u <= 0x73) return "F" + (u - 0x68 + 13);
    for (const code in CODES) if (CODES[code] === u) return code;
    return "0x" + u.toString(16);
  }

  // "Control + Alt + F1" for a modifier byte and a list of usages.
  function describe(mods, keys) {
    const parts = [];
    for (const [bit, name] of MOD_NAMES) if (mods & bit) parts.push(name);
    for (const u of keys || []) parts.push(usageName(u));
    return parts.join(" + ");
  }

  // Words the "send shortcut" box understands, besides any KeyboardEvent.code
  // name (matched without regard to case).
  const MOD_WORDS = {
    ctrl: 0x01, control: 0x01, lctrl: 0x01, rctrl: 0x10, rcontrol: 0x10,
    shift: 0x02, lshift: 0x02, rshift: 0x20,
    alt: 0x04, lalt: 0x04, option: 0x04, ralt: 0x40, altgr: 0x40,
    super: 0x08, meta: 0x08, win: 0x08, windows: 0x08, cmd: 0x08,
    command: 0x08, gui: 0x08, lsuper: 0x08, rsuper: 0x80, rmeta: 0x80,
    rwin: 0x80,
  };
  const KEY_WORDS = {
    esc: 0x29, escape: 0x29, enter: 0x28, return: 0x28, tab: 0x2b,
    space: 0x2c, backspace: 0x2a, bksp: 0x2a, delete: 0x4c, del: 0x4c,
    insert: 0x49, ins: 0x49, home: 0x4a, end: 0x4d, pageup: 0x4b,
    pgup: 0x4b, pagedown: 0x4e, pgdn: 0x4e, up: 0x52, down: 0x51,
    left: 0x50, right: 0x4f, printscreen: 0x46, prtsc: 0x46, print: 0x46,
    prtscn: 0x46, pause: 0x48, break: 0x48, scrolllock: 0x47,
    capslock: 0x39, numlock: 0x53, menu: 0x65, apps: 0x65,
    minus: 0x2d, equal: 0x2e, equals: 0x2e, comma: 0x36, period: 0x37,
    dot: 0x37, slash: 0x38, backslash: 0x31, semicolon: 0x33, quote: 0x34,
    backquote: 0x35, grave: 0x35,
    "-": 0x2d, "=": 0x2e, "[": 0x2f, "]": 0x30, "\\": 0x31, ";": 0x33,
    "'": 0x34, "`": 0x35, ",": 0x36, ".": 0x37, "/": 0x38,
  };
  const CODES_LOWER = {};
  for (const code in CODES) CODES_LOWER[code.toLowerCase()] = CODES[code];
  const MODS_LOWER = {};
  for (const code in MODS) MODS_LOWER[code.toLowerCase()] = MODS[code];

  function wordToKey(w) {
    if (/^[a-z]$/.test(w)) return 0x04 + w.charCodeAt(0) - 97;
    if (/^[1-9]$/.test(w)) return 0x1d + Number(w);
    if (w === "0") return 0x27;
    const f = /^f([0-9]{1,2})$/.exec(w);
    if (f) {
      const n = Number(f[1]);
      if (n >= 1 && n <= 12) return 0x39 + n;
      if (n >= 13 && n <= 24) return 0x68 + n - 13;
      return undefined;
    }
    if (Object.prototype.hasOwnProperty.call(KEY_WORDS, w)) return KEY_WORDS[w];
    if (Object.prototype.hasOwnProperty.call(CODES_LOWER, w)) return CODES_LOWER[w];
    return undefined;
  }

  // Parses a shortcut such as "ctrl+shift+esc". Modifiers and keys may come
  // in any order and are pressed in the order written. At most six keys.
  // Returns { ok: true, mods: [bits in order], keys: [usages in order] } or
  // { ok: false, error: "plain sentence" }.
  function parseShortcut(text) {
    const src = String(text || "").trim().toLowerCase().replace(/\s+/g, "");
    if (!src) return { ok: false, error: "Type a shortcut, for example ctrl+shift+esc." };
    const words = src.split("+");
    const mods = [];
    const keys = [];
    for (const w of words) {
      if (!w) return { ok: false, error: "A + sign stands between two names, there is an empty name." };
      let bit;
      if (Object.prototype.hasOwnProperty.call(MOD_WORDS, w)) bit = MOD_WORDS[w];
      else if (Object.prototype.hasOwnProperty.call(MODS_LOWER, w)) bit = MODS_LOWER[w];
      if (bit !== undefined) {
        if (!mods.includes(bit)) mods.push(bit);
        continue;
      }
      const u = wordToKey(w);
      if (u === undefined) return { ok: false, error: "Unknown key name \"" + w + "\"." };
      if (!keys.includes(u)) keys.push(u);
    }
    if (keys.length > 6) return { ok: false, error: "At most six keys besides the modifiers." };
    return { ok: true, mods, keys };
  }

  // The keyboard states for a parsed shortcut. The modifiers are pressed one
  // by one, then the keys, then everything is released.
  function shortcutSteps(parsed) {
    const steps = [];
    let mods = 0;
    const keys = [];
    for (const bit of parsed.mods) {
      mods |= bit;
      steps.push({ mods, keys: keys.slice() });
    }
    for (const u of parsed.keys) {
      keys.push(u);
      steps.push({ mods, keys: keys.slice() });
    }
    steps.push({ mods: 0, keys: [] });
    return steps;
  }

  // The board refuses these states (docs/keys-protocol.md section 4). The page
  // refuses them first and points to the guarded actions instead.
  function blockedReason(mods, keys) {
    const ctrl = (mods & 0x11) !== 0;
    const alt = (mods & 0x44) !== 0;
    if (ctrl && alt && (keys.includes(0x4c) || keys.includes(0x63))) {
      return "Control + Alt + Delete is blocked here. Use the Control + Alt + Delete row under Guarded actions.";
    }
    if (alt && keys.includes(0x46)) {
      return "Alt + Print Screen is blocked here, since it is SysRq on linux. Use the SysRq row under Guarded actions.";
    }
    if (keys.includes(0x66)) {
      return "The power key is blocked here. Use the System power key row under Guarded actions.";
    }
    return null;
  }

  // Maps a pointer position to 0..32767 on each axis of the target screen.
  // rect is the image element's box ({ left, top, width, height }). The
  // picture is drawn with object-fit contain, so it may have bars on two
  // sides inside that box; nw and nh are the picture's natural size. A
  // position outside the picture is clamped to its edge and has inside false.
  const ABS_MAX = 32767;
  function mapToAbs(px, py, rect, nw, nh) {
    let dw = rect.width;
    let dh = rect.height;
    if (nw > 0 && nh > 0 && rect.width > 0 && rect.height > 0) {
      const scale = Math.min(rect.width / nw, rect.height / nh);
      dw = nw * scale;
      dh = nh * scale;
    }
    if (!(dw > 0) || !(dh > 0)) return { x: 0, y: 0, inside: false };
    const left = rect.left + (rect.width - dw) / 2;
    const top = rect.top + (rect.height - dh) / 2;
    const fx = (px - left) / dw;
    const fy = (py - top) / dh;
    const inside = fx >= 0 && fx <= 1 && fy >= 0 && fy <= 1;
    const cx = Math.min(1, Math.max(0, fx));
    const cy = Math.min(1, Math.max(0, fy));
    return { x: Math.round(cx * ABS_MAX), y: Math.round(cy * ABS_MAX), inside };
  }

  // Collects wheel deltas until they make whole steps. One step is one notch
  // of a usual mouse wheel: 100 pixels, 3 lines or one page. A change of
  // direction drops the part collected so far. add() returns the whole steps
  // ready to send, with v positive for up (the contract) and h positive for
  // right, both within -127..127.
  const PIXELS_PER_STEP = 100;
  const LINES_PER_STEP = 3;

  function toSteps(delta, mode) {
    if (mode === 1) return delta / LINES_PER_STEP;
    if (mode === 2) return delta;
    return delta / PIXELS_PER_STEP;
  }

  // "|| 0" turns a negative zero into 0.
  function clampStep(n) {
    return Math.max(-127, Math.min(127, n)) || 0;
  }

  function WheelCollector() {
    this.v = 0;
    this.h = 0;
  }

  function collect(rest, add) {
    if (add === 0) return [rest, 0];
    if ((rest > 0 && add < 0) || (rest < 0 && add > 0)) rest = 0;
    rest += add;
    const whole = rest > 0 ? Math.floor(rest + 1e-9) : Math.ceil(rest - 1e-9);
    return [rest - whole, whole];
  }

  WheelCollector.prototype.add = function (dx, dy, mode) {
    // The browser's deltaY is positive when scrolling down.
    const [rv, wv] = collect(this.v, -toSteps(dy || 0, mode));
    const [rh, wh] = collect(this.h, toSteps(dx || 0, mode));
    this.v = rv;
    this.h = rh;
    return { v: clampStep(wv), h: clampStep(wh) };
  };

  WheelCollector.prototype.reset = function () {
    this.v = 0;
    this.h = 0;
  };

  return {
    CODES, MODS, usageName, describe, parseShortcut, shortcutSteps,
    blockedReason, mapToAbs, ABS_MAX, WheelCollector, clampStep,
  };
});
