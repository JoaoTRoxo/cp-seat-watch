package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"cp-seat-watch/internal/auth"
	"cp-seat-watch/internal/bot"
	"cp-seat-watch/internal/config"
	"cp-seat-watch/internal/cp"
	"cp-seat-watch/internal/reserve"
	"cp-seat-watch/internal/telegram"
	"cp-seat-watch/internal/watch"
)

type cliOpts struct {
	configPath   string
	stateDir     string
	stateless    bool
	quiet        bool
	verbose      bool
	check        bool
	once         bool
	testTelegram bool
	stations     string
	login        bool
	remember     bool
	forget       bool
	whoami       bool
	probe        bool
	reserve      bool
	date         string
	departure    string
	train        string
}

func usage() {
	fmt.Fprintf(os.Stderr, `cp-seat-watch — watch cp.pt for seats and auto-reserve Green Rail Pass trains.

Usage:
  cp-seat-watch [command] [flags]

Commands:
  bot             Run the interactive Telegram bot (idle until commanded)
  watch           Run the watcher loop forever (default when no command is given)
  check           Print current availability table, no alerts
  once            Run a single poll and exit
  stations QUERY  Look up CP station names and codes
  test-telegram   Verify Telegram bot credentials
  login           Log in to cp.pt and store tokens in session.json
  forget          Delete saved credentials from ~/.config/cp-seat-watch
  whoami          Show what CP knows about the logged-in account
  probe           Build cart, apply Green Rail Pass, report total, then cancel
  reserve         Build cart, apply Green Rail Pass, and confirm if €0

Common flags:
  -c, --config PATH    Path to config.json (default: config.json)
  --state-dir PATH     Directory for runtime files (default: $STATE_DIRECTORY or config dir)
  --stateless          Keep state and tokens in memory only (zero disk writes)
  -q, --quiet          Suppress routine stdout logs
  -v, --verbose        Log every poll cycle

Login flags:
  --remember           With login: save password (0600) for 30-minute re-login

Probe / Reserve flags:
  --date YYYY-MM-DD    Departure date
  --departure HH:MM    Departure time
  --train N            Train number (e.g. 523)

Legacy flags (--check, --once, --stations, --test-telegram, --login, --forget,
--whoami, --probe, --reserve) are also accepted directly without a subcommand.
`)
}

func registerCommonFlags(fs *flag.FlagSet, o *cliOpts) {
	fs.StringVar(&o.configPath, "c", o.configPath, "path to config.json")
	fs.StringVar(&o.configPath, "config", o.configPath, "path to config.json")
	fs.StringVar(&o.stateDir, "state-dir", o.stateDir, "directory for runtime state/session files")
	fs.BoolVar(&o.stateless, "stateless", o.stateless, "run purely in memory with zero disk writes")
	fs.BoolVar(&o.quiet, "q", o.quiet, "suppress routine stdout logs")
	fs.BoolVar(&o.quiet, "quiet", o.quiet, "suppress routine stdout logs")
	fs.BoolVar(&o.verbose, "v", o.verbose, "log every poll cycle")
	fs.BoolVar(&o.verbose, "verbose", o.verbose, "log every poll cycle")
}

func registerReserveFlags(fs *flag.FlagSet, o *cliOpts) {
	fs.StringVar(&o.date, "date", "", "YYYY-MM-DD")
	fs.StringVar(&o.departure, "departure", "", "HH:MM of the train")
	fs.StringVar(&o.train, "train", "", "train number, e.g. 523")
}

