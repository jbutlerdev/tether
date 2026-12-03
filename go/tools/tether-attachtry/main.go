package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	"github.com/jbutlerdev/tether/go/internal/radio"
)

func main() {
	b, err := meshtastic.NewBridge(meshtastic.BridgeCfg{
		Port: os.Args[1], Baud: 115200, InitGrace: 25 * time.Second, PingMinutes: 1, Lat: 42.0546, Lon: -71.1010,
	})
	if err != nil {
		fmt.Println("newbridge:", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := b.Init(ctx, radio.Preset{}); err != nil {
		fmt.Println("init FAIL:", err)
		num, ok, rx := b.Client().MyNode()
		fmt.Printf("diag: mynode=0x%x configOK=%v lastrx=%v\n", num, ok, rx)
		b.Close()
		return
	}
	num, ok, rx := b.Client().MyNode()
	fmt.Printf("init OK: mynode=0x%x configOK=%v lastrx=%v nodes=%d\n", num, ok, rx, len(b.Client().Nodes()))
	// Passive liveness monitor: does the firmware session keep
	// streaming FromRadio frames (no writes from us at all)?
	for i := 0; i < 18; i++ {
		time.Sleep(10 * time.Second)
		_, _, t := b.Client().MyNode()
		fmt.Printf("t+%3ds lastrx=%v\n", (i+1)*10, t.Format("15:04:05"))
	}
	b.Close()
}
