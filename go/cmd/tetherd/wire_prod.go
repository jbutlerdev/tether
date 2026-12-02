//go:build production

// wire_prod.go — production wiring for the daemon.
//
// When built with `-tags production`, the daemon wires real
// implementations:
//
//   - serial: go.bug.st/serial -> bridge frame protocol -> radio.Radio
//   - codec:  real Opus via libopus cgo (requires -tags opus)
//   - STT:    network Parakeet via HTTP ([voice] stt_url) — preferred;
//             falls back to cgo Parakeet (requires -tags parakeet)
//   - TTS:    network Kokoro via HTTP ([voice] tts_url) — preferred;
//             falls back to Piper subprocess
//   - forge:  real HTTP + SSE client (requires -tags forge)
//
// Build: go build -tags production,opus,forge ./cmd/tetherd
//
// If a real implementation can't be constructed (missing library,
// missing model, serial port not found), the daemon falls back to the
// mock for that component and logs a warning — this makes the binary
// runnable on any machine even if the full toolchain isn't installed,
// at the cost of degraded functionality.

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jbutlerdev/tether/go/internal/codec"
	"github.com/jbutlerdev/tether/go/internal/conv"
	"github.com/jbutlerdev/tether/go/internal/forge"
	"github.com/jbutlerdev/tether/go/internal/meshtastic"
	"github.com/jbutlerdev/tether/go/internal/radio"
	"github.com/jbutlerdev/tether/go/internal/serial"
	"github.com/jbutlerdev/tether/go/internal/stt"
	"github.com/jbutlerdev/tether/go/internal/tts"
	"github.com/jbutlerdev/tether/go/internal/webui"
	"github.com/jbutlerdev/tether/go/pkg/protocol/protocolpb"
)