func parseArgs(args []string) (string, cliOpts, error) {
	o := cliOpts{configPath: "config.json"}
	subcommands := map[string]bool{
		"bot": true, "watch": true, "check": true, "once": true, "stations": true,
		"test-telegram": true, "login": true, "forget": true,
		"whoami": true, "probe": true, "reserve": true, "help": true,
	}

	// Allow common flags before a subcommand (e.g. `-c path watch`, `--stateless watch`).
	rest := args
	for len(rest) > 0 {
		arg := rest[0]
		if (arg == "-c" || arg == "--config") && len(rest) >= 2 {
			o.configPath = rest[1]
			rest = rest[2:]
		} else if strings.HasPrefix(arg, "--config=") || strings.HasPrefix(arg, "-c=") {
			_, o.configPath, _ = strings.Cut(arg, "=")
			rest = rest[1:]
		} else if arg == "--state-dir" && len(rest) >= 2 {
			o.stateDir = rest[1]
			rest = rest[2:]
		} else if strings.HasPrefix(arg, "--state-dir=") {
			_, o.stateDir, _ = strings.Cut(arg, "=")
			rest = rest[1:]
		} else if arg == "--stateless" {
			o.stateless = true
			rest = rest[1:]
		} else if arg == "-q" || arg == "--quiet" {
			o.quiet = true
			rest = rest[1:]
		} else if arg == "-v" || arg == "--verbose" {
			o.verbose = true
			rest = rest[1:]
		} else {
			break
		}
	}

	if len(rest) > 0 && subcommands[rest[0]] {
		cmd := rest[0]
		fs := flag.NewFlagSet("cp-seat-watch "+cmd, flag.ContinueOnError)
		fs.Usage = usage
		registerCommonFlags(fs, &o)
		switch cmd {
		case "help":
			return "help", o, nil
		case "login":
			fs.BoolVar(&o.remember, "remember", false, "save password so watcher can log in again")
		case "probe", "reserve":
			registerReserveFlags(fs, &o)
		}
		if err := fs.Parse(rest[1:]); err != nil {
			return "", o, err
		}
		if cmd == "stations" {
			o.stations = strings.TrimSpace(strings.Join(fs.Args(), " "))
			if o.stations == "" {
				return "", o, fmt.Errorf("stations requires a search query, e.g. `cp-seat-watch stations porto`")
			}
		} else if fs.NArg() > 0 {
			return "", o, fmt.Errorf("unexpected arguments: %v", fs.Args())
		}
		return cmd, o, nil
	}

	// Root flag mode (also supports legacy --check, --login, etc.).
	fs := flag.NewFlagSet("cp-seat-watch", flag.ContinueOnError)
	fs.Usage = usage
	registerCommonFlags(fs, &o)
	fs.BoolVar(&o.check, "check", false, "print availability table")
	fs.BoolVar(&o.once, "once", false, "single poll, then exit")
	fs.BoolVar(&o.testTelegram, "test-telegram", false, "verify bot credentials")
	fs.StringVar(&o.stations, "stations", "", "search station names")
	fs.BoolVar(&o.login, "login", false, "log in and store tokens in session.json")
	fs.BoolVar(&o.remember, "remember", false, "with --login: save password")
	fs.BoolVar(&o.forget, "forget", false, "delete saved password")
	fs.BoolVar(&o.whoami, "whoami", false, "show CP account info")
	fs.BoolVar(&o.probe, "probe", false, "build cart, apply pass, then cancel")
	fs.BoolVar(&o.reserve, "reserve", false, "build cart, apply pass, and confirm if €0")
	registerReserveFlags(fs, &o)

	if err := fs.Parse(rest); err != nil {
		return "", o, err
	}
	if fs.NArg() > 0 {
		return "", o, fmt.Errorf("unknown command %q (run `cp-seat-watch help`)", fs.Arg(0))
	}

	switch {
	case o.login:
		return "login", o, nil
	case o.forget:
		return "forget", o, nil
	case o.whoami:
		return "whoami", o, nil
	case o.probe:
		return "probe", o, nil
	case o.reserve:
		return "reserve", o, nil
	case o.stations != "":
		return "stations", o, nil
	case o.testTelegram:
		return "test-telegram", o, nil
	case o.check:
		return "check", o, nil
	case o.once:
		return "once", o, nil
	default:
		return "watch", o, nil
	}
}

func sessionPathFor(o cliOpts) string {
	if o.stateDir != "" {
		return filepath.Join(o.stateDir, "session.json")
	}
	if sd := os.Getenv("STATE_DIRECTORY"); sd != "" {
		return filepath.Join(sd, "session.json")
	}
	abs, err := filepath.Abs(o.configPath)
	if err != nil {
		return filepath.Join(filepath.Dir(o.configPath), "session.json")
	}
	return filepath.Join(filepath.Dir(abs), "session.json")
}

func cmdLogin(sessionPath string, remember bool) int {
	credPath := auth.DefaultCredentialsPath()
	fmt.Println("CP login (same credentials as cp.pt / myCP)")
	if remember {
		fmt.Printf("  --remember: after a successful login your password is saved in plain text to\n"+
			"  %s (only your user can read it), so the watcher can\n"+
			"  log in again every 30 minutes. Ctrl-C to cancel.\n", credPath)
	}
	user := os.Getenv("CP_USER")
	if user == "" {
		fmt.Print("  email or CP card number: ")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		user = strings.TrimSpace(line)
	}
	pw := os.Getenv("CP_PASS")
	if pw == "" {
		var err error
		pw, err = auth.ReadPassword("  password: ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed reading password: %v\n", err)
			return 1
		}
	}

	a := auth.New(sessionPath)
	tok, err := a.Login(user, pw)
	if err != nil {
		fmt.Fprintf(os.Stderr, "login failed: %v\n", err)
		return 1
	}
	refreshStr := "?"
	if tok.RefreshExpiresIn > 0 {
		refreshStr = fmt.Sprintf("%d", tok.RefreshExpiresIn)
	}
	fmt.Printf("  ok — logged in; CP ends this session after 30 minutes (refresh window now %ss)\n", refreshStr)

	if remember {
		if err := auth.SaveCredentials(credPath, user, pw); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not save credentials: %v\n", err)
			return 1
		}
		fmt.Println("  saved — the watcher will log in again on its own. Remove with: cp-seat-watch forget")
	} else if _, _, ok := auth.SavedCredentials(credPath); !ok {
		fmt.Println("  note: nothing saved, so unattended runs stop when the session ends.")
		fmt.Println("  Use `cp-seat-watch login --remember` to let it log in again by itself.")
	}
	return 0
}

