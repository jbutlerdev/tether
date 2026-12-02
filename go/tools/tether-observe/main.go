// tether-observe — attach the Meshtastic client to a node's console and
// print every over-the-air packet it forwards (portnum, from, to, snr).
// The console-side truth tool for "did this packet reach the API?".
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	"github.com/jbutlerdev/tether/go/internal/serial"
)

func main() {
	port := flag.String("port", "/dev/ttyACM0", "console (path or tcp://host:port)")
	secs := flag.Int("secs", 60, "observation window")
	flag.Parse()
	c := meshtastic.New(meshtastic.Config{
		OpenPort: func() (meshtastic.Port, error) {
			if hp := strings.TrimPrefix(*port, "tcp://"); hp != *port {
				return net.DialTimeout("tcp", hp, 5*time.Second)
			}
			return serial.OpenSerialPort(*port, 115200)
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go c.Start(ctx, func(p meshtastic.Packet) {
		fmt.Printf("PKT from=!%08x to=!%08x port=%d len=%d snr=%.1f\n", p.From, p.To, p.Portnum, len(p.Payload), p.SNR)
	})
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if n, ok, _ := c.MyNode(); n != 0 && ok {
			fmt.Printf("attached !%08x, observing...\n", n)
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	time.Sleep(time.Duration(*secs) * time.Second)
}
