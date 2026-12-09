package main

import (
	"os"
	"path/filepath"
	"testing"

	"cp-seat-watch/internal/config"
)

func TestParseArgs(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantCmd string
		check   func(t *testing.T, o cliOpts)
	}{
		{
			name:    "default watch",
			args:    nil,
			wantCmd: "watch",
		},
		{
			name:    "subcommand check with config before",
			args:    []string{"-c", "/tmp/my.json", "check"},
			wantCmd: "check",
			check: func(t *testing.T, o cliOpts) {
				if o.configPath != "/tmp/my.json" {
					t.Fatalf("configPath = %q", o.configPath)
				}
			},
		},
		{
			name:    "subcommand check with config after",
			args:    []string{"check", "--config", "/tmp/other.json"},
			wantCmd: "check",
			check: func(t *testing.T, o cliOpts) {
				if o.configPath != "/tmp/other.json" {
					t.Fatalf("configPath = %q", o.configPath)
				}
			},
		},
		{
			name:    "legacy --check flag",
			args:    []string{"--check"},
			wantCmd: "check",
		},
		{
			name:    "subcommand stations multi-word",
			args:    []string{"stations", "lisboa", "oriente"},
			wantCmd: "stations",
			check: func(t *testing.T, o cliOpts) {
				if o.stations != "lisboa oriente" {
					t.Fatalf("stations = %q", o.stations)
				}
			},
		},
		{
			name:    "legacy --stations",
			args:    []string{"--stations", "porto"},
			wantCmd: "stations",
			check: func(t *testing.T, o cliOpts) {
				if o.stations != "porto" {
					t.Fatalf("stations = %q", o.stations)
				}
			},
		},
		{
			name:    "login remember",
			args:    []string{"login", "--remember"},
			wantCmd: "login",
			check: func(t *testing.T, o cliOpts) {
				if !o.remember {
					t.Fatalf("expected remember=true")
				}
			},
		},
		{
			name:    "legacy --login --remember",
			args:    []string{"--login", "--remember"},
			wantCmd: "login",
			check: func(t *testing.T, o cliOpts) {
				if !o.remember {
					t.Fatalf("expected remember=true")
				}
			},
		},
		{
			name:    "reserve with selectors",
			args:    []string{"reserve", "--date", "2026-11-24", "--departure", "15:39", "--train", "523"},
			wantCmd: "reserve",
			check: func(t *testing.T, o cliOpts) {
				if o.date != "2026-11-24" || o.departure != "15:39" || o.train != "523" {
					t.Fatalf("unexpected opts: %+v", o)
				}
			},
		},
		{
			name:    "stateless quiet daemon flags",
			args:    []string{"-c", "/nix/store/cfg.json", "--stateless", "--quiet"},
			wantCmd: "watch",
			check: func(t *testing.T, o cliOpts) {
				if o.configPath != "/nix/store/cfg.json" || !o.stateless || !o.quiet {
					t.Fatalf("unexpected opts: %+v", o)
				}
			},
		},
		{
			name:    "flags before subcommand",
			args:    []string{"--stateless", "-q", "once", "--state-dir", "/var/lib/cp"},
			wantCmd: "once",
			check: func(t *testing.T, o cliOpts) {
				if !o.stateless || !o.quiet || o.stateDir != "/var/lib/cp" {
					t.Fatalf("unexpected opts: %+v", o)
				}
			},
		},
		{
			name:    "bot subcommand with config",
			args:    []string{"bot", "-c", "/nix/store/cfg.json", "--quiet"},
			wantCmd: "bot",
			check: func(t *testing.T, o cliOpts) {
				if o.configPath != "/nix/store/cfg.json" || !o.quiet {
					t.Fatalf("unexpected opts: %+v", o)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, o, err := parseArgs(tc.args)
			if err != nil {
				t.Fatalf("parseArgs(%v) error: %v", tc.args, err)
			}
			if cmd != tc.wantCmd {
				t.Fatalf("cmd = %q, want %q", cmd, tc.wantCmd)
			}
			if tc.check != nil {
				tc.check(t, o)
			}
		})
	}
}

func TestLoadExampleConfig(t *testing.T) {
	cfg, err := config.Load("config.example.json")
	if err != nil {
		t.Fatalf("load config.example.json: %v", err)
	}
	if cfg.Journey.Origin != "Lisboa Oriente" || cfg.Journey.Destination != "Coimbra-B" {
		t.Fatalf("unexpected journey: %+v", cfg.Journey)
	}
	if cfg.Journey.TravelClass != 2 || cfg.Journey.Passengers != 1 || !cfg.Journey.GreenPass {
		t.Fatalf("unexpected defaults/fields: %+v", cfg.Journey)
	}
	if cfg.Poll.IntervalSeconds != 60 || *cfg.Poll.JitterSeconds != 5 {
		t.Fatalf("unexpected poll: %+v", cfg.Poll)
	}
}

func TestLoadExistingRuntimeConfigIfPresent(t *testing.T) {
	if _, err := os.Stat("config.json"); err != nil {
		t.Skip("no local config.json")
	}
	cfg, err := config.Load("config.json")
	if err != nil {
		t.Fatalf("local config.json must parse cleanly: %v", err)
	}
	if cfg.BaseDir == "" || !filepath.IsAbs(cfg.BaseDir) {
		t.Fatalf("expected absolute BaseDir, got %q", cfg.BaseDir)
	}
}
