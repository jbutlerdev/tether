// config.go — tetherd configuration (TOML).
//
// The config schema matches research.md §13.5. The daemon loads it
// from tetherd.toml (path overridable with --config). In production
// mode (build tag `production`) the daemon reads the config and wires
// real implementations; in mock mode (default) the config is ignored
// and all mocks are used.
package main

import (
	"fmt"
	"os"

	"github.com/BurntSushi/toml"
)

// Config is the tetherd configuration loaded from tetherd.toml.
type Config struct {
	Serial        SerialConfig        `toml:"serial"`
	Forge         ForgeConfig         `toml:"forge"`
	Voice         VoiceConfig         `toml:"voice"`
	STT           STTConfig           `toml:"stt"`
	TTS           TTSConfig           `toml:"tts"`
	Audio         AudioConfig         `toml:"audio"`
	Conversations ConversationsConfig `toml:"conversations"`
	Web           WebConfig           `toml:"web"`
	History       HistoryConfig       `toml:"history"`
	Radio         RadioConfig         `toml:"radio"`
	Meshtastic    MeshtasticConfig    `toml:"meshtastic"`
}

// WebConfig is the operator web console (link state of both radios,
// LoRa envelope traffic, STT transcripts). When Enabled, tetherd
// serves the console on Addr.
type WebConfig struct {
	Enabled bool   `toml:"enabled"`
	Addr    string `toml:"addr"` // e.g. "0.0.0.0:8430"
	// STTHealthURL is probed at <url>/health for the console's STT
	// card. Empty falls back to [voice] stt_url.
	STTHealthURL string `toml:"stt_health_url"`
	// Nodes position the fleet on the console's map tab. Positions
	// are declared here until position packets exist in the wire
	// protocol; the map overlays live link/transcript state on top.
	Nodes []MapNode `toml:"node"`
	// TilesDir points at an on-disk OSM tile cache (z/x/y.png) for
	// offline map rendering (served at /tiles/). Empty = public
	// tile CDN. See webui.Config.TilesDir for why tiles live on
	// disk and never in git.
	TilesDir string `toml:"tiles_dir"`
}

// MapNode is one marker on the console map view.
type MapNode struct {
	Name string  `toml:"name"`
	Kind string  `toml:"kind"` // "base" (default) | "handheld"
	Lat  float64 `toml:"lat"`
	Lon  float64 `toml:"lon"`
}

// MeshtasticConfig switches the bridge from the bespoke tether
// frame protocol to a STOCK Meshtastic node on USB serial (the PTP
// architecture in docs/MESHTASTIC-PTP.md). When Enabled, tetherd
// skips the legacy frame-protocol transport entirely (it would fight
// the Meshtastic console over the same port) and drives the board via
// the native 0x94C3 ToRadio/FromRadio protobuf stream instead.
// HistoryConfig configures the position-history store backing the
// console map's track view (internal/history).
type HistoryConfig struct {
	Enabled bool   `toml:"enabled"`
	Path    string `toml:"path"`
	// Days of history to keep (pruned at load). Default 30.
	Days int `toml:"days"`
}

// MeshtasticConfig drives the native-Meshtastic bridge.
//
// Vendor: USB idVendor used to RESOLVE Port on every attach attempt
// (nRF52840 boards re-enumerate across /dev/ttyACM*). "239a"
// (Adafruit/RAK) is the default; set "off" to use Port verbatim.
type MeshtasticConfig struct {
	Enabled bool   `toml:"enabled"`
	Port    string `toml:"port"`
	Vendor string `toml:"vendor"`
	// HeartbeatSeconds overrides the 200s ToRadio{heartbeat}
	// cadence (keep well under the firmware console timeout).
	HeartbeatSeconds int `toml:"heartbeat_seconds"`
	// Baud for the console; Meshtastic nrf52 uses 115200.
	Baud int `toml:"baud"`
	// M5Name is the long/short name of the handheld's Meshtastic
	// node; when seen recently it lights the console's M5 pill.
	// Case-insensitive substring match.
	M5Name string `toml:"m5_name"`
	// M5Serial: console port of the docked handheld (e.g.
	// /dev/ttyACM1). When set, tetherd periodically attaches there
	// just long enough to send set_time_only — the only way to heal
	// the RTC of an ESP32 node without a backup cell, since 2.7
	// rejects every unauthorized OTA AdminMessage. The port is
	// released between heals so the phone app / CLI keep working.
	M5Serial string `toml:"m5_serial"`
	// DockSerial: console port of a second docked node (the oracle
	// on its CH9102 UART bridge). Healed like M5Serial, no vendor
	// pinning (USB-bridge port names are stable).
	DockSerial string `toml:"dock_serial"`
	// FleetNeighbors: operator-asserted neighbour table injected on
	// every dock heal ("hexnum:snr,hexnum:snr,..."). Keeps handheld
	// screens honest even where the firmware neighbor_info loop is
	// dead (some ESP32 builds report the module enabled yet never
	// send port 71).
	FleetNeighbors string `toml:"fleet_neighbors"`
	// Base-station presence: fixed lat/lon (degrees) for the bridge's
	// periodic POSITION_APP broadcast, and its period. PingMinutes 0
	// disables; -1-style negative also disables via the adapter guard.
	Lat         float64 `toml:"lat"`
	Lon         float64 `toml:"lon"`
	PingMinutes int     `toml:"ping_minutes"`
	// LinkStaleMinutes is THE liveness window for every console
	// status (node list AND the MVS pill) — one clock, derived from
	// the Meshtastic client's merged last-heard. Default 10.
	LinkStaleMinutes int `toml:"link_stale_minutes"`
}

