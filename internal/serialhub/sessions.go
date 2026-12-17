package serialhub

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"syscall"
	"time"
)

// The serial history is kept as one file per run of the target, the machine
// on the far end of the port. A file has no size limit. The recorder knows no
// operating system. A run is bounded in two ways:
//
//   - Power reports (Hub.SetPower) from a hardware signal such as the power
//     LED of the target. They work with any target and come first.
//   - Marks: optional text patterns given in the configuration, for a target
//     whose console text is known. With no marks set, text never splits the
//     history.
//
// The notes the hub writes into a file all carry the text "[neokvm: ". The
// notes that also show in the live console are wrapped by consoleNote.

// Marks are optional text patterns that bound one run of the target.
type Marks struct {
	Start []*regexp.Regexp // a line that begins a run, such as the first line of a boot
	End   []*regexp.Regexp // a line the target prints when it switches off
}

// start returns where a start mark begins in line, or -1.
func (m Marks) start(line []byte) int {
	for _, re := range m.Start {
		if loc := re.FindIndex(line); loc != nil {
			return loc[0]
		}
	}
	return -1
}

func (m Marks) end(line []byte) bool {
	for _, re := range m.End {
		if re.Match(line) {
			return true
		}
	}
	return false
}

// MinFree is the free space kept on the disk that holds the history. Below
// it recording pauses, so the history can never fill the disk of the machine
// it runs on. Recording resumes by itself when space is free again.
var MinFree int64 = 1 << 30

const (
	maxLine     = 4096             // longer lines are stored but not inspected
	spaceEvery  = 1 << 20          // bytes written between free space checks
	pauseRetry  = 30 * time.Second // how often a paused recorder checks again
	inputQuiet  = 3 * time.Second  // a mark this soon after typed input is command output
	preambleMax = 64 << 10         // a first start mark this near the top of a file belongs to that file
	heldText    = 16               // printable bytes after a log ended that start the next log
	heldMax     = 4096             // held bytes that start the next log whatever they are
	sessionGlob = "serial-*.log"
	eventsName  = "events.log"
	stampLayout = "20060102-150405"
)

var (
	sessionNameRe = regexp.MustCompile(`^serial-\d{8}-\d{6}\.log$`)
	endNote       = []byte("[neokvm: log ended ")
)

// SessionInfo describes one history file.
type SessionInfo struct {
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
	Current  bool      `json:"current"`
}

// sessionLog writes the history files. Hub.mu guards it.
type sessionLog struct {
	dir  string
	f    *os.File
	name string
	size int64

	line     []byte // the unfinished line at the end of the file
	lineOff  int64  // where that line starts in the file
	lineLong bool   // the line passed maxLine, it is not inspected

	held      []byte // output after a log ended, kept until text arrives
	heldNoted bool   // the journal already has a line about held

	marks  Marks
	marked bool // a start mark in this file starts a new one
	ended  bool // the target switched off, the next output starts a new file

	events *os.File // journal of log starts and ends, power reports and control line changes

	paused     bool
	why        string
	lastCheck  time.Time
	sinceCheck int64
}

// openSessionLog opens the newest history file in dir for appending and
// returns the end of it for the replay history. With no file yet, the first
// one is made when the first output arrives.
func openSessionLog(dir string) (*sessionLog, []byte, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, err
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return nil, nil, err
	}
	if !fi.IsDir() {
		return nil, nil, errors.New("not a directory")
	}
	ev, err := os.OpenFile(filepath.Join(dir, eventsName), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, err
	}
	s := &sessionLog{dir: dir, events: ev}
	names := sessionNames(dir)
	if len(names) == 0 {
		return s, nil, nil
	}
	name := names[len(names)-1]
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		ev.Close()
		return nil, nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		ev.Close()
		return nil, nil, err
	}
	size := st.Size()
	off := size - int64(RingSize)
	if off < 0 {
		off = 0
	}
	tail := make([]byte, size-off)
	if _, err := f.ReadAt(tail, off); err != nil && err != io.EOF {
		f.Close()
		ev.Close()
		return nil, nil, err
	}
	s.f, s.name, s.size, s.lineOff = f, name, size, size
	s.marked = true
	last := bytes.TrimRight(tail, "\r\n")
	if i := bytes.LastIndexByte(last, '\n'); i >= 0 {
		last = last[i+1:]
	}
	s.ended = bytes.HasPrefix(last, endNote)
	return s, tail, nil
}

