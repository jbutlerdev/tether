// tether-rawdump — dump raw bytes from a serial port (debug aid).
package main

import (
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jbutlerdev/tether/go/internal/serial"
)

func main() {
	port := flag.String("port", "/dev/ttyACM0", "serial port")
	secs := flag.Int("secs", 20, "capture seconds")
	baud := flag.Int("baud", 115200, "baud")
	flag.Parse()
	p, err := serial.OpenSerialPort(*port, *baud)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer p.Close()
	buf := make([]byte, 4096)
	deadline := time.Now().Add(time.Duration(*secs) * time.Second)
	total := 0
	for time.Now().Before(deadline) {
		n, err := p.Read(buf)
		if n > 0 {
			total += n
			os.Stdout.Write(buf[:n])
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "read:", err)
			break
		}
	}
	fmt.Fprintf(os.Stderr, "\n%d bytes\n", total)
}
