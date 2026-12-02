// tether-meshconfig — provision a locally-attached Meshtastic node
// over its USB console with pure Go (no python anywhere; this is the
// admin path from docs/MESHTASTIC-PTP.md).
//
// Typical prototype use — bring a factory-fresh LilyGo onto the
// tether PTP link:
//
//	tether-meshconfig -port /dev/ttyACM1 -name "Tether MVS" -region US
//
// Custom PHY (PTP, beyond Meshtastic's public presets):
//
//	tether-meshconfig -port /dev/ttyACM1 -preset custom -sf 7 -bw 250 -cr 5
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"github.com/jbutlerdev/tether/go/internal/radio"
	"google.golang.org/protobuf/proto"
)

func main() {
	port := flag.String("port", "/dev/ttyACM0", "serial console port")
	fixed := flag.Bool("fixed", true, "with -lat/-lon: pin the position; -fixed=false un-pins so GNSS wins when available")
	reboot := flag.Int("reboot", 0, "reboot the node after N seconds (0 = no)")
	ping := flag.Bool("ping", false, "request an immediate nodeinfo rebroadcast (public-key refresh)")
	show := flag.Bool("show", false, "dump the node's own config (region/PHY/position) and its neighbour table")
	name := flag.String("name", "", "set node long name")
	region := flag.String("region", "", "LoRa region (US)")
	preset := flag.String("preset", "", "modem preset: long_fast | custom")
	sf := flag.Int("sf", 0, "custom: spreading factor 5-12")
	bw := flag.Int("bw", 0, "custom: bandwidth kHz (e.g. 250, 500)")
	cr := flag.Int("cr", 0, "custom: coding rate 5-8")
	hopLimit := flag.Int("hop-limit", 0, "set hop_limit (PTP: 3)")
	neighborInfo := flag.Bool("neighbor-info", false, "enable the NeighborInfo module (feeds the screen's neighbours list)")
	neighborSecs := flag.Int("neighbor-secs", 900, "NeighborInfo broadcast interval, seconds")
	lsSecs := flag.Int("ls-secs", -1, "power.ls_secs: seconds idle before light sleep (huge = never; -1 = leave alone)")
	lat := flag.Float64("lat", 0, "fixed position latitude (deg)")
	lon := flag.Float64("lon", 0, "fixed position longitude (deg)")
	alt := flag.Int("alt", 0, "fixed position altitude (m)")
	flag.Parse()

	b, err := meshtastic.NewBridge(meshtastic.BridgeCfg{Port: *port, Baud: 115200})
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridge:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := b.Init(ctx, radio.Preset{}); err != nil {
		fmt.Fprintln(os.Stderr, "init:", err)
		os.Exit(1)
	}
	mynum, _, _ := b.Client().MyNode()
	fmt.Printf("attached node: !%08x\n", mynum)

	if *show {
		// The want_config handshake streamed config records into the
		// client before config_complete; give stragglers a beat.
		time.Sleep(2 * time.Second)
		if l := b.Client().NodeLoRa(); l != nil {
			fmt.Printf("lora: region=%v sf=%d bw=%d cr=%d hop=%d preset=%v usePreset=%t txEnabled=%t\n",
				l.GetRegion(), l.GetSpreadFactor(), l.GetBandwidth(),
				l.GetCodingRate(), l.GetHopLimit(), l.GetModemPreset(),
				l.GetUsePreset(), l.GetTxEnabled())
		} else {
			fmt.Println("lora: config section not captured")
		}
		if p := b.Client().NodePos(); p != nil {
			fmt.Printf("position cfg: fixed=%t gpsEnabled=%t broadcastSecs=%d\n",
				p.FixedPosition, p.GpsEnabled, p.PositionBroadcastSecs)
		}
		if rec, ok := b.Client().NodeByNum(mynum); ok {
			fmt.Printf("own position: %.5f,%.5f\n", rec.Lat, rec.Lon)
		}
		fmt.Println("neighbour table (what this node can hear):")
		for _, n := range b.Client().Nodes() {
			fmt.Printf("  !%08x %-20q heard=%s snr=%.1f pos=%.5f,%.5f\n",
				n.Num, n.LongName, n.LastHeard.Format("15:04:05"),
				n.SNR, n.Lat, n.Lon)
		}
		os.Exit(0)
	}

	sent := 0
	if *name != "" {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetOwner{
			SetOwner: &mtproto.User{LongName: *name, ShortName: shortOf(*name)},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintln(os.Stderr, "set_owner:", err)
			os.Exit(1)
		}
		fmt.Printf("set long_name=%q\n", *name)
		sent++
	}

	lora := &mtproto.Config_LoRaConfig{}
	loraSet := false
	if *region != "" {
		switch *region {
		case "US":
			lora.Region = mtproto.Config_LoRaConfig_US
		default:
			fmt.Fprintln(os.Stderr, "region: only US supported")
			os.Exit(2)
		}
		lora.TxEnabled = true
		loraSet = true
	}
	if *preset != "" {
		switch *preset {
		case "long_fast":
			lora.UsePreset = true
			lora.ModemPreset = mtproto.Config_LoRaConfig_LONG_FAST
		case "custom":
			if *sf == 0 || *bw == 0 || *cr == 0 {
				fmt.Fprintln(os.Stderr, "custom needs -sf -bw -cr")
				os.Exit(2)
			}
			lora.UsePreset = false // firmware honours explicit sf/bw/cr
			lora.SpreadFactor = uint32(*sf)
			lora.Bandwidth = uint32(*bw)
			lora.CodingRate = uint32(*cr)
		default:
			fmt.Fprintln(os.Stderr, "preset: long_fast | custom")
			os.Exit(2)
		}
		loraSet = true
	}
	if *hopLimit > 0 {
		lora.HopLimit = uint32(*hopLimit)
		loraSet = true
	}
	if loraSet {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetConfig{
			SetConfig: &mtproto.Config{PayloadVariant: &mtproto.Config_Lora{Lora: lora}},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintln(os.Stderr, "set_config:", err)
			os.Exit(1)
		}
		fmt.Printf("set radio config (region=%v preset=%v sf=%d bw=%d cr=%d hop=%d)\n",
			lora.Region, lora.ModemPreset, lora.SpreadFactor, lora.Bandwidth,
			lora.CodingRate, lora.HopLimit)
		sent++
	}

	if (*lat != 0 && *lon != 0) || !*fixed {
		pos := &mtproto.Position{
			LatitudeI:      proto.Int32(int32(*lat * 1e7)),
			LongitudeI:     proto.Int32(int32(*lon * 1e7)),
			Altitude:       proto.Int32(int32(*alt)),
			LocationSource: mtproto.Position_LOC_MANUAL,
		}
		_ = pos // used below in set_fixed_position
		if *lat != 0 && *lon != 0 {
			am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetFixedPosition{
				SetFixedPosition: pos,
			}}
			if err := b.Client().SendAdmin(mynum, am); err != nil {
				fmt.Fprintln(os.Stderr, "set_fixed_position:", err)
				os.Exit(1)
			}
		}
		// ...and PIN it: without position.fixed_position=true the
		// node treats the injected position as a one-off estimate and
		// its own (bogus, for a headless node) position wins on the
		// next publish.
		pcfg := &mtproto.Config{PayloadVariant: &mtproto.Config_Position{
			Position: &mtproto.Config_PositionConfig{FixedPosition: *fixed},
		}}
		if err := b.Client().SendAdmin(mynum, &mtproto.AdminMessage{
			PayloadVariant: &mtproto.AdminMessage_SetConfig{SetConfig: pcfg},
		}); err != nil {
			fmt.Fprintln(os.Stderr, "set position.fixed_position:", err)
			os.Exit(1)
		}
		fmt.Printf("position: fixed_position=%v lat=%v lon=%v (node will announce)\n", *fixed, *lat, *lon)
		sent++
	}

	if *reboot > 0 {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_RebootSeconds{RebootSeconds: int32(*reboot)}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintln(os.Stderr, "reboot:", err)
			os.Exit(1)
		}
		fmt.Printf("reboot in %ds\n", *reboot)
		sent++
	}

	if *neighborInfo {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetModuleConfig{
			SetModuleConfig: &mtproto.ModuleConfig{PayloadVariant: &mtproto.ModuleConfig_NeighborInfo{
				NeighborInfo: &mtproto.ModuleConfig_NeighborInfoConfig{
					Enabled: true, UpdateInterval: uint32(*neighborSecs),
				},
			}},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintln(os.Stderr, "set neighbor_info:", err)
			os.Exit(1)
		}
		fmt.Printf("neighbor_info enabled (interval %ds)\n", *neighborSecs)
		sent++
	}

	if *lsSecs >= 0 {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetConfig{
			SetConfig: &mtproto.Config{PayloadVariant: &mtproto.Config_Power{
				Power: &mtproto.Config_PowerConfig{LsSecs: uint32(*lsSecs)},
			}},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintln(os.Stderr, "set power.ls_secs:", err)
			os.Exit(1)
		}
		fmt.Printf("set power.ls_secs=%d\n", *lsSecs)
		sent++
	}

	if *ping {
		if err := b.Client().SendNodeinfoPing(); err != nil {
			fmt.Fprintln(os.Stderr, "nodeinfo ping:", err)
			os.Exit(1)
		}
		fmt.Println("nodeinfo rebroadcast requested")
		sent++
	}

	if sent == 0 {
		fmt.Fprintln(os.Stderr, "nothing to do (pass -name/-region/-preset/-ping)")
		os.Exit(2)
	}
	// Admin config changes persist then reboot the node; give the
	// frame time to flush before the port dies under us.
	time.Sleep(2 * time.Second)
	fmt.Println("OK")
}

func shortOf(name string) string {
	r := []rune{}
	for _, w := range splitWords(name) {
		if len(r) >= 4 {
			break
		}
		if len(w) > 0 {
			r = append(r, w[0])
		}
	}
	return string(r)
}

func splitWords(s string) [][]rune {
	var out [][]rune
	cur := []rune{}
	for _, c := range s {
		if c == ' ' || c == '-' || c == '_' {
			out = append(out, cur)
			cur = nil
			continue
		}
		cur = append(cur, c)
	}
	return append(out, cur)
}