// sessionNames lists the history files in dir, oldest first.
func sessionNames(dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, sessionGlob))
	var names []string
	for _, p := range m {
		if n := filepath.Base(p); sessionNameRe.MatchString(n) {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	return names
}

func freeBytes(dir string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

// write records output. own marks text the hub made itself: it is added to an
// open file but never starts one. typed is true when a client sent input to
// the port a moment ago.
func (s *sessionLog) write(data []byte, own bool, now time.Time, typed bool) {
	if own && (s.f == nil || s.ended) {
		return
	}
	if s.paused {
		if now.Sub(s.lastCheck) < pauseRetry {
			return
		}
		s.checkSpace(now)
		if s.paused {
			return
		}
		// Output was dropped while paused: the line in progress is not whole.
		s.line, s.lineLong, s.lineOff = s.line[:0], true, s.size
		s.note(now, "recording resumed", "output while it was paused is missing")
	}
	if s.ended {
		// A port that loses power sends stray bytes. They must not start the
		// log of the next run, so output is kept until it looks like text.
		s.held = append(s.held, data...)
		if printable(s.held) < heldText && len(s.held) < heldMax {
			if !s.heldNoted {
				s.heldNoted = true
				n := len(s.held)
				if n > 16 {
					n = 16
				}
				s.event(now, fmt.Sprintf("output after the log ended kept back until text arrives, first bytes: % x", s.held[:n]))
			}
			return
		}
		data, s.held, s.heldNoted = s.held, nil, false
	}
	for len(data) > 0 {
		seg := data
		i := bytes.IndexByte(data, '\n')
		if i >= 0 {
			seg = data[:i+1]
		}
		data = data[len(seg):]
		if s.f == nil || s.ended {
			reason := "first output"
			if s.ended {
				reason = "first output after the last log ended"
			}
			if !s.start(now, reason) {
				return
			}
		}
		s.append(seg, now)
		if s.paused {
			return
		}
		if !s.lineLong {
			if len(s.line)+len(seg) > maxLine {
				s.lineLong, s.line = true, s.line[:0]
			} else {
				s.line = append(s.line, seg...)
			}
		}
		if i >= 0 {
			s.lineDone(now, typed)
		}
	}
}

// printable counts the bytes of b that are printable ASCII.
func printable(b []byte) int {
	n := 0
	for _, c := range b {
		if c >= 0x20 && c <= 0x7e {
			n++
		}
	}
	return n
}

// lineDone inspects the line that just ended for a configured mark. A mark
// printed right after a client typed is command output and is ignored.
func (s *sessionLog) lineDone(now time.Time, typed bool) {
	line, long, off := s.line, s.lineLong, s.lineOff
	s.line, s.lineLong, s.lineOff = s.line[:0], false, s.size
	if long || typed || s.f == nil {
		return
	}
	if m := s.marks.start(line); m >= 0 {
		cut := off + int64(m)
		if s.marked || cut > preambleMax {
			// A new run: its first line moves from the old file to a new one.
			rest := append([]byte(nil), line[m:]...)
			if err := s.f.Truncate(cut); err != nil {
				return
			}
			s.size = cut
			s.note(now, "log ended", "start mark matched")
			if !s.start(now, "start mark matched") {
				return
			}
			s.append(rest, now)
			s.lineOff = s.size
		}
		s.marked = true
		return
	}
	if s.marks.end(line) {
		s.note(now, "log ended", "end mark matched")
		s.ended = true
	}
}

// power takes a power report from a hardware signal. Off ends the current
// log, on starts the next one.
func (s *sessionLog) power(on bool, source string, now time.Time) {
	if !on {
		s.event(now, "power off reported by "+source)
		if s.f != nil && !s.ended {
			s.note(now, "log ended", "power off reported by "+source)
			s.ended = true
		}
		return
	}
	s.event(now, "power on reported by "+source)
	if s.f != nil && !s.ended {
		return
	}
	if !s.start(now, "power on reported by "+source) {
		return
	}
	if held := s.held; len(held) > 0 {
		s.held, s.heldNoted = nil, false
		s.write(held, false, now, false)
	}
}

// start closes the current file and makes the next one.
func (s *sessionLog) start(now time.Time, reason string) bool {
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	s.checkSpace(now)
	if s.paused {
		return false
	}
	for i := 0; i < 120; i++ {
		name := "serial-" + now.Add(time.Duration(i)*time.Second).Format(stampLayout) + ".log"
		f, err := os.OpenFile(filepath.Join(s.dir, name), os.O_RDWR|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			s.pause(now, err.Error())
			return false
		}
		s.f, s.name, s.size = f, name, 0
		s.line, s.lineLong, s.lineOff = s.line[:0], false, 0
		s.marked, s.ended = false, false
		s.event(now, "log started "+name+": "+reason)
		head := fmt.Sprintf("[neokvm: log started %s: %s]\r\n", now.Format(time.RFC3339), reason)
		if n, err := f.WriteString(head); err == nil {
			s.size, s.lineOff = int64(n), int64(n)
		}
		return true
	}
	s.pause(now, "no free file name")
	return false
}

func (s *sessionLog) append(p []byte, now time.Time) {
	if s.f == nil {
		return
	}
	n, err := s.f.Write(p)
	s.size += int64(n)
	if err != nil {
		s.pause(now, err.Error())
		return
	}
	s.sinceCheck += int64(n)
	if s.sinceCheck >= spaceEvery {
		s.checkSpace(now)
	}
}

// note writes one line of the hub's own into the file.
func (s *sessionLog) note(now time.Time, what, why string) {
	if s.f == nil {
		return
	}
	n, _ := fmt.Fprintf(s.f, "\r\n[neokvm: %s %s: %s]\r\n", what, now.Format(time.RFC3339), why)
	s.event(now, what+" "+s.name+": "+why)
	s.size += int64(n)
	s.line, s.lineLong, s.lineOff = s.line[:0], false, s.size
}

func (s *sessionLog) checkSpace(now time.Time) {
	s.lastCheck, s.sinceCheck = now, 0
	free, err := freeBytes(s.dir)
	switch {
	case err != nil:
		s.pause(now, err.Error())
	case free < MinFree:
		s.pause(now, fmt.Sprintf("disk space low, %d MiB free", free>>20))
	default:
		s.paused, s.why = false, ""
	}
}

func (s *sessionLog) pause(now time.Time, why string) {
	if !s.paused && s.f != nil {
		// Best effort: the note is small and may be the last thing that fits.
		n, _ := fmt.Fprintf(s.f, "\r\n[neokvm: recording paused %s: %s]\r\n", now.Format(time.RFC3339), why)
		s.size += int64(n)
	}
	if !s.paused {
		s.event(now, "recording paused: "+why)
	}
	s.paused, s.why, s.lastCheck = true, why, now
}

func (s *sessionLog) close() {
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
	if s.events != nil {
		s.events.Close()
		s.events = nil
	}
}

// event adds one line to the journal. The journal is separate from the logs
// so that the logs hold what the port printed and little else.
func (s *sessionLog) event(now time.Time, text string) {
	if s.events != nil {
		fmt.Fprintf(s.events, "%s %s\n", now.Format(time.RFC3339), text)
	}
}

// EnableHistory keeps everything the port prints in dir, one file per run of
// the target, with no size limit, and loads the end of the newest file as
// the replay history, so the history survives a restart of this server. marks
// may be empty. Call it before the first client joins.
func (h *Hub) EnableHistory(dir string, marks Marks) error {
	s, tail, err := openSessionLog(dir)
	if err != nil {
		return err
	}
	s.marks = marks
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ring.Reset()
	h.ring.Write(tail)
	h.slog = s
	h.notify()
	return nil
}

// SetPower reports the power state of the target as seen by a hardware
// signal, such as its power LED. source names the signal for the journal.
// Off ends the current log and on starts the next one, whatever the target
// runs.
func (h *Hub) SetPower(on bool, source string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.slog != nil {
		h.slog.power(on, source, h.now())
		h.notify()
	}
}

// LogDir returns the history directory, or "" when history is off.
func (h *Hub) LogDir() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.slog == nil {
		return ""
	}
	return h.slog.dir
}

// LogState describes the recorder in a few words for the status page.
func (h *Hub) LogState() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.slog
	switch {
	case s == nil:
		return "history off"
	case s.paused:
		return "history paused: " + s.why
	case s.f == nil:
		return "history on, no output yet"
	case s.ended:
		return "history: " + s.name + " ended, waiting for the next power on"
	}
	return "history: " + s.name
}

