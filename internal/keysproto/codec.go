// Package keysproto is the KVM side of the keys board serial protocol in
// docs/keys-protocol.md: the frame codec, typed requests and replies, the
// blocked input tables and a stop and wait client.
package keysproto

import (
	"errors"
	"fmt"
)

// Frame limits from section 1.
const (
	MaxPayload    = 28
	MaxFrame      = 32 // type, seq, payload and crc before encoding
	minFrame      = 4  // type, seq and crc
	MaxCollect    = 40 // receiver drops a run longer than this without 0x00
	maxEncodedLen = MaxFrame + MaxFrame/254 + 1
)

// Decode errors. A receiver stays silent on all of them.
var (
	ErrCOBS   = errors.New("keysproto: bad COBS code")
	ErrLength = errors.New("keysproto: bad frame length")
	ErrCRC    = errors.New("keysproto: bad crc")
)

// CRC16 is CRC-16/CCITT-FALSE: polynomial 0x1021, start 0xFFFF, no
// reflection, no final XOR.
func CRC16(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for range 8 {
			if crc&0x8000 != 0 {
				crc = crc<<1 ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// COBSEncode encodes src. The result holds no 0x00 and has no delimiter.
func COBSEncode(src []byte) []byte {
	dst := make([]byte, 1, len(src)+len(src)/254+2)
	codeIdx, code := 0, byte(1)
	for _, b := range src {
		if b == 0 {
			dst[codeIdx] = code
			codeIdx, code = len(dst), 1
			dst = append(dst, 0)
			continue
		}
		dst = append(dst, b)
		code++
		if code == 0xFF {
			dst[codeIdx] = code
			codeIdx, code = len(dst), 1
			dst = append(dst, 0)
		}
	}
	dst[codeIdx] = code
	return dst
}

// COBSDecode decodes one encoded frame given without its delimiter.
func COBSDecode(src []byte) ([]byte, error) {
	dst := make([]byte, 0, len(src))
	for i := 0; i < len(src); {
		code := src[i]
		if code == 0 {
			return nil, ErrCOBS
		}
		i++
		end := i + int(code) - 1
		if end > len(src) {
			return nil, ErrCOBS
		}
		for ; i < end; i++ {
			if src[i] == 0 {
				return nil, ErrCOBS
			}
			dst = append(dst, src[i])
		}
		if code != 0xFF && i < len(src) {
			dst = append(dst, 0)
		}
	}
	return dst, nil
}

// Frame is a frame before encoding, without its crc.
type Frame struct {
	Type    Type
	Seq     byte
	Payload []byte
}

// Raw returns type, seq, payload and the crc (low byte first).
func (f Frame) Raw() ([]byte, error) {
	if len(f.Payload) > MaxPayload {
		return nil, fmt.Errorf("keysproto: payload of %d bytes, at most %d", len(f.Payload), MaxPayload)
	}
	raw := make([]byte, 0, len(f.Payload)+4)
	raw = append(raw, byte(f.Type), f.Seq)
	raw = append(raw, f.Payload...)
	crc := CRC16(raw)
	return append(raw, byte(crc), byte(crc>>8)), nil
}

// Encode returns the bytes on the wire, ending in the 0x00 delimiter.
func (f Frame) Encode() ([]byte, error) {
	raw, err := f.Raw()
	if err != nil {
		return nil, err
	}
	return append(COBSEncode(raw), 0), nil
}

// ParseRaw checks a frame before encoding (with its crc) and splits it.
// It does not judge the type.
func ParseRaw(raw []byte) (Frame, error) {
	if len(raw) < minFrame || len(raw) > MaxFrame {
		return Frame{}, ErrLength
	}
	n := len(raw) - 2
	if CRC16(raw[:n]) != uint16(raw[n])|uint16(raw[n+1])<<8 {
		return Frame{}, ErrCRC
	}
	return Frame{Type: Type(raw[0]), Seq: raw[1], Payload: append([]byte(nil), raw[2:n]...)}, nil
}

// Decode reads one encoded frame given without its 0x00 delimiter. A
// trailing delimiter is tolerated.
func Decode(enc []byte) (Frame, error) {
	if len(enc) > 0 && enc[len(enc)-1] == 0 {
		enc = enc[:len(enc)-1]
	}
	if len(enc) > maxEncodedLen {
		return Frame{}, ErrLength
	}
	raw, err := COBSDecode(enc)
	if err != nil {
		return Frame{}, err
	}
	return ParseRaw(raw)
}

// Splitter cuts a byte stream at 0x00 delimiters. A run of more than
// MaxCollect bytes is dropped up to and including the next 0x00.
type Splitter struct {
	buf      []byte
	overflow bool
}

// Push adds one byte. It returns a complete encoded frame (without the
// delimiter) when b ends one.
func (s *Splitter) Push(b byte) ([]byte, bool) {
	if b == 0 {
		if s.overflow {
			s.overflow = false
			s.buf = s.buf[:0]
			return nil, false
		}
		if len(s.buf) == 0 {
			return nil, false
		}
		f := append([]byte(nil), s.buf...)
		s.buf = s.buf[:0]
		return f, true
	}
	if s.overflow {
		return nil, false
	}
	s.buf = append(s.buf, b)
	if len(s.buf) > MaxCollect {
		s.overflow = true
		s.buf = s.buf[:0]
	}
	return nil, false
}

// Write pushes every byte of p and returns the complete frames.
func (s *Splitter) Write(p []byte) [][]byte {
	var out [][]byte
	for _, b := range p {
		if f, ok := s.Push(b); ok {
			out = append(out, f)
		}
	}
	return out
}