// wireDependencies constructs production (or fallback-mock)
// dependencies from the config file and returns a ready-to-run
// DaemonConfig.
func wireDependencies(configPath string, logger *slog.Logger) (DaemonConfig, func(), error) {
	cfg, err := LoadConfig(configPath)
	if err != nil {
		return DaemonConfig{}, nil, err
	}

	// Serial transport (real).
	var bridge radio.Radio
	var bridgeCleanup func()
	// Reason the real serial bridge is absent (empty = healthy).
	// Surfaced on the console bridge card so a loopback fallback
	// can never masquerade as a connected board.
	var bridgeErr string
	// sendRaw dispatches a raw-payload UI_UPDATE over the live
	// transport (POST /api/cmd -> CMD: hooks on the M5). Remains
	// nil on the loopback fallback (endpoint reports unavailable).
	var sendRaw func(env *protocolpb.Envelope) error
	// Meshtastic mode (docs/MESHTASTIC-PTP.md): the bridge is a
	// STOCK Meshtastic node and tetherd speaks its native protobuf
	// serial API. The legacy frame-protocol transport is skipped
	// entirely — it would fight the Meshtastic console for the port.
	if cfg.Meshtastic.Enabled {
		mb, merr := meshtastic.NewBridge(meshtastic.BridgeCfg{
			Port:        cfg.Meshtastic.Port,
			Baud:        cfg.Meshtastic.Baud,
			Lat:         cfg.Meshtastic.Lat,
			Lon:         cfg.Meshtastic.Lon,
			PingMinutes: cfg.Meshtastic.PingMinutes,
		})
		if merr == nil {
			merr = mb.Init(context.Background(), defaultPresetFor(cfg))
		}
		if merr != nil {
			logger.Warn("tetherd: meshtastic bridge failed, using loopback", "err", merr)
			bridgeErr = fmt.Sprintf("meshtastic %s: %v", cfg.Meshtastic.Port, merr)
			a, _ := serial.NewLoopbackPair()
			bridge = a
			bridgeCleanup = func() { a.Close() }
		} else {
			logger.Info("tetherd: meshtastic bridge online", "port", cfg.Meshtastic.Port)
			bridge = mb
			sendRaw = func(env *protocolpb.Envelope) error {
				c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				return mb.Send(c, env)
			}
			DaemonMeshtastic = mb
			bridgeCleanup = func() { mb.Close() }
		}
	} else if port, err := serial.OpenSerialPort(cfg.Serial.Port, cfg.Serial.Baud); true {
		if err != nil {
			logger.Warn("tetherd: serial port open failed, using loopback", "err", err, "port", cfg.Serial.Port)
			bridgeErr = fmt.Sprintf("serial %s: %v", cfg.Serial.Port, err)
			a, _ := serial.NewLoopbackPair()
			bridge = a
			bridgeCleanup = func() { a.Close() }
		} else {
			transport := serial.NewTransport(serial.TransportConfig{
				Port: port,
				// Auto-reconnect: the bridge now self-reboots (wedge
				// watchdog / WDT1), which re-enumerates its USB CDC
				// and read-errors the transport. Reopen keeps the
				// console alive across those reboots and re-pushes
				// the radio preset, so no tetherd restart is needed.
				Reopen: func() (serial.Port, error) {
					return serial.OpenSerialPort(cfg.Serial.Port, cfg.Serial.Baud)
				},

				LogHandler: func(line string) {
					logger.Info("bridge", "log", line)
				},
			})
			go func(tr *serial.Transport) {
				// TEMP DEBUG (bridge-ACK hunt)
				for range time.Tick(6 * time.Second) {
					raw := tr.RawLog()
					if len(raw) > 900 {
						raw = raw[len(raw)-900:]
					}
					logger.Info("bridge-raw", "dump", string(raw))
				}
			}(transport)
			sendRaw = func(env *protocolpb.Envelope) error {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return transport.Send(ctx, env)
			}
			if err := transport.Init(context.Background(), defaultPresetFor(cfg)); err != nil {
				logger.Warn("tetherd: serial transport init failed, using loopback", "err", err)
				bridgeErr = fmt.Sprintf("serial %s: transport init: %v", cfg.Serial.Port, err)
				port.Close()
				a, _ := serial.NewLoopbackPair()
				bridge = a
				bridgeCleanup = func() { a.Close() }
			} else {
				bridge = transport
				bridgeCleanup = func() { transport.Close() }
				// NOTE: bus.SetBridgeConnected(true) is called from
				// Daemon.Run (the bus is created after wiring).
				// Console-liveness heartbeat: kPing every 5 s. Pong
				// silence >15 s logs a wedge warning here; the firmware
				// self-reboots at 30 s of frame silence (the reboot is
				// the recovery — tetherd keeps the port and resumes on
				// the fresh enumeration).
				transport.StartHeartbeat()
				if cfg.Serial.Verbose {
					if err := transport.SetVerbose(true); err != nil {
						logger.Warn("tetherd: kVerbose send failed", "err", err)
					}
				}
			}
		}

	}

	// Codec (real Opus if built with -tags opus, else mock).
	codecInstance := newCodec(logger)

	// STT: prefer network voice service, fall back to build-tag impl.
	sttInstance := newSTT(*cfg, logger)

	// TTS: prefer network voice service, fall back to Piper subprocess.
	ttsInstance := newTTS(*cfg, logger)

	// Forge (real HTTP if built with -tags forge, else mock).
	forgeClient := newForge(cfg.Forge, logger)

	// Conversation store (in-memory for v1).
	store := conv.NewMemStore()

	// Operator web console (optional; [web] enabled = true).
	var webCfg webui.Config
	if cfg.Web.Enabled {
		sttHealth := cfg.Web.STTHealthURL
		if sttHealth == "" {
			sttHealth = cfg.Voice.STTURL
		}
		webCfg = webui.Config{Addr: cfg.Web.Addr, STTHealthURL: sttHealth,
			BridgeError: bridgeErr, TilesDir: cfg.Web.TilesDir,
			SendRollcall: func() error {
				if DaemonMeshtastic == nil {
					return fmt.Errorf("meshtastic disabled")
				}
				return DaemonMeshtastic.Rollcall()
			},
			SendCommand: func(text string) error {
				if sendRaw == nil {
					return fmt.Errorf("bridge unavailable")
				}
				// Raw-payload UI_UPDATE: the M5's CMD: hook
				// interprets the literal text (e.g. "CMD:PTT").
				env := &protocolpb.Envelope{
					ProtocolVersion: 1,
					TargetId:        &protocolpb.NodeId{Value: 0xFFFF},
					SenderId:        &protocolpb.NodeId{Value: 0x0002},
					ConversationId:  []byte("tethercmd0000000"),
					MessageId:       uint32(time.Now().UnixNano() & 0xFFFFFFFF),
					SeqNum:          0,
					TotalSeqs:       1,
					MsgType:         protocolpb.MsgType_MSG_TYPE_UI_UPDATE,
					Payload:         []byte(text),
				}
				// The handheld's RX window is contended (it is
				// usually mid-PTT-session TX when a command
				// arrives), so a single copy of a 41-byte frame
				// is lost roughly half the time. Three copies
				// ~1.2 s apart land in independent radio windows;
				// the M5's CMD: hook is idempotent per second
				// (a repeat within the PTT's own auto-release
				// window is ignored by the state machine).
				var err error
				for i := 0; i < 3; i++ {
					if i > 0 {
						time.Sleep(1200 * time.Millisecond)
					}
					err = sendRaw(env)
					if err != nil {
						break
					}
				}
				return err
			}}
		for _, n := range cfg.Web.Nodes {
			kind := n.Kind
			if kind == "" {
				kind = "base"
			}
			webCfg.Nodes = append(webCfg.Nodes, webui.Node{
				Name: n.Name, Kind: kind, Lat: n.Lat, Lon: n.Lon,
			})
		}
	}

	dc := DaemonConfig{
		Meshtastic: cfg.Meshtastic,
		Bridge:     bridge,
		Store:      store,
		Forge:      forgeClient,
		STT:        sttInstance,
		TTS:        ttsInstance,
		Codec:      codecInstance,
		Logger:     logger,
		AckTimeout: 0, // use Sender default (2s)
		MaxRetry:   0, // use Sender default (5)
		SenderID:   0x0002,
		TargetID:   0xFFFF,
		SerialPort: cfg.Serial.Port,
		Web:        webCfg,
	}
	cleanup := func() {
		bridgeCleanup()
		forgeClient.Close()
		codecInstance.Close()
	}
	return dc, cleanup, nil
}

