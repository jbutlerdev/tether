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
		Port: os.Args[1], Baud: 115200, InitGrace: 25 * time.Second,
	})
	if err != nil {
		fmt.Println("newbridge:", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := b.Init(ctx, radio.Preset{}); err != nil {
		fmt.Println("init FAIL:", err)
		b.Close()
		return
	}
	num, ok, _ := b.Client().MyNode()
	fmt.Printf("init OK: mynode=0x%x configOK=%v nodes=%d\n", num, ok, len(b.Client().Nodes()))
	if l := b.Client().NodeLoRa(); l != nil {
		fmt.Printf("lora: region=%v modem=%v spread=%d bw=%d cr=%v ch=%d\n",
			l.GetRegion(), l.GetModemPreset(), l.GetSpreadFactor(), l.GetBandwidth(),
			l.GetCodingRate(), l.GetChannelNum())
	} else {
		fmt.Println("lora: <no config captured>")
	}
	if p := b.Client().NodePos(); p != nil {
		fmt.Printf("pos: enabled=%v fixed=%v broadcast=%ds\n",
			p.GetGpsEnabled(), p.GetFixedPosition(), p.GetPositionBroadcastSecs())
	}
	for i := 0; i < 12; i++ {
		time.Sleep(10 * time.Second)
		_, _, t := b.Client().MyNode()
		fmt.Printf("t+%3ds lastrx=%v\n", (i+1)*10, t.Format("15:04:05"))
	}
	b.Close()
}
