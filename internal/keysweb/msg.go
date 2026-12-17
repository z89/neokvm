package keysweb

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"unicode/utf8"
)

// Error codes of docs/keys-web.md section 4.
const (
	CodeBadMsg      = "BAD_MSG"
	CodeNoControl   = "NO_CONTROL"
	CodeBlocked     = "BLOCKED"
	CodeBadArg      = "BAD_ARG"
	CodeUnsupported = "UNSUPPORTED"
	CodeNotReady    = "NOT_READY"
	CodeBusy        = "BUSY"
	CodeNoLink      = "NO_LINK"
	CodeConfirm     = "CONFIRM"
	CodeChar        = "CHAR"
	CodeStopped     = "STOPPED"
)

// Reasons sent with control false.
const (
	ReasonDrop   = "drop"
	ReasonTaken  = "taken"
	ReasonSilent = "silent"
	ReasonLink   = "link"
	reasonClosed = "closed" // the page itself went away, never sent
)

// MaxText is the longest text job in characters.
const MaxText = 4096

// StateMsg is the state message of section 4.
type StateMsg struct {
	T           string `json:"t"`
	Control     bool   `json:"control"`
	Reason      string `json:"reason,omitempty"`
	Bridge      bool   `json:"bridge"`
	Link        bool   `json:"link"`
	Configured  bool   `json:"configured"`
	Suspended   bool   `json:"suspended"`
	WakeAllowed bool   `json:"wake_allowed"`
	KbdBoot     bool   `json:"kbd_boot"`
	Simple      bool   `json:"simple"`
	Busy        bool   `json:"busy"`
	Num         bool   `json:"num"`
	Caps        bool   `json:"caps"`
	Scroll      bool   `json:"scroll"`
	Mode        int    `json:"mode"`
	Queued      int    `json:"queued"`
	FW          string `json:"fw"`
	Others      int    `json:"others"`
}

// Lag is one delay figure of the stats message, in milliseconds.
type Lag struct {
	N   int     `json:"n"`
	Avg float64 `json:"avg"`
	Max float64 `json:"max"`
}

// StatsMsg is the stats message of section 7.
type StatsMsg struct {
	T     string `json:"t"`
	Kbd   Lag    `json:"kbd"`
	Mouse Lag    `json:"mouse"`
	Lock  Lag    `json:"lock"`
}

// OKMsg is the ok message. N is only sent for text, ID and Queued only
// for a kbd or consumer message that carried an id (section 8).
type OKMsg struct {
	T      string `json:"t"`
	For    string `json:"for"`
	N      *int   `json:"n,omitempty"`
	ID     *int   `json:"id,omitempty"`
	Queued *int   `json:"queued,omitempty"`
}

// ErrMsg is the err message. At is only sent with CHAR, ID only for a
// message that carried an id.
type ErrMsg struct {
	T    string `json:"t"`
	For  string `json:"for"`
	Code string `json:"code"`
	Msg  string `json:"msg"`
	At   *int   `json:"at,omitempty"`
	ID   *int   `json:"id,omitempty"`
}

func okMsg(forT string) []byte {
	b, _ := json.Marshal(OKMsg{T: "ok", For: forT})
	return b
}

func okText(n int) []byte {
	b, _ := json.Marshal(OKMsg{T: "ok", For: "text", N: &n})
	return b
}

func errMsg(forT, code, msg string) []byte { return errID(forT, code, msg, nil) }

// errID is errMsg that repeats the id of the request, when it had one.
func errID(forT, code, msg string, id *int) []byte {
	b, _ := json.Marshal(ErrMsg{T: "err", For: forT, Code: code, Msg: msg, ID: id})
	return b
}

// okDelivered answers a kbd or consumer message with an id (section 8).
func okDelivered(forT string, id, queued int) []byte {
	b, _ := json.Marshal(OKMsg{T: "ok", For: forT, ID: &id, Queued: &queued})
	return b
}

func errChar(at int) []byte {
	b, _ := json.Marshal(ErrMsg{T: "err", For: "text", Code: CodeChar,
		Msg: "The text holds a character with no key in the US layout.", At: &at})
	return b
}

