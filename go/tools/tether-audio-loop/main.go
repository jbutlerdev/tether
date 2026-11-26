// tether-audio-loop — voice-path self-test: synthesise speech with the
// lab Kokoro TTS, transcribe it back with the lab Parakeet STT, and
// report how close the round trip came.
//
// This exercises exactly the clients tetherd uses in production
// (internal/tts.KokoroHTTP + internal/stt.ParakeetHTTP), so it validates
// the voice legs of the bridge pipeline end to end without a radio, a
// board, or the network path from smol — only the two lab services.
//
// Usage:
//
//	go run ./tools/tether-audio-loop \
//	  -tts http://10.10.199.51:8766 \
//	  -stt http://10.10.199.51:5093 \
//	  -text "tether end to end test one two three" \
//	  -expect "tether"
//
// Exit code 0 = transcript contains -expect (if given) and no error;
// 1 otherwise. -out also writes the synthesised audio as a 16-bit PCM
// WAV for eyeballing with any player.
package main

import (
	"context"
	"encoding/binary"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/jbutlerdev/tether/go/internal/stt"
	"github.com/jbutlerdev/tether/go/internal/tts"
)

func main() {
	var (
		ttsURL  = flag.String("tts", "http://10.10.199.51:8766", "Kokoro TTS base URL")
		sttURL  = flag.String("stt", "http://10.10.199.51:5093", "Parakeet STT base URL")
		text    = flag.String("text", "tether end to end test one two three", "text to synthesise")
		voice   = flag.String("voice", "af_heart", "Kokoro voice id")
		expect  = flag.String("expect", "", "substring the transcript must contain (empty = just report)")
		outPath = flag.String("out", "", "optional: write synthesised audio to this WAV path")
		timeout = flag.Duration("timeout", 60*time.Second, "overall timeout")
	)
	flag.Parse()

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	synth, err := tts.NewKokoroHTTP(tts.KokoroHTTPConfig{URL: *ttsURL, Voice: *voice})
	if err != nil {
		fmt.Fprintf(os.Stderr, "tts: %v\n", err)
		os.Exit(1)
	}

	pcm, rate, err := synth.Synthesize(ctx, *text)
	if err != nil {
		fmt.Fprintf(os.Stderr, "synthesize: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("synth: %d samples @ %d Hz (%.2f s) from %s\n",
		len(pcm), rate, float64(len(pcm))/float64(rate), *ttsURL)

	if *outPath != "" {
		if err := writeWAV(*outPath, pcm, rate); err != nil {
			fmt.Fprintf(os.Stderr, "wav: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("wav:   %s\n", *outPath)
	}

	trans, err := stt.NewParakeetHTTP(stt.ParakeetHTTPConfig{URL: *sttURL})
	if err != nil {
		fmt.Fprintf(os.Stderr, "stt: %v\n", err)
		os.Exit(1)
	}
	got, err := trans.Transcribe(ctx, pcm, rate)
	if err != nil {
		fmt.Fprintf(os.Stderr, "transcribe: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("stt:   %q from %s\n", got, *sttURL)

	if *expect != "" {
		if !strings.Contains(strings.ToLower(got), strings.ToLower(*expect)) {
			fmt.Printf("FAIL: transcript missing %q\n", *expect)
			os.Exit(1)
		}
		fmt.Printf("PASS: transcript contains %q\n", *expect)
	}
}

// writeWAV emits a 16-bit mono PCM WAV — the same shape the bridge puts
// on the wire, so the file also doubles as a manual test asset.
func writeWAV(path string, pcm []float32, rate int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()

	dataLen := uint32(len(pcm) * 2)
	hdr := make([]byte, 44)
	copy(hdr[0:], "RIFF")
	binary.LittleEndian.PutUint32(hdr[4:], 36+dataLen)
	copy(hdr[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(hdr[16:], 16)
	binary.LittleEndian.PutUint16(hdr[20:], 1) // PCM
	binary.LittleEndian.PutUint16(hdr[22:], 1) // mono
	binary.LittleEndian.PutUint32(hdr[24:], uint32(rate))
	binary.LittleEndian.PutUint32(hdr[28:], uint32(rate*2))
	binary.LittleEndian.PutUint16(hdr[32:], 2)
	binary.LittleEndian.PutUint16(hdr[34:], 16)
	copy(hdr[36:], "data")
	binary.LittleEndian.PutUint32(hdr[40:], dataLen)
	if _, err := f.Write(hdr); err != nil {
		return err
	}
	buf := make([]byte, 2)
	for _, s := range pcm {
		v := int32(s * 32767)
		if v > 32767 {
			v = 32767
		}
		if v < -32768 {
			v = -32768
		}
		binary.LittleEndian.PutUint16(buf, uint16(int16(v)))
		if _, err := f.Write(buf); err != nil {
			return err
		}
	}
	return nil
}
