// tether-probe — raw want_config probe replicating the winning python
// sequence (open -> settle -> dtr low/high edge -> send) byte for byte.
package main

import (
	"fmt"
	"os"
	"time"

	"github.com/jbutlerdev/tether/go/internal/serial"
)

func main() {
	p, err := serial.OpenSerialPort("/dev/ttyACM1", 115200)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer p.Close()
	if ds, ok := p.(interface {
		SetDTR(bool) error
		SetRTS(bool) error
	}); ok {
		_ = ds.SetRTS(false)
		_ = ds.SetDTR(false)
		time.Sleep(800 * time.Millisecond)
		_ = ds.SetDTR(true)
	} else {
		fmt.Println("no dtr control!")
	}
	buf := make([]byte, 4096)
	// drain
	for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); {
		p.Read(buf)
	}
	frame := []byte{0x94, 0xC3, 0x00, 0x03, 0x18, 0x88, 0x0A}
	p.Write(frame)
	total := 0
	frames := 0
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); {
		n, err := p.Read(buf)
		if n > 0 {
			total += n
			for i := 0; i+1 < n; i++ {
				if buf[i] == 0x94 && buf[i+1] == 0xC3 {
					frames++
				}
			}
		}
		if err != nil {
			fmt.Println("read err:", err)
			break
		}
	}
	fmt.Printf("bytes=%d frames=%d\n", total, frames)
}
