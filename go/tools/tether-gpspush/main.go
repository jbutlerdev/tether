// tether-gpspush — bridge a real NMEA GPS into a Meshtastic node that
// (as with meshzerod's ATGM336H driver) cannot attach to it itself.
//
// Reads NMEA from a serial port; when a valid GGA fix is present,
// injects the position into the target node via AdminMessage
// set_fixed_position over its API (serial or tcp://). Push cadence:
// every -interval at minimum, sooner once the fix has moved > -moved
// metres. The node then announces the position on the air like any
// GNSS-equipped member.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	mtproto "github.com/jbutlerdev/tether/go/internal/meshtastic/mtproto"
	"github.com/jbutlerdev/tether/go/internal/serial"
	"google.golang.org/protobuf/proto"
)

type fix struct {
	lat, lon float64
	sats     int
	ok       bool
}

// parseGGA extracts a fix from a $xxGGA sentence.
// Fields: 2 lat, 3 N/S, 4 lon, 5 E/W, 6 quality, 7 sats.
func parseGGA(s string) fix {
	f := strings.Split(s, ",")
	if len(f) < 8 {
		return fix{}
	}
	q, err := strconv.Atoi(f[6])
	if err != nil || q == 0 {
		return fix{}
	}
	lat, err1 := nmeaCoord(f[2], f[3])
	lon, err2 := nmeaCoord(f[4], f[5])
	if err1 != nil || err2 != nil || (lat == 0 && lon == 0) {
		return fix{}
	}
	sats, _ := strconv.Atoi(f[7])
	return fix{lat: lat, lon: lon, sats: sats, ok: true}
}

// nmeaCoord converts "ddmm.mmmm"/"dddmm.mmmm" + hemisphere to degrees.
func nmeaCoord(v, hemi string) (float64, error) {
	if v == "" || hemi == "" {
		return 0, fmt.Errorf("empty")
	}
	dot := strings.IndexByte(v, '.')
	if dot < 3 {
		return 0, fmt.Errorf("bad coord %q", v)
	}
	degLen := dot - 2
	deg, err := strconv.ParseFloat(v[:degLen], 64)
	if err != nil {
		return 0, err
	}
	min, err := strconv.ParseFloat(v[degLen:], 64)
	if err != nil {
		return 0, err
	}
	d := deg + min/60
	switch strings.ToUpper(hemi) {
	case "S", "W":
		d = -d
	}
	return d, nil
}

func distMeters(a, b fix) float64 {
	const R = 6371000.0
	rx := func(x float64) float64 { return x * math.Pi / 180 }
	dLat := rx(b.lat - a.lat)
	dLon := rx(b.lon - a.lon)
	h := math.Sin(dLat/2)*math.Sin(dLat/2) +
		math.Cos(rx(a.lat))*math.Cos(rx(b.lat))*math.Sin(dLon/2)*math.Sin(dLon/2)
	return 2 * R * math.Atan2(math.Sqrt(h), math.Sqrt(1-h))
}

