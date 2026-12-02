package meshtastic

import (
	"encoding/binary"
	"errors"
	"io"
)

const (
	start1     = 0x94
	start2     = 0xC3
	maxPayload = 512 // firmware caps stream frames well below this
)

// ErrFrameTooLarge guards against a corrupted length field.
var ErrFrameTooLarge = errors.New("meshtastic: frame too large")

// crc16CCITT implements CRC-16/CCITT-FALSE (poly 0x1021, init 0xFFFF),
// the checksum Meshtastic's StreamString appends to each frame.
func crc16CCITT(data []byte) uint16 {
	crc := uint16(0xFFFF)
	for _, b := range data {
		crc ^= uint16(b) << 8
		for i := 0; i < 8; i++ {
			if crc&0x8000 != 0 {
				crc = (crc << 1) ^ 0x1021
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// encodeFrame wraps a protobuf payload in the 0x94C3 stream framing.
func encodeFrame(payload []byte) ([]byte, error) {
	if len(payload) > maxPayload {
		return nil, ErrFrameTooLarge
	}
	n := len(payload)
	out := make([]byte, 0, 4+n)
	out = append(out, start1, start2, byte(n>>8), byte(n))
	out = append(out, payload...)
	return out, nil
}

// frameDecoder extracts 0x94C3 frames from a byte stream,
// resynchronizing on garbage (boot logs, stray bytes, partial frames).
//
// Nodes that mirror their debug console onto the same UART (e.g. the
// ThinkNode M5 over its USB-UART bridge) interleave ANSI log text with
// the protobuf stream. Log bytes can accidentally spell 0x94 0xC3 with
// a plausible length, and trusting that false header swallows one or
// more REAL frames that follow it — the observed symptom is a config
// handshake that never completes on exactly those nodes. When a
// validate hook is set, a payload that fails it is discarded and the
// scan restarts two bytes in (past the bogus header) instead of
// consuming the whole declared length.
type frameDecoder struct {
	r        io.Reader
	buf      []byte
	validate func([]byte) bool
}

func newFrameDecoder(r io.Reader) *frameDecoder {
	return &frameDecoder{r: r}
}

// next returns the payload of the next well-formed frame.
func (d *frameDecoder) next() ([]byte, error) {
	tmp := make([]byte, 256)
	for {
		// resync to start1
		for len(d.buf) < 2 || d.buf[0] != start1 || d.buf[1] != start2 {
			if len(d.buf) > 0 {
				d.buf = d.buf[1:]
				continue
			}
			n, err := d.r.Read(tmp)
			if err != nil {
				return nil, err
			}
			d.buf = append(d.buf, tmp[:n]...)
		}
		// need fixed header: 4 bytes
		for len(d.buf) < 4 {
			n, err := d.r.Read(tmp)
			if err != nil {
				return nil, err
			}
			d.buf = append(d.buf, tmp[:n]...)
		}
		n := binary.BigEndian.Uint16(d.buf[2:4])
		if n > maxPayload {
			d.buf = d.buf[1:] // false start; resync
			continue
		}
		// need header + payload
		for uint16(len(d.buf)) < 4+n {
			rd, err := d.r.Read(tmp)
			if err != nil {
				return nil, err
			}
			d.buf = append(d.buf, tmp[:rd]...)
		}
		payload := append([]byte{}, d.buf[4:4+int(n)]...)
		if d.validate != nil && !d.validate(payload) {
			// False header from log garbage: advance a single byte and
			// rescan — a real frame's header may hide inside the
			// region this bogus one claimed.
			d.buf = d.buf[1:]
			continue
		}
		d.buf = d.buf[4+int(n):]
		return payload, nil
	}
}

// DecodeOne is exported for tests: decode exactly one frame from r.
func DecodeOne(r io.Reader) ([]byte, error) { return newFrameDecoder(r).next() }

// EncodeOne is exported for tests.
func EncodeOne(payload []byte) ([]byte, error) { return encodeFrame(payload) }
