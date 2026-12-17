"use strict";
// Read-only viewer for the serial history. A log has no size limit, so it is
// read one page at a time with HTTP Range requests and never loaded whole.

const PAGE = 1 << 20; // bytes shown at once
const $ = (id) => document.getElementById(id);

const term = new Terminal({
  disableStdin: true,
  cursorBlink: false,
  fontSize: 13,
  fontFamily: "monospace",
  scrollback: 200000,
  theme: { background: "#000000" },
});
const fit = new FitAddon.FitAddon();
term.loadAddon(fit);
term.open($("log-term"));
const refit = () => { try { fit.fit(); } catch (e) { /* not laid out yet */ } };
new ResizeObserver(refit).observe($("log-term"));
refit();

let name = "";
let size = 0; // size of the log at the last read
let off = 0;  // file offset of the first byte shown
let shown = 0;

function human(n) {
  if (n < 1024) return n + " B";
  if (n < 1 << 20) return (n / 1024).toFixed(1) + " KiB";
  if (n < 1 << 30) return (n / (1 << 20)).toFixed(1) + " MiB";
  return (n / (1 << 30)).toFixed(2) + " GiB";
}

async function list(keep) {
  const r = await fetch("/serial/logs", { cache: "no-store" });
  if (!r.ok) { $("log-info").textContent = "serial history is off"; return; }
  const logs = await r.json();
  const pick = $("log-pick");
  pick.textContent = "";
  for (const l of logs) {
    const o = document.createElement("option");
    o.value = l.name;
    o.textContent = l.name + "  " + human(l.size) + "  last output " +
      new Date(l.modified).toLocaleString() + (l.current ? "  (current)" : "");
    pick.appendChild(o);
  }
  if (!logs.length) { $("log-info").textContent = "no logs yet"; return; }
  if (keep && logs.some((l) => l.name === name)) pick.value = name;
  else { name = pick.value; await end(); }
}

// read shows the page that starts at byte `from`. A negative `from` means the
// last page of the log.
async function read(from) {
  if (!name) return;
  const range = from < 0 ? "bytes=-" + PAGE : "bytes=" + from + "-" + (from + PAGE - 1);
  const r = await fetch("/serial/log?name=" + encodeURIComponent(name), {
    cache: "no-store",
    headers: { Range: range },
  });
  term.reset();
  if (r.status === 416) { size = 0; off = 0; shown = 0; info(); return; } // empty log
  if (!r.ok) { $("log-info").textContent = "read failed: " + r.status; return; }
  let buf = new Uint8Array(await r.arrayBuffer());
  const cr = /bytes (\d+)-(\d+)\/(\d+)/.exec(r.headers.get("Content-Range") || "");
  if (cr) { off = +cr[1]; size = +cr[3]; } else { off = 0; size = buf.length; }
  shown = buf.length;
  if (off > 0) { // start on a whole line
    const nl = buf.subarray(0, 8192).indexOf(10);
    if (nl >= 0) buf = buf.subarray(nl + 1);
  }
  term.write(buf, () => { if (from < 0) term.scrollToBottom(); else term.scrollToTop(); });
  $("log-download").href = "/serial/log?name=" + encodeURIComponent(name);
  $("log-download").setAttribute("download", name);
  info();
}

function info() {
  $("log-info").textContent = size
    ? "bytes " + off + " to " + (off + shown) + " of " + size + " (" + human(size) + ")"
    : "empty";
}

const start = () => read(0);
const end = () => read(-1);
const older = () => read(Math.max(0, off - PAGE));
const newer = () => (off + PAGE >= size ? end() : read(off + PAGE));

$("log-pick").onchange = () => { name = $("log-pick").value; end(); };
$("log-start").onclick = start;
$("log-older").onclick = older;
$("log-newer").onclick = newer;
$("log-end").onclick = end;
$("log-refresh").onclick = () => list(true);

list(false);
