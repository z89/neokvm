package keysproto

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func hx(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestCRCCheckValue(t *testing.T) {
	if got := CRC16([]byte("123456789")); got != 0x29B1 {
		t.Fatalf("CRC16 check = %#04x, want 0x29B1", got)
	}
}

// section8 is the table in section 8 of docs/keys-protocol.md.
var section8 = []struct {
	name   string
	build  func() Frame
	raw    string
	onWire string
}{
	{"HELLO seq 0", func() Frame { return reqFrame(Hello(), 0) }, "02 00 6d 7b", "02 02 03 6d 7b 00"},
	{"PING seq 1", func() Frame { return reqFrame(Ping(), 1) }, "01 01 1f 3e", "05 01 01 1f 3e 00"},
	{"KEYBOARD seq 2", func() Frame {
		r, _ := KeyboardKeys(ModLeftShift, 0x04)
		return reqFrame(r, 2)
	}, "10 02 02 04 00 00 00 00 00 68 a2", "05 10 02 02 04 01 01 01 01 03 68 a2 00"},
	{"KEYBOARD seq 3 blocked", func() Frame {
		r, _ := KeyboardKeys(ModLeftCtrl|ModLeftAlt, UsageDelete)
		return reqFrame(r, 3)
	}, "10 03 05 4c 00 00 00 00 00 ad 9b", "05 10 03 05 4c 01 01 01 01 03 ad 9b 00"},
	{"MOUSE_ABS seq 4", func() Frame { return reqFrame(MouseAbs(16384, 8192), 4) }, "12 04 00 40 00 20 1d 2f", "03 12 04 02 40 04 20 1d 2f 00"},
	{"MOUSE_REL seq 5", func() Frame { return reqFrame(MouseRel(-300, 5), 5) }, "13 05 d4 fe 05 00 77 9c", "06 13 05 d4 fe 05 03 77 9c 00"},
	{"GUARDED seq 6", func() Frame { return reqFrame(Guarded(ActionCtrlAltDel, 0), 6) }, "20 06 01 00 fe c0 07", "04 20 06 01 04 fe c0 07 00"},
	{"REPLY seq 2", func() Frame {
		return Reply{Seq: 2, Status: StatusOK, Flags: FlagConfigured, LEDs: LEDCapsLock, Queued: 1}.Frame()
	}, "80 02 00 01 02 00 01 82 d9", "03 80 02 03 01 02 04 01 82 d9 00"},
	{"REPLY seq 3", func() Frame {
		return Reply{Seq: 3, Status: StatusBlocked, Flags: FlagConfigured}.Frame()
	}, "80 03 01 01 00 00 00 32 48", "05 80 03 01 01 01 01 03 32 48 00"},
	{"REPLY HELLO seq 0", func() Frame {
		return Reply{Seq: 0, Status: StatusOK, Flags: FlagConfigured, HasVersion: true, Version: Version{2, 0, 2}}.Frame()
	}, "80 00 00 01 00 00 00 02 00 02 4e f3", "02 80 01 02 01 01 01 02 02 04 02 4e f3 00"},
}

func reqFrame(r Request, seq byte) Frame { return Frame{Type: r.Type, Seq: seq, Payload: r.Payload} }

func TestSection8Encode(t *testing.T) {
	for _, tc := range section8 {
		f := tc.build()
		raw, err := f.Raw()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if want := hx(t, tc.raw); !bytes.Equal(raw, want) {
			t.Errorf("%s: raw % x, want % x", tc.name, raw, want)
		}
		wire, err := f.Encode()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if want := hx(t, tc.onWire); !bytes.Equal(wire, want) {
			t.Errorf("%s: wire % x, want % x", tc.name, wire, want)
		}
	}
}

func TestSection8Decode(t *testing.T) {
	for _, tc := range section8 {
		wire := hx(t, tc.onWire)
		var sp Splitter
		frames := sp.Write(wire)
		if len(frames) != 1 {
			t.Fatalf("%s: %d frames", tc.name, len(frames))
		}
		raw, err := COBSDecode(frames[0])
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if want := hx(t, tc.raw); !bytes.Equal(raw, want) {
			t.Errorf("%s: decoded % x, want % x", tc.name, raw, want)
		}
		f, err := Decode(frames[0])
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		want := tc.build()
		if f.Type != want.Type || f.Seq != want.Seq || !bytes.Equal(f.Payload, want.Payload) {
			t.Errorf("%s: decoded %+v, want %+v", tc.name, f, want)
		}
		if f.Type == TypeReply {
			r, err := ParseReply(f)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if !bytes.Equal(r.Frame().Payload, want.Payload) {
				t.Errorf("%s: reply round trip % x", tc.name, r.Payload())
			}
		}
	}
	// The reply fields of the three replies.
	r, _ := ParseReply(mustDecode(t, "03 80 02 03 01 02 04 01 82 d9"))
	if r.Seq != 2 || !r.OK() || !r.Flags.Configured() || r.LEDs != LEDCapsLock || r.SOFAge != 0 || r.Queued != 1 || r.HasVersion {
		t.Errorf("reply seq 2: %+v", r)
	}
	r, _ = ParseReply(mustDecode(t, "05 80 03 01 01 01 01 03 32 48"))
	if r.Seq != 3 || r.Status != StatusBlocked || r.Err() == nil || r.Queued != 0 {
		t.Errorf("reply seq 3: %+v", r)
	}
	r, _ = ParseReply(mustDecode(t, "02 80 01 02 01 01 01 02 02 04 02 4e f3"))
	if !r.HasVersion || r.Version != (Version{ProtocolVersion, 0, 2}) || r.Queued != 0 {
		t.Errorf("hello reply: %+v", r)
	}
}

// TestParseReplyLengths covers both layouts of section 7: version 2 with
// queued (5 and 8 bytes) and version 1 without it (4 and 7 bytes).
func TestParseReplyLengths(t *testing.T) {
	for _, tc := range []struct {
		payload     []byte
		queued      byte
		hasVersion  bool
		version     Version
		wantPayload []byte
	}{
		{[]byte{0, 1, 2, 3}, 0, false, Version{}, []byte{0, 1, 2, 3, 0}},
		{[]byte{0, 1, 2, 3, 9}, 9, false, Version{}, []byte{0, 1, 2, 3, 9}},
		{[]byte{0, 1, 0, 0, 1, 0, 1}, 0, true, Version{1, 0, 1}, []byte{0, 1, 0, 0, 0, 1, 0, 1}},
		{[]byte{0, 1, 0, 0, 7, 2, 0, 2}, 7, true, Version{2, 0, 2}, []byte{0, 1, 0, 0, 7, 2, 0, 2}},
	} {
		r, err := ParseReply(Frame{Type: TypeReply, Seq: 4, Payload: tc.payload})
		if err != nil {
			t.Fatalf("% x: %v", tc.payload, err)
		}
		if r.Seq != 4 || r.Status != StatusOK || r.Flags != FlagConfigured || r.Queued != tc.queued ||
			r.HasVersion != tc.hasVersion || r.Version != tc.version {
			t.Errorf("% x: %+v", tc.payload, r)
		}
		if len(tc.payload) <= 5 && (r.LEDs != 2 || r.SOFAge != 3) {
			t.Errorf("% x: leds %d sof_age %d", tc.payload, r.LEDs, r.SOFAge)
		}
		if got := r.Payload(); !bytes.Equal(got, tc.wantPayload) {
			t.Errorf("% x: Payload % x, want % x", tc.payload, got, tc.wantPayload)
		}
	}
	for _, n := range []int{0, 3, 6, 9} {
		if _, err := ParseReply(Frame{Type: TypeReply, Payload: make([]byte, n)}); err == nil {
			t.Errorf("payload of %d bytes accepted", n)
		}
	}
	r := Reply{Status: StatusBusy, Queued: 64}
	if s := r.String(); !strings.Contains(s, "sof_age=0 queued=64") {
		t.Errorf("String %q", s)
	}
}

func mustDecode(t *testing.T, s string) Frame {
	t.Helper()
	f, err := Decode(hx(t, s))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestDecodeRejects(t *testing.T) {
	good := hx(t, "05 01 01 1f 3e")
	bad := append([]byte(nil), good...)
	bad[4] ^= 1
	if _, err := Decode(bad); err != ErrCRC {
		t.Errorf("bad crc: %v", err)
	}
	if _, err := Decode(hx(t, "09 01 01 1f 3e")); err != ErrCOBS {
		t.Errorf("bad cobs: %v", err)
	}
	if _, err := Decode(hx(t, "03 01 01")); err != ErrLength {
		t.Errorf("short: %v", err)
	}
	long := Frame{Type: TypePing, Payload: make([]byte, 29)}
	if _, err := long.Encode(); err == nil {
		t.Error("29 byte payload encoded")
	}
	raw := make([]byte, 33)
	raw[0] = 1
	if _, err := Decode(COBSEncode(raw)); err != ErrLength {
		t.Errorf("33 byte frame: %v", err)
	}
}

func TestSplitterDropsLongRun(t *testing.T) {
	var sp Splitter
	junk := bytes.Repeat([]byte{0x55}, 41)
	stream := append(junk, hx(t, "05 01 01 1f 3e")...) // still the same run
	stream = append(stream, 0)
	stream = append(stream, hx(t, "05 01 01 1f 3e 00")...)
	frames := sp.Write(stream)
	if len(frames) != 1 {
		t.Fatalf("got %d frames, want 1", len(frames))
	}
	if _, err := Decode(frames[0]); err != nil {
		t.Fatal(err)
	}
	// Exactly 40 bytes is kept.
	frames = sp.Write(append(bytes.Repeat([]byte{1}, 40), 0))
	if len(frames) != 1 || len(frames[0]) != 40 {
		t.Fatalf("40 byte run: %d frames", len(frames))
	}
}

func TestCOBSRoundTrip(t *testing.T) {
	for n := 0; n <= 600; n += 7 {
		src := make([]byte, n)
		for i := range src {
			src[i] = byte(i * 31 % 5)
		}
		enc := COBSEncode(src)
		if bytes.IndexByte(enc, 0) >= 0 {
			t.Fatalf("n=%d: zero in encoding", n)
		}
		dec, err := COBSDecode(enc)
		if err != nil || !bytes.Equal(dec, src) {
			t.Fatalf("n=%d: round trip failed: %v", n, err)
		}
	}
}

func TestBlockedTables(t *testing.T) {
	for _, c := range BlockedCases() {
		if !IsBlocked(c.Request) {
			t.Errorf("%s not blocked", c.Name)
		}
	}
	allowed := []struct {
		mods byte
		keys []byte
	}{
		{ModLeftCtrl, []byte{UsageDelete}},
		{ModLeftAlt, []byte{UsageDelete}},
		{ModLeftCtrl | ModLeftShift, []byte{UsageKeypadDelete}},
		{0, []byte{UsagePrintScreen}},
		{ModLeftCtrl, []byte{UsagePrintScreen}},
		{ModLeftCtrl | ModLeftAlt, []byte{0x3B}},
	}
	for _, a := range allowed {
		if IsBlockedKeyboard(a.mods, a.keys) {
			t.Errorf("mods %#x keys % x blocked", a.mods, a.keys)
		}
	}
	if IsBlockedConsumer(0x2F) || IsBlockedConsumer(0x35) || !IsBlockedConsumer(0x32) {
		t.Error("consumer table")
	}
}
