// Package web holds the embedded page and its vendored scripts.
package web

import "embed"

// FS holds every file the page needs. Nothing is fetched from elsewhere.
//
//go:embed index.html app.js keys.js keys-map.js keys-stats.js picture.js logs.html logs.js style.css vendor/xterm.js vendor/xterm.css vendor/addon-fit.js
var FS embed.FS
