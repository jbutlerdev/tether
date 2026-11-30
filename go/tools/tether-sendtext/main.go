// tether-sendtext — put plain text on the air through the RAK bridge.
//
// Builds a UI_UPDATE envelope whose conversation Name is the given
// text and broadcasts it via the bridge (kAck frame → SX1262 TX). On
// the M5 handheld this lights up a conversation row on the e-paper
// screen and logs "UI_UPDATE received (conv …)" on its serial console —
// the simplest visible end-to-end proof of the host → bridge → LoRa →
// M5 path, with no audio, no forge, and no STT involved.
//
// Usage (the bridge's serial port must be free — stop tetherd first):
//
//	sudo systemctl stop tetherd          # or pkill tetherd locally
//	go run ./tools/tether-sendtext -port /dev/ttyACM1 -text "HELLO TETHER 42"
package main

import (
	"context"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/internal/serial"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
)

func main() {
	var (
		portName = flag.String("port", "/dev/ttyACM1", "bridge serial port")
		baud     = flag.Int("baud", 921600, "bridge baud rate")
		text     = flag.String("text", "HELLO TETHER", "text to display (<= 24 chars)")
		convHex  = flag.String("conv", "54657468657254657374303132333435",
			"32 hex chars (16-byte conversation id) — the M5 keys its screen row on this")
		txWait = flag.Duration("wait", 5*time.Second, "how long to wait for kTxDone")
		count  = flag.Int("count", 1, "repeat the transmission N times (covers RX windows)")
		gap    = flag.Duration("gap", 300*time.Millisecond, "spacing between repeated transmissions")
		rawMode = flag.Bool("raw", false, "send literal text as payload (CMD: hooks)")
		sf     = flag.Int("sf", 11, "spreading factor (6..12)")
		bwKhz  = flag.Int("bw", 125, "bandwidth kHz (125|250|500)")
		cr     = flag.Int("cr", 8, "coding rate denominator (5..8 => 4/5..4/8)")
		syncS  = flag.String("sync", "f3", "sync word (hex, e.g. f3 or 2b)")
	)
	flag.Parse()

	conv, err := hex.DecodeString(*convHex)
	if err != nil || len(conv) != 16 {
		fmt.Fprintln(os.Stderr, "-conv must be 32 hex chars (16 bytes)")
		os.Exit(1)
	}
	name := *text
	if len(name) > 24 {
		name = name[:24]
	}

	port, err := serial.OpenSerialPort(*portName, *baud)
	if err != nil {
		fmt.Fprintf(os.Stderr, "open %s: %v\n", *portName, err)
		os.Exit(1)
	}

	txDone := make(chan struct{}, 1)
	tr := serial.NewTransport(serial.TransportConfig{
		Port:       port,
		LogHandler: func(l string) { fmt.Println("bridge log:", l) },
		TxDoneHandler: func() {
			select {
			case txDone <- struct{}{}:
			default:
			}
		},
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Same preset as the bridge firmware default and the M5: US ch0,
	// SF11 / BW125 / CR 4/8 / sync 0xF3.
	syncWord, perr := strconv.ParseUint(*syncS, 16, 8)
	if perr != nil {
		fmt.Fprintf(os.Stderr, "bad -sync %q: %v\n", *syncS, perr)
		os.Exit(1)
	}
	if err := tr.Init(ctx, radio.Preset{
		SpreadingFactor: uint8(*sf),
		BandwidthHz:     uint32(*bwKhz) * 1000,
		CodingRate:      uint8(*cr),
		TxPowerDbm:      20,
		SyncWord:        uint8(syncWord),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "transport init: %v\n", err)
		os.Exit(1)
	}

	ci := &protocolpb.ConvInfo{
		ConversationId:     conv,
		Name:               name,
		LastActivityUnixMs: uint64(time.Now().UnixMilli()),
	}
	ciBytes, err := proto.Marshal(ci)
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal convinfo: %v\n", err)
		os.Exit(1)
	}

	env := &protocolpb.Envelope{
		ProtocolVersion: 1,
		TargetId:        &protocolpb.NodeId{Value: 0xFFFF}, // broadcast
		SenderId:        &protocolpb.NodeId{Value: 0xBEEF},
		ConversationId:  conv,
		MessageId:       uint32(time.Now().Unix() & 0xFFFFFFFF),
		SeqNum:          0,
		TotalSeqs:       1,
		MsgType:         protocolpb.MsgType_MSG_TYPE_UI_UPDATE,
		Payload:         ciBytes,
	}
	if *rawMode {
		env.Payload = []byte(*text)
	}

	dones := 0
	for i := 0; i < *count; i++ {
		if i > 0 {
			time.Sleep(*gap)
		}
		env.SeqNum = uint32(i)
		env.MessageId = uint32(time.Now().UnixNano() & 0xFFFFFFFF)
		if err := tr.Send(ctx, env); err != nil {
			fmt.Fprintf(os.Stderr, "send #%d: %v\n", i, err)
			break
		}
		fmt.Printf("sent UI_UPDATE #%d %q (conv %s) — waiting for kTxDone…\n", i, name, *convHex)
		select {
		case <-txDone:
			dones++
			fmt.Printf("RESULT #%d: kTxDone — off the air\n", i)
		case <-time.After(*txWait):
			fmt.Printf("RESULT #%d: no kTxDone within %v\n", i, *txWait)
		}
	}
	fmt.Printf("SUMMARY: %d/%d transmissions confirmed by kTxDone\n", dones, *count)
	time.Sleep(600 * time.Millisecond) // let the bridge flush its log lines
	raw := tr.RawLog()
	fmt.Printf("RAWLOG: %d bytes\n", len(raw))
	for _, line := range strings.Split(string(raw), "\n") {
		t := strings.TrimSpace(line)
		if t != "" && len(t) < 160 {
			fmt.Printf("BRIDGE: %s\n", t)
		}
	}
	tr.Close()
}
