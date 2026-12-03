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
	"strconv"
	"strings"
	"os"
	"time"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"github.com/jbutlerdev/tether/go/internal/radio"
	"google.golang.org/protobuf/proto"
)

func mustProto(m proto.Message) []byte {
	b, err := proto.Marshal(m)
	if err != nil {
		panic(err)
	}
	return b
}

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
	posPrec := flag.Int("pos-precision", 0, "set the primary channel's position_precision (bits); meshzerod's 2.3-era default 14 quantizes every position to a ~2.2 km grid — 19 ≈ 7 m")
	posModule := flag.Bool("pos-module", true, "false disables the node's PositionModule broadcasts (for nodes whose position is operator-injected, e.g. gpspush on the anchor — otherwise the module re-broadcasts its stale boot-time fix every 15 min and re-pollutes peer maps)")
	gpsSet := flag.String("gps", "", "on|off: enable/disable the node's GNSS chip (ThinkNode M5 L76K etc). on also forces position.enabled and un-pins fixed_position")
	tzdef := flag.String("timezone", "", "POSIX TZ string for the device clock display, e.g. America/New_York (EST5EDT,M3.2.0/2,M11.1.0/1)")
	nbrList := flag.String("neighbor", "", "inject neighbour table (hexnum:snr[,hexnum:snr...]) broadcast over the air from this node — fills peers' neighbour screens now instead of in 4 h")
	nbrReq := flag.String("neighbor-request", "", "inject a neighbour-info request (hex nodenum or 'bcast') — forces the target to answer and register us as neighbours")
	role := flag.String("role", "", "device role: client | router (router never light-sleeps)")
	forget := flag.String("forget", "", "remove a node (hex nodenum, comma-separated) from this node's nodedb — the cure for a stale PKC key after a peer was reflashed")
	setTime := flag.Bool("set-time", false, "sync the node's RTC to this machine's clock (fixes UI '0 online' on never-synced nodes)")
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

	if *gpsSet != "" {
		on := strings.EqualFold(*gpsSet, "on")
		mode := mtproto.Config_PositionConfig_DISABLED
		if on {
			mode = mtproto.Config_PositionConfig_ENABLED
		}
		// Full-struct replacement: keep the fleet's broadcast cadence
		// and smart-send, un-pin any fixed position so a GNSS fix
		// wins outright. gps_mode (13) supersedes the deprecated
		// gps_enabled (4); the firmware honors the enum.
		pc := &mtproto.Config_PositionConfig{
			GpsEnabled:         on,
			GpsMode:            mode,
			FixedPosition:      false,
			PositionBroadcastSecs: 3600,
			PositionBroadcastSmartEnabled: true,
		}
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetConfig{
			SetConfig: &mtproto.Config{PayloadVariant: &mtproto.Config_Position{Position: pc}},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintf(os.Stderr, "set gps: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("gps = %s (gps_mode=%v fixed=false)\n", *gpsSet, on)
		sent++
	}

	if *tzdef != "" {
		// DeviceConfig is full-replaced by this admin; pass -role
		// alongside if the node is not a plain client.
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetConfig{
			SetConfig: &mtproto.Config{PayloadVariant: &mtproto.Config_Device{
				Device: &mtproto.Config_DeviceConfig{Tzdef: *tzdef},
			}},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintf(os.Stderr, "set timezone: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("timezone = %s\n", *tzdef)
		sent++
	}

	if *posPrec > 0 {
		// meshzerod-era channels carry ModuleSettings.position_precision;
		// at the default 14 bits every position packet is quantized to
		// ~0.022 degrees — our "stale position" ghost was actually the
		// GPS push truncated onto that grid (42.0548 -> 42.0610048).
		// Full-replacement admin: carry the primary channel's identity.
		ch := &mtproto.Channel{
			Index: 0,
			Role:  mtproto.Channel_PRIMARY,
			Settings: &mtproto.ChannelSettings{
				ChannelNum: 0, Psk: []byte{1}, Name: "", Id: 0,
				ModuleSettings: &mtproto.ModuleSettings{PositionPrecision: uint32(*posPrec)},
			},
		}
		if err := b.Client().SendAdmin(mynum, &mtproto.AdminMessage{
			PayloadVariant: &mtproto.AdminMessage_SetChannel{SetChannel: ch},
		}); err != nil {
			fmt.Fprintf(os.Stderr, "set position_precision: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("primary channel position_precision = %d bits\n", *posPrec)
		sent++
	}

	if !*posModule {
		// Firmware replaces the WHOLE position config struct on this
		// admin (AdminModule: config.position = payload.position), so
		// carry the fixed flag too or we silently un-pin it.
		// config.proto has no position.enabled — the documented way
		// to silence the PositionModule is a maxint broadcast interval
		// ("update only once at boot"). Firmware replaces the whole
		// position config struct on this admin. Force fixed=false
		// here: silencing the module means operator-injected
		// positions (gpspush) are the only source, and a node with
		// fixed_position=true EATS every injected position
		// ("Ignore incoming position update from myself").
		pcfg := &mtproto.Config{PayloadVariant: &mtproto.Config_Position{
			Position: &mtproto.Config_PositionConfig{
				PositionBroadcastSecs: 4294967295, FixedPosition: false,
			},
		}}
		if err := b.Client().SendAdmin(mynum, &mtproto.AdminMessage{
			PayloadVariant: &mtproto.AdminMessage_SetConfig{SetConfig: pcfg},
		}); err != nil {
			fmt.Fprintf(os.Stderr, "silence position module: %v\n", err)
			os.Exit(1)
		}
		fmt.Println("position module silenced (injected positions only)")
		sent++
	}

	if *nbrList != "" {
		var nbrs []*mtproto.Neighbor
		for _, tok := range strings.Split(*nbrList, ",") {
			tok = strings.TrimSpace(tok)
			if tok == "" {
				continue
			}
			hexn, snrs, ok := strings.Cut(tok, ":")
			if !ok {
				fmt.Fprintf(os.Stderr, "bad -neighbor token %q (want hex:snr)\n", tok)
				os.Exit(2)
			}
			v, err := strconv.ParseUint(strings.Trim(hexn, "!"), 16, 32)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bad neighbour nodenum %q: %v\n", hexn, err)
				os.Exit(2)
			}
			snr, err := strconv.ParseFloat(snrs, 32)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bad neighbour snr %q: %v\n", snrs, err)
				os.Exit(2)
			}
			nbrs = append(nbrs, &mtproto.Neighbor{
				NodeId: uint32(v), Snr: float32(snr),
				LastRxTime: uint32(time.Now().Unix()),
			})
		}
		ni := &mtproto.NeighborInfo{Neighbors: nbrs, LastSentById: b.Client().MyNodeNum()}
		if err := b.Client().SendRawAck(0xffffffff, mtproto.PortNum_NEIGHBORINFO_APP, mustProto(ni), false); err != nil {
			fmt.Fprintf(os.Stderr, "neighbor inject: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("injected %d neighbour(s) over the air\n", len(nbrs))
		sent++
	}

	if *nbrReq != "" {
		dest := uint32(0xffffffff)
		if *nbrReq != "bcast" {
			v, err := strconv.ParseUint(strings.Trim(strings.TrimSpace(*nbrReq), "!"), 16, 32)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bad -neighbor-request %q: %v\n", *nbrReq, err)
				os.Exit(2)
			}
			dest = uint32(v)
		}
		if err := b.Client().SendNeighborInfoRequest(dest); err != nil {
			fmt.Fprintf(os.Stderr, "neighbor request: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("neighbour-info request sent to !%08x\n", dest)
		sent++
		time.Sleep(3 * time.Second) // let the reply flush out
	}

	if *role != "" {
		var r mtproto.Config_DeviceConfig_Role
		switch *role {
		case "client":
			r = mtproto.Config_DeviceConfig_CLIENT
		case "router":
			r = mtproto.Config_DeviceConfig_ROUTER
		default:
			fmt.Fprintln(os.Stderr, "role: client | router")
			os.Exit(2)
		}
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetConfig{
			SetConfig: &mtproto.Config{PayloadVariant: &mtproto.Config_Device{
				Device: &mtproto.Config_DeviceConfig{Role: r},
			}},
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintf(os.Stderr, "set role: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("role set to %s\n", *role)
		sent++
	}

	if *forget != "" {
		for _, tok := range strings.Split(*forget, ",") {
			tok = strings.Trim(strings.TrimSpace(tok), "!")
			v, err := strconv.ParseUint(tok, 16, 32)
			if err != nil {
				fmt.Fprintf(os.Stderr, "bad -forget nodenum %q: %v\n", tok, err)
				os.Exit(2)
			}
			am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_RemoveByNodenum{
				RemoveByNodenum: uint32(v),
			}}
			if err := b.Client().SendAdmin(mynum, am); err != nil {
				fmt.Fprintf(os.Stderr, "remove %s:", tok, )
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			fmt.Printf("removed node !%s from nodedb\n", tok)
			sent++
		}
	}

	if *setTime {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetTimeOnly{
			SetTimeOnly: uint32(time.Now().Unix()),
		}}
		if err := b.Client().SendAdmin(mynum, am); err != nil {
			fmt.Fprintln(os.Stderr, "set_time_only:", err)
			os.Exit(1)
		}
		fmt.Printf("clock set to %d\n", time.Now().Unix())
		sent++
	}

	if *neighborInfo {
		am := &mtproto.AdminMessage{PayloadVariant: &mtproto.AdminMessage_SetModuleConfig{
			SetModuleConfig: &mtproto.ModuleConfig{PayloadVariant: &mtproto.ModuleConfig_NeighborInfo{
				NeighborInfo: &mtproto.ModuleConfig_NeighborInfoConfig{
					Enabled: true, UpdateInterval: uint32(*neighborSecs),
					// without this, sendNeighborInfo() targets
					// NO_LORA and the packet never hits the air —
					// the node then never appears in any peer's
					// neighbour list (anchor screen symptom).
					TransmitOverLora: true,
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
