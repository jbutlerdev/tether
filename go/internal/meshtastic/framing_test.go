package meshtastic

import (
	"bytes"
	"testing"
)

// TestDecoderResyncsFromFalseHeader reproduces the ThinkNode USB-UART
// failure: the node's debug console shares the stream, and log bytes
// that happen to spell 94c3 with a plausible length must NOT swallow
// the real frame that follows them.
func TestDecoderResyncsFromFalseHeader(t *testing.T) {
	good := []byte{0x08, 0x01, 0x10, 0x07} // any payload the validator accepts
	goodFrame, err := EncodeOne(good)
	if err != nil {
		t.Fatal(err)
	}
	// Fake header declaring a large payload that contains the REAL frame.
	fake := []byte{0x94, 0xC3, 0x00, byte(4 + len(goodFrame))}
	stream := append(append([]byte("DEBUG| junk "), fake...), goodFrame...)
	stream = append(stream, make([]byte, 64)...) // tail: real UARTs never EOF mid-log

	dec := newFrameDecoder(bytes.NewReader(stream))
	dec.validate = func(b []byte) bool { return bytes.Equal(b, good) }
	got, err := dec.next()
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if !bytes.Equal(got, good) {
		t.Fatalf("got %x, want %x", got, good)
	}
}