// fields is one decoded page message.
type fields map[string]json.RawMessage

// badMsg is a validation failure, answered BAD_MSG.
type badMsg string

func (e badMsg) Error() string { return string(e) }

func parse(data []byte) (fields, string, error) {
	var f fields
	if err := json.Unmarshal(data, &f); err != nil || f == nil {
		return nil, "", badMsg("The message is not a JSON object.")
	}
	raw, ok := f["t"]
	if !ok {
		return nil, "", badMsg("The message has no t field.")
	}
	var t string
	if isNull(raw) || json.Unmarshal(raw, &t) != nil {
		return nil, "", badMsg("The t field is not a string.")
	}
	return f, t, nil
}

func isNull(raw json.RawMessage) bool { return bytes.Equal(bytes.TrimSpace(raw), []byte("null")) }

// integer reads a whole number from lo to hi.
func (f fields) integer(name string, lo, hi int) (int, error) {
	raw, ok := f[name]
	if !ok {
		return 0, badMsg(fmt.Sprintf("The field %s is missing.", name))
	}
	return rawInt(name, raw, lo, hi)
}

func rawInt(name string, raw json.RawMessage, lo, hi int) (int, error) {
	var v float64
	if isNull(raw) || json.Unmarshal(raw, &v) != nil {
		return 0, badMsg(fmt.Sprintf("The field %s is not a number.", name))
	}
	if v != math.Trunc(v) || v < float64(lo) || v > float64(hi) {
		return 0, badMsg(fmt.Sprintf("The field %s must be a whole number from %d to %d.", name, lo, hi))
	}
	return int(v), nil
}

// optID reads the optional id of kbd and consumer, nil when it is missing.
func (f fields) optID() (*int, error) {
	raw, ok := f["id"]
	if !ok {
		return nil, nil
	}
	v, err := rawInt("id", raw, 0, 1<<30)
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (f fields) str(name string) (string, error) {
	raw, ok := f[name]
	if !ok {
		return "", badMsg(fmt.Sprintf("The field %s is missing.", name))
	}
	var s string
	if isNull(raw) || json.Unmarshal(raw, &s) != nil {
		return "", badMsg(fmt.Sprintf("The field %s is not a string.", name))
	}
	return s, nil
}

// optBool reads an optional boolean, false when it is missing.
func (f fields) optBool(name string) (bool, error) {
	raw, ok := f[name]
	if !ok {
		return false, nil
	}
	var b bool
	if isNull(raw) || json.Unmarshal(raw, &b) != nil {
		return false, badMsg(fmt.Sprintf("The field %s is not true or false.", name))
	}
	return b, nil
}

// keys reads the keys array of kbd: 0 to 6 whole numbers from 0 to 255.
func (f fields) keys() ([6]byte, error) {
	var out [6]byte
	raw, ok := f["keys"]
	if !ok {
		return out, badMsg("The field keys is missing.")
	}
	var list []json.RawMessage
	if isNull(raw) || json.Unmarshal(raw, &list) != nil {
		return out, badMsg("The field keys is not an array.")
	}
	if len(list) > 6 {
		return out, badMsg("The field keys holds more than 6 keys.")
	}
	for i, r := range list {
		v, err := rawInt("keys", r, 0, 255)
		if err != nil {
			return out, err
		}
		out[i] = byte(v)
	}
	return out, nil
}

// text reads the s field of text: 1 to MaxText characters after every
// "\r\n" and then every other "\r" has become "\n".
func (f fields) text() (string, error) {
	s, err := f.str("s")
	if err != nil {
		return "", err
	}
	s = normaliseNewlines(s)
	if n := utf8.RuneCountInString(s); n < 1 || n > MaxText {
		return "", badMsg(fmt.Sprintf("The text must hold 1 to %d characters.", MaxText))
	}
	return s, nil
}

// normaliseNewlines turns "\r\n" into "\n", then any "\r" left into "\n",
// so text pasted from any system types Enter once per line.
func normaliseNewlines(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}
