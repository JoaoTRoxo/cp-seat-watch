package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// FlexString unmarshals a JSON string or number into a Go string.
type FlexString string

func (f *FlexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "null" || trimmed == "" {
		*f = ""
		return nil
	}
	var s string
	if err := json.Unmarshal(data, &s); err == nil {
		*f = FlexString(s)
		return nil
	}
	var n json.Number
	if err := json.Unmarshal(data, &n); err == nil {
		*f = FlexString(n.String())
		return nil
	}
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*f = FlexString(strconv.FormatBool(b))
		return nil
	}
	return fmt.Errorf("cannot decode %s as string", trimmed)
}

type DateSpec struct {
	Mode string `json:"mode"`
	Days int    `json:"days"`
	From string `json:"from"`
	To   string `json:"to"`
}

type Journey struct {
	Origin      string       `json:"origin"`
	Destination string       `json:"destination"`
	Dates       DateSpec     `json:"dates"`
	Weekdays    []string     `json:"weekdays"`
	TimeWindow  []string     `json:"time_window"`
	Services    []string     `json:"services"`
	Train       []FlexString `json:"train"`
	GreenPass   bool         `json:"green_pass"`
	TravelClass int          `json:"travel_class"`
	Passengers  int          `json:"passengers"`
}

type Passenger struct {
	Name          string     `json:"name"`
	IDType        string     `json:"id_type"`
	IDDesignation string     `json:"id_designation"`
	IDNumber      FlexString `json:"id_number"`
	Mobile        FlexString `json:"mobile"`
}

type Poll struct {
	IntervalSeconds int      `json:"interval_seconds"`
	JitterSeconds   *int     `json:"jitter_seconds"`
	ActiveHours     []string `json:"active_hours"`
}

type Telegram struct {
	BotToken string     `json:"bot_token"`
	ChatID   FlexString `json:"chat_id"`
}

type Config struct {
	Journey     Journey    `json:"journey"`
	AutoReserve bool       `json:"auto_reserve"`
	CPCard      FlexString `json:"cp_card"`
	Passenger   Passenger  `json:"passenger"`
	Poll        Poll       `json:"poll"`
	Telegram    Telegram   `json:"telegram"`
	Language    string     `json:"language"`
	StateFile   string     `json:"state_file"`
	Stateless   bool       `json:"stateless,omitempty"`

	// BaseDir is the directory from which relative runtime files (state.json,
	// session.json, probe.json, confirmed.json) are resolved. Not serialized.
	BaseDir string `json:"-"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no config at %s — copy config.example.json to config.json first", path)
		}
		return nil, err
	}
	var cfg Config
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	abs, err := filepath.Abs(path)
	if err == nil {
		cfg.BaseDir = filepath.Dir(abs)
	} else {
		cfg.BaseDir = filepath.Dir(path)
	}
	cfg.ApplyDefaults()
	return &cfg, nil
}

func (c *Config) ApplyDefaults() {
	if c.Language == "" {
		c.Language = "en"
	}
	if c.StateFile == "" && !c.Stateless {
		c.StateFile = "state.json"
	}
	if c.Journey.TravelClass == 0 {
		c.Journey.TravelClass = 2
	}
	if c.Journey.Passengers == 0 {
		c.Journey.Passengers = 1
	}
	if len(c.Journey.TimeWindow) < 2 {
		c.Journey.TimeWindow = []string{"00:00", "23:59"}
	}
	if c.Journey.Dates.Mode == "" {
		c.Journey.Dates.Mode = "next_days"
	}
	if c.Journey.Dates.Days == 0 {
		c.Journey.Dates.Days = 7
	}
	if c.Passenger.IDType == "" {
		c.Passenger.IDType = "CC"
	}
	if c.Passenger.IDDesignation == "" {
		c.Passenger.IDDesignation = "Cartão de Cidadão"
	}
	if c.Poll.IntervalSeconds == 0 {
		c.Poll.IntervalSeconds = 60
	}
	if c.Poll.JitterSeconds == nil {
		five := 5
		c.Poll.JitterSeconds = &five
	}
	if len(c.Poll.ActiveHours) < 2 {
		c.Poll.ActiveHours = []string{"00:00", "23:59"}
	}
	if c.BaseDir == "" {
		c.BaseDir = "."
	}
}

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if v := os.Getenv(k); v != "" {
			return v
		}
	}
	return ""
}

// ApplyEnv overlays secret/runtime fields from environment variables so
// non-secret journey config can stay declarative (e.g. in NixOS) while tokens
// and personal identifiers come from an EnvironmentFile / agenix secret.
func (c *Config) ApplyEnv() {
	if v := firstEnv("CP_TELEGRAM_BOT_TOKEN", "TELEGRAM_BOT_TOKEN"); v != "" {
		c.Telegram.BotToken = v
	}
	if v := firstEnv("CP_TELEGRAM_CHAT_ID", "TELEGRAM_CHAT_ID"); v != "" {
		c.Telegram.ChatID = FlexString(v)
	}
	if v := os.Getenv("CP_CARD"); v != "" {
		c.CPCard = FlexString(v)
	}
	if v := os.Getenv("CP_PASSENGER_NAME"); v != "" {
		c.Passenger.Name = v
	}
	if v := os.Getenv("CP_PASSENGER_ID_TYPE"); v != "" {
		c.Passenger.IDType = v
	}
	if v := os.Getenv("CP_PASSENGER_ID_DESIGNATION"); v != "" {
		c.Passenger.IDDesignation = v
	}
	if v := os.Getenv("CP_PASSENGER_ID"); v != "" {
		c.Passenger.IDNumber = FlexString(v)
	}
	if v := os.Getenv("CP_PASSENGER_MOBILE"); v != "" {
		c.Passenger.Mobile = FlexString(v)
	}
	if v := os.Getenv("STATE_DIRECTORY"); v != "" {
		c.BaseDir = v
	}
}

func (c *Config) ResolvePath(p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(c.BaseDir, p)
}