// SerialConfig is the USB-serial port to the RAK4631 bridge.
type SerialConfig struct {
	Port string `toml:"port"`
	Baud int    `toml:"baud"`
	// Verbose turns on the bridge's diagnostic printf firehose via
	// kVerbose at init. Leave false in production: the printf storm
	// starves TinyUSB CDC-OUT servicing on the nRF52840 cooperative
	// loop and is the suspected console-wedge trigger.
	Verbose bool `toml:"verbose"`
}

// RadioConfig overrides the LoRa air parameters pushed to the bridge
// via kSetConfig at Init. Zero fields keep the research.md §6.1
// defaults (SF11/BW125/CR4:8/sync 0xF3). The handheld matches these
// over the air via CMD:MESH / CMD:TETHER, whose profiles are
// SF11/BW250/CR4:5/sync 0x2B — set these to the same values to run
// the LONG_FAST-class link (2x throughput; SF11/BW125 takes ~1 min
// per 62 B chunk with ACK round-trips).
type RadioConfig struct {
	SF        int `toml:"sf"`
	Bandwidth int `toml:"bandwidth_hz"`
	CR        int `toml:"coding_rate"`
	Sync      int `toml:"sync_word"`
	// FrequencyHz overrides the derived channel frequency when non-zero
	// (bridge kSetConfig payload[5..8]).
	FrequencyHz int `toml:"frequency_hz"`
}

// ForgeConfig is the forge HTTP + SSE client.
type ForgeConfig struct {
	APIURL string `toml:"api_url"`
	APIKey string `toml:"api_key"`
}

// VoiceConfig is the network STT + TTS service (lab/ct/voice).
// When STTURL and TTSURL are set, the daemon uses the HTTP clients
// instead of the in-process cgo Parakeet / subprocess Piper. This is
// the preferred production path — the voice container has the models
// loaded with GPU acceleration and micro-batching.
type VoiceConfig struct {
	STTURL   string `toml:"stt_url"`
	TTSURL   string `toml:"tts_url"`
	Voice    string `toml:"voice"`     // Kokoro voice ID (default: af_heart)
	STTModel string `toml:"stt_model"` // Parakeet model name (default: service default)
}

// STTConfig is the Parakeet-TDT STT engine.
type STTConfig struct {
	ModelDir string `toml:"model_dir"`
	Threads  int    `toml:"threads"`
}

// TTSConfig is the Piper TTS engine.
type TTSConfig struct {
	PiperBinary string `toml:"piper_binary"`
	Voice       string `toml:"voice"`
	ChunkChars  int    `toml:"chunk_chars"`
}

// AudioConfig is the virtual audio routing.
type AudioConfig struct {
	Sink       string `toml:"sink"`
	SampleRate int    `toml:"sample_rate"`
	Channels   int    `toml:"channels"`
}

// ConversationsConfig is the conversation limits.
type ConversationsConfig struct {
	MaxActive      int     `toml:"max_active"`
	HistoryPerConv int     `toml:"history_per_conv"`
	DefaultVolume  float64 `toml:"default_volume"`
}

// LoadConfig reads and parses a TOML config file. Returns a Config
// with defaults applied for any missing fields.
func LoadConfig(path string) (*Config, error) {
	cfg := defaultConfig()
	if path == "" {
		return cfg, nil
	}
	if _, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("tetherd: config file not found: %s", path)
	}
	if _, err := toml.DecodeFile(path, cfg); err != nil {
		return nil, fmt.Errorf("tetherd: parse config: %w", err)
	}
	return cfg, nil
}

// defaultConfig returns a Config with sane defaults.
func defaultConfig() *Config {
	return &Config{
		Meshtastic: MeshtasticConfig{Baud: 115200, M5Name: "MVS", PingMinutes: 15},
		Serial: SerialConfig{
			Port: "/dev/ttyACM0",
			Baud: 921600,
		},
		Forge: ForgeConfig{
			APIURL: "http://localhost:8080",
		},
		Voice: VoiceConfig{
			Voice: "af_heart",
		},
		STT: STTConfig{
			Threads: 4,
		},
		TTS: TTSConfig{
			ChunkChars: 80,
		},
		Audio: AudioConfig{
			Sink:       "tether_in",
			SampleRate: 8000,
			Channels:   1,
		},
		Conversations: ConversationsConfig{
			MaxActive:      16,
			HistoryPerConv: 50,
			DefaultVolume:  0.6,
		},
		Web: WebConfig{
			Enabled: false,
			Addr:    "0.0.0.0:8430",
		},
	}
}