func cmdForget() int {
	credPath := auth.DefaultCredentialsPath()
	if err := os.Remove(credPath); err != nil && !os.IsNotExist(err) {
		fmt.Fprintf(os.Stderr, "failed removing %s: %v\n", credPath, err)
		return 1
	}
	fmt.Printf("removed %s\n", credPath)
	return 0
}

func pickTrip(r *reserve.Reserver, o cliOpts) (time.Time, cp.Trip, error) {
	w, err := watch.NewWatcher(r.Cfg, r.CP)
	if err != nil {
		return time.Time{}, cp.Trip{}, err
	}
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var days []time.Time
	if o.date != "" {
		d, err := time.ParseInLocation("2006-01-02", o.date, now.Location())
		if err != nil {
			return time.Time{}, cp.Trip{}, fmt.Errorf("invalid --date %q (expected YYYY-MM-DD)", o.date)
		}
		days = []time.Time{d}
	} else {
		days = []time.Time{today, today.AddDate(0, 0, 1)}
	}
	for _, day := range days {
		trips, err := r.CP.Search(w.Origin, w.Dest, day, w.Cls, w.Pax)
		if err != nil {
			return time.Time{}, cp.Trip{}, err
		}
		for _, trip := range trips {
			dep := trip.DepartureTime
			if o.departure != "" && dep != o.departure {
				continue
			}
			if o.train != "" && cp.TrainNumber(trip) != o.train {
				continue
			}
			if o.departure == "" && o.train == "" && !w.Matches(trip) {
				continue
			}
			if !cp.DepartureDT(day, dep).After(now) {
				continue
			}
			return day, trip, nil
		}
	}
	return time.Time{}, cp.Trip{}, fmt.Errorf("no matching train found (check --date/--departure/--train and the filters in config.json)")
}

func run(args []string) int {
	cmd, o, err := parseArgs(args)
	if err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}
	if cmd == "help" {
		usage()
		return 0
	}
	if o.quiet {
		cp.SetQuiet(true)
	}
	if cmd == "login" {
		return cmdLogin(sessionPathFor(o), o.remember)
	}
	if cmd == "forget" {
		return cmdForget()
	}

	cfg, err := config.Load(o.configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cfg.ApplyEnv()
	if o.stateDir != "" {
		cfg.BaseDir = o.stateDir
	}
	if o.stateless {
		cfg.Stateless = true
	}

	switch cmd {
	case "bot":
		b, err := bot.New(cfg, nil, nil, nil)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		b.Run(ctx)
		cp.Log("stopped")
		return 0

	case "stations":
		client := cp.NewTravelClient(cfg.Language, nil)
		list, err := client.Stations()
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed fetching stations: %v\n", err)
			return 1
		}
		q := cp.Norm(o.stations)
		for _, s := range list {
			if strings.Contains(cp.Norm(s.Designation), q) {
				fmt.Printf("%12s  %s\n", s.Code, s.Designation)
			}
		}
		return 0

	case "test-telegram":
		ok := telegram.Send(cfg.Telegram.BotToken, string(cfg.Telegram.ChatID),
			"✅ cp-seat-watch is connected.", false)
		if ok {
			fmt.Println("sent")
			return 0
		}
		fmt.Println("failed — check bot_token / chat_id")
		return 1

	case "whoami", "probe", "reserve":
		fe := cp.FetchFEConfig()
		r := reserve.NewReserver(fe, cfg, nil, nil, true)
		if r.Auth.Tokens.AccessToken == "" && r.Auth.Tokens.RefreshToken == "" {
			if _, _, ok := auth.SavedCredentials(r.Auth.CredentialsPath); !ok {
				fmt.Fprintln(os.Stderr, "not logged in — run: cp-seat-watch login")
				return 3
			}
		}
		if cmd == "whoami" {
			acct, err := r.Account()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			_ = enc.Encode(acct)
			return 0
		}
		day, trip, err := pickTrip(r, o)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Printf("%s → %s · %s %s %s %s\n",
			cfg.Journey.Origin, cfg.Journey.Destination,
			day.Format("2006-01-02"), trip.DepartureTime,
			cp.ServiceOf(trip), cp.TrainNumber(trip))
		res := r.Reserve(trip, day, cmd == "reserve")
		if !cfg.Stateless && res.Sale != nil && len(res.Sale.Raw) > 0 {
			_ = os.WriteFile(filepath.Join(cfg.BaseDir, "probe.json"), reserve.PrettyJSON(res.Sale.Raw), 0o644)
		}
		fmt.Printf("\n%s: %s\n", strings.ToUpper(res.Status), res.Message)
		if res.Status == reserve.StatusConfirmed {
			fmt.Println("Reservation is in myCP → My trips.")
		}
		return res.ExitCode()
	}

	w, err := watch.NewWatcher(cfg, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	w.Verbose = o.verbose

	switch cmd {
	case "check":
		w.Describe(false)
		w.PrintTable()
		return 0
	case "once":
		hits := w.Check()
		fmt.Printf("%d bookable trip(s).\n", len(hits))
		return 0
	default: // "watch"
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		w.Run(ctx)
		cp.Log("stopped")
		return 0
	}
}

func main() {
	os.Exit(run(os.Args[1:]))
}
