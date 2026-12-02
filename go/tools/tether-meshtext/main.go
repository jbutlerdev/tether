// tether-meshtext — send a Meshtastic text message through the
// attached stock node (docs/MESHTASTIC-PTP.md smoke tool).
//
// Usage:
//
//	tether-meshtext [-port /dev/ttyACM0] [-to !hexnum|bcast] TEXT...
//
// -to defaults to bcast. Requires exclusive access to the console
// port (stop tetherd first). Prints the node DB after the handshake.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	"github.com/jbutlerdev/tether/go/internal/radio"
)

func main() {
	port := flag.String("port", "/dev/ttyACM0", "serial console port")
	to := flag.String("to", "bcast", "destination: bcast or !hex node num")
	flag.Parse()
	if flag.NArg() == 0 {
		fmt.Fprintln(os.Stderr, "usage: tether-meshtext [-port P] [-to T] TEXT...")
		os.Exit(2)
	}
	text := strings.Join(flag.Args(), " ")

	b, err := meshtastic.NewBridge(meshtastic.BridgeCfg{Port: *port, Baud: 115200})
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridge:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := b.Init(ctx, radio.Preset{}); err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		os.Exit(1)
	}
	num, _, _ := b.Client().MyNode()
	fmt.Printf("attached node: !%08x\n", num)
	for _, n := range b.Client().Nodes() {
		fmt.Printf("node !%08x %-20s snr=%v last_heard=%v\n",
			n.Num, n.LongName, n.SNR, n.LastHeard.Format(time.RFC3339))
	}
	var dest uint32 = 0xffffffff // broadcast
	if *to != "bcast" {
		v, err := strconv.ParseUint(strings.TrimPrefix(*to, "!"), 16, 32)
		if err != nil {
			fmt.Fprintln(os.Stderr, "bad -to:", err)
			os.Exit(2)
		}
		dest = uint32(v)
	}
	if err := b.Client().SendText(dest, text); err != nil {
		fmt.Fprintln(os.Stderr, "send:", err)
		os.Exit(1)
	}
	fmt.Printf("sent %q to %s\n", text, *to)
	time.Sleep(500 * time.Millisecond) // let the frame flush
}
