// tether-nbrinject injects a neighbour-info broadcast through a node's
// serial/TCP API and then streams that node's own API push so you can see
// whether the firmware actually puts the packet on the air (self-TX is
// pushed to the connected client, SNR 0, from == own node).
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"github.com/jbutlerdev/tether/go/internal/serial"
)

func main() {
	port := flag.String("port", "/dev/ttyUSB0", "console (path or tcp://host:port)")
	nbrs := flag.String("neighbor", "", "hexnum:snr[,hexnum:snr...]")
	secs := flag.Int("listen", 30, "seconds to stream after injecting")
	flag.Parse()

	var list []*mtproto.Neighbor
	for _, tok := range strings.Split(*nbrs, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue
		}
		h, s, ok := strings.Cut(tok, ":")
		if !ok {
			fmt.Fprintf(os.Stderr, "bad token %q (want hex:snr)\n", tok)
			os.Exit(2)
		}
		v, _ := strconv.ParseUint(strings.Trim(h, "!"), 16, 32)
		f, _ := strconv.ParseFloat(s, 32)
		list = append(list, &mtproto.Neighbor{NodeId: uint32(v), Snr: float32(f), LastRxTime: uint32(time.Now().Unix())})
	}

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
		fmt.Printf("PKT from=%08x to=%08x port=%d snr=%.1f\n", p.From, p.To, p.Portnum, p.SNR)
	})

	var mine uint32
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if n, _, _ := c.MyNode(); n != 0 {
			mine = n
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if mine == 0 {
		fmt.Fprintln(os.Stderr, "attach failed")
		os.Exit(1)
	}

	blob, _ := proto.Marshal(&mtproto.NeighborInfo{Neighbors: list, LastSentById: mine})
	if err := c.SendRawAck(0xffffffff, mtproto.PortNum_NEIGHBORINFO_APP, blob, false); err != nil {
		fmt.Fprintf(os.Stderr, "inject: %v\n", err)
	} else {
		fmt.Printf("injected %d neighbour(s) from !%08x\n", len(list), mine)
	}
	time.Sleep(time.Duration(*secs) * time.Second)
}