// defaultPreset returns the LoRa preset (SF11/BW125/CR4/8, 20 dBm,
// sync 0xF3 — research.md §6.1).
func defaultPresetFor(cfg *Config) radio.Preset {
	p := radio.Preset{
		SpreadingFactor: 11,
		BandwidthHz:     125000,
		CodingRate:      8,
		TxPowerDbm:      20,
		SyncWord:        0xF3,
	}
	if cfg != nil {
		if cfg.Radio.SF >= 7 && cfg.Radio.SF <= 12 {
			p.SpreadingFactor = uint8(cfg.Radio.SF)
		}
		switch cfg.Radio.Bandwidth {
		case 125000, 250000, 500000:
			p.BandwidthHz = uint32(cfg.Radio.Bandwidth)
		}
		if cfg.Radio.CR >= 5 && cfg.Radio.CR <= 8 {
			p.CodingRate = uint8(cfg.Radio.CR)
		}
		if cfg.Radio.Sync != 0 {
			p.SyncWord = uint8(cfg.Radio.Sync)
		}
		if cfg.Radio.FrequencyHz >= 150_000_000 && cfg.Radio.FrequencyHz <= 960_000_000 {
			p.FrequencyHz = uint32(cfg.Radio.FrequencyHz)
		}
		if cfg.Radio.FrequencyHz >= 150_000_000 && cfg.Radio.FrequencyHz <= 960_000_000 {
			p.FrequencyHz = uint32(cfg.Radio.FrequencyHz)
		}
	}
	return p
}

func defaultPreset() radio.Preset { return defaultPresetFor(nil) }

// Codec factory (build-tag dispatched).

func newCodec(logger *slog.Logger) codec.Opus {
	c, err := newCodecImpl()
	if err != nil {
		logger.Warn("tetherd: codec init failed, using mock", "err", err)
		return codec.NewMock()
	}
	return c
}

// STT factory.
//
// When [voice] stt_url is configured, use the HTTP client (network
// Parakeet service). Otherwise fall back to the build-tag dispatched
// impl (cgo Parakeet with -tags parakeet, or Mock).

func newSTT(cfg Config, logger *slog.Logger) stt.Transcriber {
	if cfg.Voice.STTURL != "" {
		s, err := stt.NewParakeetHTTP(stt.ParakeetHTTPConfig{
			URL:   cfg.Voice.STTURL,
			Model: cfg.Voice.STTModel,
		})
		if err != nil {
			logger.Warn("tetherd: voice STT init failed, using mock", "err", err)
			return stt.NewMock()
		}
		logger.Info("tetherd: using network STT", "url", cfg.Voice.STTURL)
		return s
	}
	s, err := newSTTImpl(cfg.STT)
	if err != nil {
		logger.Warn("tetherd: STT init failed, using mock", "err", err)
		return stt.NewMock()
	}
	return s
}

// TTS factory.
//
// When [voice] tts_url is configured, use the HTTP client (network
// Kokoro service). Otherwise fall back to Piper subprocess.

func newTTS(cfg Config, logger *slog.Logger) tts.Synthesizer {
	if cfg.Voice.TTSURL != "" {
		s, err := tts.NewKokoroHTTP(tts.KokoroHTTPConfig{
			URL:   cfg.Voice.TTSURL,
			Voice: cfg.Voice.Voice,
		})
		if err != nil {
			logger.Warn("tetherd: voice TTS init failed, using mock", "err", err)
			return tts.NewMock()
		}
		logger.Info("tetherd: using network TTS", "url", cfg.Voice.TTSURL, "voice", cfg.Voice.Voice)
		return s
	}
	if cfg.TTS.PiperBinary == "" {
		logger.Warn("tetherd: no piper binary or voice TTS configured, using mock TTS")
		return tts.NewMock()
	}
	s, err := tts.NewPiper(tts.PiperConfig{
		BinaryPath: cfg.TTS.PiperBinary,
		VoicePath:  cfg.TTS.Voice,
	})
	if err != nil {
		logger.Warn("tetherd: piper init failed, using mock", "err", err)
		return tts.NewMock()
	}
	return s
}

// Forge factory (build-tag dispatched).

func newForge(cfg ForgeConfig, logger *slog.Logger) forge.Client {
	c := newForgeImpl(cfg.APIURL)
	if cfg.APIKey != "" {
		if _, err := c.Login(context.Background(), cfg.APIKey); err != nil {
			logger.Warn("tetherd: forge login failed, using mock", "err", err)
			return forge.NewMockClient()
		}
	} else {
		logger.Warn("tetherd: no forge API key configured, using mock")
		return forge.NewMockClient()
	}
	return c
}

func init() {
	if _, err := os.Stat("/dev"); err != nil {
		os.Stderr.Write([]byte("tetherd: no /dev directory — serial transport will fail\n"))
	}
}