func main() {
	serialPath := flag.String("serial", "/dev/ttyS0", "NMEA serial port")
	api := flag.String("api", "tcp://127.0.0.1:4403", "target node API (serial path or tcp://host:port)")
	interval := flag.Duration("interval", 5*time.Minute, "max time between pushes (push sooner when moving)")
	moved := flag.Float64("moved", 50, "push when the fix moved more than this many metres")
	verbose := flag.Bool("v", false, "verbose")
	fbLat := flag.Float64("fallback-lat", 0, "push this lat when GPS has no fix (indoor headless Pi)")
	fbLon := flag.Float64("fallback-lon", 0, "push this lon when GPS has no fix")
	toStr := flag.String("to", "broadcast", "destination node num (decimal/hex 0x..), default broadcast")
	flag.Parse()
	var dest uint64 = 0xFFFFFFFF
	if *toStr != "broadcast" {
		d, err := strconv.ParseUint(*toStr, 0, 32)
		if err != nil {
			fmt.Fprintln(os.Stderr, "-to:", err)
			os.Exit(2)
		}
		dest = d
	}

	client := meshtastic.New(meshtastic.Config{
		OpenPort: func() (meshtastic.Port, error) {
			if hp := strings.TrimPrefix(*api, "tcp://"); hp != *api {
				return net.DialTimeout("tcp", hp, 5*time.Second)
			}
			return serial.OpenSerialPort(*serialPath, 115200)
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go client.Start(ctx, nil)

	// Wait for the node session before touching the UART consumers.
	var myNum uint32
	for deadline := time.Now().Add(60 * time.Second); ; {
		if n, ok, _ := client.MyNode(); n != 0 && ok {
			myNum = n
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "node API never came up")
			os.Exit(1)
		}
		time.Sleep(200 * time.Millisecond)
	}
	fmt.Printf("gpspush: attached %s -> node !%08x\n", *api, myNum)

	sp, err := serial.OpenSerialPort(*serialPath, 115200)
	if err != nil {
		fmt.Fprintln(os.Stderr, "serial:", err)
		os.Exit(1)
	}
	defer sp.Close()

	// NOTE: deliberately READ-ONLY on the port. The ATGM336H clone on
	// the CardputerZero cap corrupts its own output stream when fed
	// PCAS mask/baud commands (needs a power cycle to recover) — we
	// never write to it. A silent port recovers on meshzero/service
	// restart; the module's power-save sleep was never the culprit.
	var last fix
	var lastPush time.Time
	push := func(f fix) bool {
		pos := &mtproto.Position{
			LatitudeI:      proto.Int32(int32(f.lat * 1e7)),
			LongitudeI:     proto.Int32(int32(f.lon * 1e7)),
			LocationSource: mtproto.Position_LOC_MANUAL,
			Time:           uint32(time.Now().Unix()),
		}
		blob, err := proto.Marshal(pos)
		if err != nil {
			fmt.Fprintln(os.Stderr, "marshal position:", err)
			return false
		}
		if err := client.SendRawAck(uint32(dest), mtproto.PortNum_POSITION_APP, blob, false); err != nil {
			fmt.Fprintln(os.Stderr, "push:", err)
			return false
		}
		last, lastPush = f, time.Now()
		fmt.Printf("pushed %.6f %.6f\n", f.lat, f.lon)
		return true
	}
	// Indoor headless reality: the ATGM336H often never gets a fix. When
	// -fallback-lat/-lon are set and nothing valid has been pushed for
	// -interval, keep the fleet map honest with the known-install coords.
	if *fbLat != 0 || *fbLon != 0 {
		go func() {
			fb := fix{lat: *fbLat, lon: *fbLon, ok: true}
			for {
				time.Sleep(30 * time.Second)
				if time.Since(lastPush) >= *interval {
					push(fb)
				}
			}
		}()
	}
	br := bufio.NewReader(sp)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				continue
			}
			fmt.Fprintln(os.Stderr, "read:", err)
			time.Sleep(time.Second)
			continue
		}
		t := strings.TrimSpace(line)
		i := strings.Index(t, "GGA,")
		if i < 0 || !strings.HasPrefix(t, "$") {
			continue
		}
		f := parseGGA(t[i:])
		if !f.ok {
			continue
		}
		if last.ok && distMeters(last, f) < *moved && time.Since(lastPush) < *interval {
			continue
		}
		// Peers learn positions from POSITION_APP broadcasts (the
		// PositionModule's job on a GPS-bearing node). meshzerod's
		// provider never starts, so we emit that broadcast ourselves:
		// without it the fix stays local to the node and every peer
		// map keeps whatever stale blob its nodedb last merged.
		pos := &mtproto.Position{
			LatitudeI:      proto.Int32(int32(f.lat * 1e7)),
			LongitudeI:     proto.Int32(int32(f.lon * 1e7)),
			LocationSource: mtproto.Position_LOC_MANUAL,
			Time:           uint32(time.Now().Unix()),
		}
		blob, err := proto.Marshal(pos)
		if err != nil {
			fmt.Fprintln(os.Stderr, "marshal position:", err)
			continue
		}
		if err := client.SendRawAck(uint32(dest), mtproto.PortNum_POSITION_APP, blob, false); err != nil {
			fmt.Fprintln(os.Stderr, "push:", err)
			continue
		}
		last, lastPush = f, time.Now()
		if *verbose {
			fmt.Printf("pushed %.6f %.6f (%d sats)\n", f.lat, f.lon, f.sats)
		} else {
			fmt.Printf("pushed %.6f %.6f\n", f.lat, f.lon)
		}
	}
}