// Sessions lists the history files, newest first.
func (h *Hub) Sessions() []SessionInfo {
	h.mu.Lock()
	var dir, cur string
	if h.slog != nil {
		dir, cur = h.slog.dir, h.slog.name
	}
	h.mu.Unlock()
	out := []SessionInfo{}
	if dir == "" {
		return out
	}
	names := sessionNames(dir)
	for i := len(names) - 1; i >= 0; i-- {
		fi, err := os.Stat(filepath.Join(dir, names[i]))
		if err != nil {
			continue
		}
		out = append(out, SessionInfo{Name: names[i], Size: fi.Size(), Modified: fi.ModTime(), Current: names[i] == cur})
	}
	return out
}

// EventsFile returns the path of the event journal, or "" when history is off.
func (h *Hub) EventsFile() string {
	dir := h.LogDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, eventsName)
}

// SessionFile returns the path of one history file. An empty name means the
// newest. Only names of the form the hub itself makes are accepted.
func (h *Hub) SessionFile(name string) (string, bool) {
	dir := h.LogDir()
	if dir == "" {
		return "", false
	}
	if name == "" {
		names := sessionNames(dir)
		if len(names) == 0 {
			return "", false
		}
		name = names[len(names)-1]
	}
	if !sessionNameRe.MatchString(name) {
		return "", false
	}
	p := filepath.Join(dir, name)
	if fi, err := os.Stat(p); err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	return p, true
}
