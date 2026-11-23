// Package bot implements an interactive Telegram bot for cp-seat-watch.
//
// Unlike the headless watcher loop, the bot starts idle and waits for user
// input on Telegram: listing all trains for a day, changing or swapping routes,
// probing availability, or starting a watch/auto-reserve job for a chosen train.
package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cp-seat-watch/internal/auth"
	"cp-seat-watch/internal/config"
	"cp-seat-watch/internal/cp"
	"cp-seat-watch/internal/reserve"
	"cp-seat-watch/internal/telegram"
	"cp-seat-watch/internal/watch"
)

const pageSize = 12

// WatchMode determines whether a watch job auto-reserves or only alerts.
type WatchMode string

const (
	ModeReserve WatchMode = "reserve"
	ModeAlert   WatchMode = "alert"
)

// WatchJob tracks one user-requested train watch/reservation task.
type WatchJob struct {
	Key         string    `json:"key"`
	Origin      string    `json:"origin"`
	OriginCode  string    `json:"origin_code"`
	Dest        string    `json:"dest"`
	DestCode    string    `json:"dest_code"`
	Date        string    `json:"date"` // YYYY-MM-DD
	TrainNumber string    `json:"train_number"`
	Departure   string    `json:"departure"` // HH:MM
	Arrival     string    `json:"arrival"`
	Service     string    `json:"service"`
	Mode        WatchMode `json:"mode"`
	GreenPass   bool      `json:"green_pass"`
	TravelClass int       `json:"travel_class"`
	Passengers  int       `json:"passengers"`
	CreatedAt   string    `json:"created_at"`

	// Runtime counters (in-memory only, never trigger disk writes).
	Attempts    int    `json:"-"`
	Errors      int    `json:"-"`
	FullNoted   bool   `json:"-"`
	Alerted     bool   `json:"-"`
	AuthAlerted bool   `json:"-"`
	LastNote    string `json:"-"`
}

type persistedState struct {
	Offset     int64                `json:"offset"`
	Origin     string               `json:"origin"`
	OriginCode string               `json:"origin_code"`
	Dest       string               `json:"dest"`
	DestCode   string               `json:"dest_code"`
	Paused     bool                 `json:"paused"`
	Jobs       map[string]*WatchJob `json:"jobs"`
}

// Bot coordinates Telegram long-polling and on-demand CP train watching.
type Bot struct {
	Cfg      *config.Config
	CP       cp.Searcher
	TG       *telegram.Client
	Reserver *reserve.Reserver
	ChatID   string
	Now      func() time.Time

	StatePath string
	Stateless bool

	mu         sync.Mutex
	offset     int64
	origin     string
	originCode string
	dest       string
	destCode   string
	paused     bool
	jobs       map[string]*WatchJob

	wakeCh chan struct{}
}

// New creates an interactive Bot using cfg defaults for route and polling.
func New(cfg *config.Config, searcher cp.Searcher, tg *telegram.Client, reserver *reserve.Reserver) (*Bot, error) {
	cfg.ApplyDefaults()
	if cfg.Telegram.BotToken == "" || cfg.Telegram.ChatID == "" {
		return nil, fmt.Errorf("telegram bot_token and chat_id are required for bot mode")
	}
	if searcher == nil {
		searcher = cp.NewTravelClient(cfg.Language, nil)
	}
	if tg == nil {
		api := os.Getenv("TELEGRAM_API")
		tg = telegram.NewClient(api, cfg.Telegram.BotToken)
	}
	if reserver == nil {
		// Keep auth tokens strictly in memory when CP_USER/CP_PASS are provided
		// so polling never writes session.json to disk.
		sessionPath := ""
		if !cfg.Stateless && (os.Getenv("CP_USER") == "" || os.Getenv("CP_PASS") == "") {
			sessionPath = filepath.Join(cfg.BaseDir, "session.json")
		}
		a := auth.New(sessionPath)
		a.Load()
		reserver = reserve.NewReserver(searcher.FE(), cfg, searcher, a, false)
		reserver.Stateless = true
	}

	statePath := ""
	if !cfg.Stateless && cfg.BaseDir != "" {
		statePath = filepath.Join(cfg.BaseDir, "bot-state.json")
	}

	b := &Bot{
		Cfg:       cfg,
		CP:        searcher,
		TG:        tg,
		Reserver:  reserver,
		ChatID:    string(cfg.Telegram.ChatID),
		Now:       time.Now,
		StatePath: statePath,
		Stateless: cfg.Stateless,
		origin:    cfg.Journey.Origin,
		dest:      cfg.Journey.Destination,
		jobs:      make(map[string]*WatchJob),
		wakeCh:    make(chan struct{}, 1),
	}
	if b.origin == "" {
		b.origin = "Coimbra-B"
	}
	if b.dest == "" {
		b.dest = "Lisboa Santa Apolonia"
	}
	b.loadState()
	return b, nil
}

func (b *Bot) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bot) wake() {
	select {
	case b.wakeCh <- struct{}{}:
	default:
	}
}

func (b *Bot) loadState() {
	if b.Stateless || b.StatePath == "" {
		return
	}
	raw, err := os.ReadFile(b.StatePath)
	if err != nil {
		return
	}
	var st persistedState
	if err := json.Unmarshal(raw, &st); err != nil {
		return
	}
	b.offset = st.Offset
	if st.Origin != "" {
		b.origin = st.Origin
		b.originCode = st.OriginCode
	}
	if st.Dest != "" {
		b.dest = st.Dest
		b.destCode = st.DestCode
	}
	b.paused = st.Paused
	if st.Jobs != nil {
		b.jobs = st.Jobs
	}
}

// saveStateLocked persists durable state (active watches, route, offset).
// Caller must hold b.mu.
func (b *Bot) saveStateLocked() {
	if b.Stateless || b.StatePath == "" {
		return
	}
	st := persistedState{
		Offset:     b.offset,
		Origin:     b.origin,
		OriginCode: b.originCode,
		Dest:       b.dest,
		DestCode:   b.destCode,
		Paused:     b.paused,
		Jobs:       b.jobs,
	}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return
	}
	tmp := b.StatePath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, b.StatePath)
}

func (b *Bot) resolveCurrentRoute() (origName, origCode, destName, destCode string, err error) {
	b.mu.Lock()
	origName, origCode = b.origin, b.originCode
	destName, destCode = b.dest, b.destCode
	b.mu.Unlock()

	changed := false
	if origCode == "" {
		origCode, err = b.CP.StationCode(origName)
		if err != nil {
			return "", "", "", "", err
		}
		changed = true
	}
	if destCode == "" {
		destCode, err = b.CP.StationCode(destName)
		if err != nil {
			return "", "", "", "", err
		}
		changed = true
	}
	if changed {
		b.mu.Lock()
		if b.origin == origName {
			b.originCode = origCode
		}
		if b.dest == destName {
			b.destCode = destCode
		}
		b.saveStateLocked()
		b.mu.Unlock()
	}
	return origName, origCode, destName, destCode, nil
}

// Run starts both the Telegram long-poller and the on-demand watch worker until ctx is cancelled.
func (b *Bot) Run(ctx context.Context) {
	_ = b.TG.SetMyCommands(ctx, []telegram.BotCommand{
		{Command: "trains", Description: "List trains for a day (today/tomorrow/YYYY-MM-DD)"},
		{Command: "status", Description: "Show route & active watches"},
		{Command: "route", Description: "Change route (e.g. Lisboa Oriente -> Coimbra-B)"},
		{Command: "swap", Description: "Swap origin and destination"},
		{Command: "watch", Description: "Watch & auto-reserve (e.g. /watch tomorrow 523)"},
		{Command: "stations", Description: "Search CP station names"},
		{Command: "pause", Description: "Pause active watches"},
		{Command: "resume", Description: "Resume paused watches"},
		{Command: "stop", Description: "Stop active watches"},
		{Command: "help", Description: "Show commands and quick actions"},
	})

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.watchLoop(ctx)
	}()

	cp.Log("telegram bot ready (idle until commanded)")
	for ctx.Err() == nil {
		if err := b.PollOnce(ctx, 25); err != nil && ctx.Err() == nil {
			cp.Log("telegram poll error: %v", err)
			if !sleepCtx(ctx, 10*time.Second) {
				break
			}
		}
	}
	wg.Wait()
}

// PollOnce fetches one batch of Telegram updates and processes them.
func (b *Bot) PollOnce(ctx context.Context, timeoutSec int) error {
	b.mu.Lock()
	offset := b.offset
	b.mu.Unlock()

	updates, err := b.TG.GetUpdates(ctx, offset, timeoutSec)
	if err != nil {
		return err
	}
	if len(updates) == 0 {
		return nil
	}
	for _, u := range updates {
		b.mu.Lock()
		if u.UpdateID+1 > b.offset {
			b.offset = u.UpdateID + 1
		}
		b.mu.Unlock()

		if u.Message != nil {
			b.handleMessage(ctx, u.Message)
		} else if u.CallbackQuery != nil {
			b.handleCallback(ctx, u.CallbackQuery)
		}
	}
	b.mu.Lock()
	b.saveStateLocked()
	b.mu.Unlock()
	return nil
}

func (b *Bot) authorizedChat(chatID int64) bool {
	return strconv.FormatInt(chatID, 10) == b.ChatID
}

// ---- Message Commands ----

func (b *Bot) handleMessage(ctx context.Context, msg *telegram.Message) {
	if !b.authorizedChat(msg.Chat.ID) {
		return
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" {
		return
	}
	fields := strings.Fields(text)
	cmd := strings.ToLower(fields[0])
	if idx := strings.IndexByte(cmd, '@'); idx >= 0 {
		cmd = cmd[:idx]
	}
	rest := strings.TrimSpace(strings.TrimPrefix(text, fields[0]))

	switch cmd {
	case "/start", "/help":
		b.sendHelp(ctx)
	case "/trains", "/list", "/check":
		b.cmdTrains(ctx, rest)
	case "/route":
		b.cmdRoute(ctx, rest)
	case "/swap":
		b.cmdSwap(ctx)
	case "/stations":
		b.cmdStations(ctx, rest)
	case "/watch", "/reserve":
		b.cmdQuickWatch(ctx, rest, ModeReserve)
	case "/alert":
		b.cmdQuickWatch(ctx, rest, ModeAlert)
	case "/status":
		b.cmdStatus(ctx, 0)
	case "/pause":
		b.setPaused(ctx, true, 0)
	case "/resume":
		b.setPaused(ctx, false, 0)
	case "/stop":
		b.cmdStop(ctx, rest)
	default:
		if strings.HasPrefix(cmd, "/") {
			_, _ = b.TG.SendMessage(ctx, b.ChatID, "Unknown command. Send /help to see available commands.", false, nil)
		}
	}
}

func (b *Bot) sendHelp(ctx context.Context) {
	b.mu.Lock()
	orig, dest, nJobs, paused := b.origin, b.dest, len(b.jobs), b.paused
	b.mu.Unlock()

	status := "idle"
	if nJobs > 0 {
		status = fmt.Sprintf("%d active", nJobs)
		if paused {
			status += " (paused)"
		}
	}
	passNote := "standard tickets"
	if b.Cfg.Journey.GreenPass {
		passNote = "Green Rail Pass (24h window)"
	}
	todayStr := b.now().Format("20060102")
	tomStr := b.now().AddDate(0, 0, 1).Format("20060102")

	text := fmt.Sprintf(
		"🚆 <b>CP Seat Watch</b>\n"+
			"Route: <b>%s → %s</b>\n"+
			"Mode: %s · Watches: %s\n\n"+
			"<b>Commands</b>\n"+
			"• <code>/trains [date]</code> — list all trains (<code>today</code>, <code>tomorrow</code>, <code>fri</code>, <code>25/11</code>, <code>2026-11-25</code>)\n"+
			"• <code>/route Origin -&gt; Dest</code> — change stations\n"+
			"• <code>/swap</code> — swap origin &amp; destination\n"+
			"• <code>/stations query</code> — search CP station names\n"+
			"• <code>/watch &lt;date&gt; &lt;train# or HH:MM&gt;</code> — watch &amp; auto-reserve\n"+
			"• <code>/alert &lt;date&gt; &lt;train# or HH:MM&gt;</code> — alert only (no booking)\n"+
			"• <code>/status</code> · <code>/pause</code> · <code>/resume</code> · <code>/stop</code>",
		html.EscapeString(orig), html.EscapeString(dest), passNote, status,
	)
	kb := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineButton{
			{
				{Text: "🚆 Today's trains", CallbackData: "l:" + todayStr + ":0"},
				{Text: "📅 Tomorrow's trains", CallbackData: "l:" + tomStr + ":0"},
			},
			{
				{Text: "🔄 Swap route", CallbackData: "swap"},
				{Text: "📊 Status", CallbackData: "st"},
			},
		},
	}
	_, _ = b.TG.SendMessage(ctx, b.ChatID, text, false, kb)
}

func (b *Bot) cmdTrains(ctx context.Context, arg string) {
	day, err := ParseDate(arg, b.now())
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("⚠️ %s\nTry <code>/trains today</code>, <code>/trains tomorrow</code>, <code>/trains sun</code>, or <code>/trains 2026-11-25</code>.", html.EscapeString(err.Error())),
			false, nil)
		return
	}
	b.renderTrainList(ctx, day, 0, 0)
}

func (b *Bot) cmdRoute(ctx context.Context, arg string) {
	if arg == "" {
		b.mu.Lock()
		orig, dest := b.origin, b.dest
		b.mu.Unlock()
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("Current route: <b>%s → %s</b>\nChange with: <code>/route Lisboa Oriente -&gt; Coimbra-B</code>",
				html.EscapeString(orig), html.EscapeString(dest)),
			false, nil)
		return
	}
	origQ, destQ, ok := splitRoute(arg)
	if !ok {
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			"Use <code>/route Origin -&gt; Destination</code> (e.g. <code>/route Lisboa Oriente -&gt; Coimbra-B</code>).",
			false, nil)
		return
	}
	origCode, origName, err := b.resolveStationWithName(origQ)
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ Origin: "+html.EscapeString(err.Error()), false, nil)
		return
	}
	destCode, destName, err := b.resolveStationWithName(destQ)
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ Destination: "+html.EscapeString(err.Error()), false, nil)
		return
	}
	b.mu.Lock()
	b.origin, b.originCode = origName, origCode
	b.dest, b.destCode = destName, destCode
	b.saveStateLocked()
	b.mu.Unlock()

	todayStr := b.now().Format("20060102")
	tomStr := b.now().AddDate(0, 0, 1).Format("20060102")
	kb := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineButton{{
			{Text: "🚆 Today's trains", CallbackData: "l:" + todayStr + ":0"},
			{Text: "📅 Tomorrow's trains", CallbackData: "l:" + tomStr + ":0"},
		}},
	}
	_, _ = b.TG.SendMessage(ctx, b.ChatID,
		fmt.Sprintf("✅ Route set to <b>%s → %s</b>", html.EscapeString(origName), html.EscapeString(destName)),
		false, kb)
}

func (b *Bot) resolveStationWithName(query string) (code, name string, err error) {
	code, err = b.CP.StationCode(query)
	if err != nil {
		return "", "", err
	}
	name = query
	if list, err2 := b.CP.Stations(); err2 == nil {
		for _, s := range list {
			if s.Code == code {
				name = s.Designation
				break
			}
		}
	}
	return code, name, nil
}

func (b *Bot) cmdSwap(ctx context.Context) {
	b.mu.Lock()
	b.origin, b.dest = b.dest, b.origin
	b.originCode, b.destCode = b.destCode, b.originCode
	orig, dest := b.origin, b.dest
	b.saveStateLocked()
	b.mu.Unlock()

	todayStr := b.now().Format("20060102")
	tomStr := b.now().AddDate(0, 0, 1).Format("20060102")
	kb := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineButton{{
			{Text: "🚆 Today's trains", CallbackData: "l:" + todayStr + ":0"},
			{Text: "📅 Tomorrow's trains", CallbackData: "l:" + tomStr + ":0"},
		}},
	}
	_, _ = b.TG.SendMessage(ctx, b.ChatID,
		fmt.Sprintf("🔄 Swapped route: <b>%s → %s</b>", html.EscapeString(orig), html.EscapeString(dest)),
		false, kb)
}

func (b *Bot) cmdStations(ctx context.Context, query string) {
	if query == "" {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "Usage: <code>/stations lisboa</code>", false, nil)
		return
	}
	list, err := b.CP.Stations()
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ Failed fetching CP stations: "+html.EscapeString(err.Error()), false, nil)
		return
	}
	q := cp.Norm(query)
	var matches []cp.Station
	for _, s := range list {
		if strings.Contains(cp.Norm(s.Designation), q) {
			matches = append(matches, s)
		}
	}
	if len(matches) == 0 {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, fmt.Sprintf("No stations matching <b>%s</b>.", html.EscapeString(query)), false, nil)
		return
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "🚉 <b>Stations matching %q</b> (%d)\n", query, len(matches))
	limit := min(len(matches), 25)
	for i := 0; i < limit; i++ {
		fmt.Fprintf(&sb, "• %s (<code>%s</code>)\n", html.EscapeString(matches[i].Designation), html.EscapeString(matches[i].Code))
	}
	if len(matches) > limit {
		fmt.Fprintf(&sb, "…and %d more — refine your query.", len(matches)-limit)
	}
	_, _ = b.TG.SendMessage(ctx, b.ChatID, sb.String(), false, nil)
}

func (b *Bot) cmdQuickWatch(ctx context.Context, arg string, mode WatchMode) {
	parts := strings.Fields(arg)
	if len(parts) < 2 {
		cmdName := "/watch"
		if mode == ModeAlert {
			cmdName = "/alert"
		}
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("Usage: <code>%s &lt;date&gt; &lt;train# or HH:MM&gt;</code>\nExample: <code>%s tomorrow 523</code> or <code>%s today 18:56</code>",
				cmdName, cmdName, cmdName),
			false, nil)
		return
	}
	day, err := ParseDate(parts[0], b.now())
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ "+html.EscapeString(err.Error()), false, nil)
		return
	}
	selector := parts[1]
	origName, origCode, destName, destCode, err := b.resolveCurrentRoute()
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ "+html.EscapeString(err.Error()), false, nil)
		return
	}
	trips, err := b.CP.Search(origCode, destCode, day, b.Cfg.Journey.TravelClass, b.Cfg.Journey.Passengers)
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ CP search failed: "+html.EscapeString(err.Error()), false, nil)
		return
	}
	now := b.now()
	var found *cp.Trip
	for i := range trips {
		t := trips[i]
		if !cp.DepartureDT(day, t.DepartureTime).After(now) {
			continue
		}
		if cp.TrainNumber(t) == selector || t.DepartureTime == selector {
			found = &t
			break
		}
	}
	if found == nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("No upcoming train matching <code>%s</code> on %s (%s → %s).\nRun <code>/trains %s</code> to see all trains.",
				html.EscapeString(selector), day.Format("2006-01-02"),
				html.EscapeString(origName), html.EscapeString(destName), day.Format("2006-01-02")),
			false, nil)
		return
	}
	job := b.startWatch(origName, origCode, destName, destCode, day, *found, mode)
	b.sendWatchStarted(ctx, job, 0)
}

func (b *Bot) cmdStop(ctx context.Context, arg string) {
	b.mu.Lock()
	if len(b.jobs) == 0 {
		b.mu.Unlock()
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "No active watches.", false, nil)
		return
	}
	var removed []string
	if arg == "" || strings.EqualFold(arg, "all") {
		for k, j := range b.jobs {
			removed = append(removed, fmt.Sprintf("%s %s %s %s", j.Date, j.Departure, j.Service, j.TrainNumber))
			delete(b.jobs, k)
		}
	} else {
		for k, j := range b.jobs {
			if j.TrainNumber == arg || j.Departure == arg || k == arg {
				removed = append(removed, fmt.Sprintf("%s %s %s %s", j.Date, j.Departure, j.Service, j.TrainNumber))
				delete(b.jobs, k)
			}
		}
	}
	if len(removed) > 0 {
		b.saveStateLocked()
	}
	b.mu.Unlock()
	b.wake()

	if len(removed) == 0 {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, fmt.Sprintf("No watch matching <code>%s</code>. Send /status to see active watches.", html.EscapeString(arg)), false, nil)
		return
	}
	slices.Sort(removed)
	_, _ = b.TG.SendMessage(ctx, b.ChatID, "🛑 Stopped watching:\n• "+html.EscapeString(strings.Join(removed, "\n• ")), false, nil)
}

func (b *Bot) setPaused(ctx context.Context, paused bool, editMsgID int) {
	b.mu.Lock()
	b.paused = paused
	b.saveStateLocked()
	b.mu.Unlock()
	b.wake()
	if editMsgID > 0 {
		b.cmdStatus(ctx, editMsgID)
		return
	}
	if paused {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⏸ Watches paused. Send /resume when ready.", false, nil)
	} else {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "▶️ Watches resumed.", false, nil)
	}
}

func (b *Bot) cmdStatus(ctx context.Context, editMsgID int) {
	b.mu.Lock()
	orig, dest, paused := b.origin, b.dest, b.paused
	jobs := make([]*WatchJob, 0, len(b.jobs))
	for _, j := range b.jobs {
		cpJob := *j
		jobs = append(jobs, &cpJob)
	}
	b.mu.Unlock()

	slices.SortFunc(jobs, func(a, b *WatchJob) int {
		if c := strings.Compare(a.Date, b.Date); c != 0 {
			return c
		}
		return strings.Compare(a.Departure, b.Departure)
	})

	var sb strings.Builder
	fmt.Fprintf(&sb, "📊 <b>CP Seat Watch Status</b>\nRoute: <b>%s → %s</b>\n",
		html.EscapeString(orig), html.EscapeString(dest))
	if paused {
		sb.WriteString("State: ⏸ <b>Paused</b>\n")
	} else if len(jobs) == 0 {
		sb.WriteString("State: 💤 <b>Idle</b> (waiting for your input)\n")
	} else {
		fmt.Fprintf(&sb, "State: 🟢 <b>Watching %d train(s)</b>\n", len(jobs))
	}

	var rows [][]telegram.InlineButton
	now := b.now()
	if len(jobs) > 0 {
		sb.WriteString("\n")
		for _, j := range jobs {
			modeIcon := "🎯"
			modeLabel := "auto-reserve"
			if j.Mode == ModeAlert {
				modeIcon = "👀"
				modeLabel = "alert only"
			}
			day, _ := time.ParseInLocation("2006-01-02", j.Date, now.Location())
			depDT := cp.DepartureDT(day, j.Departure)
			note := j.LastNote
			if note == "" {
				if j.GreenPass && depDT.Add(-cp.GreenWindow).After(now) {
					note = fmt.Sprintf("window opens %s", depDT.Add(-cp.GreenWindow).Format("02 Jan 15:04"))
				} else if j.Attempts > 0 {
					note = fmt.Sprintf("%d attempt(s)", j.Attempts)
				} else {
					note = "starting…"
				}
			}
			fmt.Fprintf(&sb, "%s <b>%s %s→%s</b> %s %s (%s)\n   %s → %s · <i>%s</i>\n",
				modeIcon, day.Format("Mon 02 Jan"), j.Departure, j.Arrival,
				html.EscapeString(j.Service), html.EscapeString(j.TrainNumber), modeLabel,
				html.EscapeString(j.Origin), html.EscapeString(j.Dest),
				html.EscapeString(note))
			rows = append(rows, []telegram.InlineButton{{
				Text:         fmt.Sprintf("🛑 Stop %s %s %s", day.Format("02/01"), j.Departure, j.TrainNumber),
				CallbackData: "x:" + j.Key,
			}})
		}
		ctrl := []telegram.InlineButton{}
		if paused {
			ctrl = append(ctrl, telegram.InlineButton{Text: "▶️ Resume", CallbackData: "res"})
		} else {
			ctrl = append(ctrl, telegram.InlineButton{Text: "⏸ Pause", CallbackData: "pau"})
		}
		ctrl = append(ctrl, telegram.InlineButton{Text: "🛑 Stop all", CallbackData: "xa"})
		rows = append(rows, ctrl)
	}

	todayStr := now.Format("20060102")
	tomStr := now.AddDate(0, 0, 1).Format("20060102")
	rows = append(rows, []telegram.InlineButton{
		{Text: "🚆 Today", CallbackData: "l:" + todayStr + ":0"},
		{Text: "📅 Tomorrow", CallbackData: "l:" + tomStr + ":0"},
		{Text: "🔄 Refresh", CallbackData: "st"},
	})
	kb := &telegram.InlineKeyboardMarkup{InlineKeyboard: rows}
	if editMsgID > 0 {
		_ = b.TG.EditMessage(ctx, b.ChatID, editMsgID, sb.String(), kb)
	} else {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, sb.String(), false, kb)
	}
}

// ---- Interactive Train Listing & Actions ----

func (b *Bot) renderTrainList(ctx context.Context, day time.Time, page int, editMsgID int) {
	origName, origCode, destName, destCode, err := b.resolveCurrentRoute()
	if err != nil {
		b.sendOrEdit(ctx, editMsgID, "⚠️ "+html.EscapeString(err.Error()), nil)
		return
	}
	cls := b.Cfg.Journey.TravelClass
	pax := b.Cfg.Journey.Passengers
	trips, err := b.CP.Search(origCode, destCode, day, cls, pax)
	if err != nil {
		b.sendOrEdit(ctx, editMsgID, "⚠️ CP search failed: "+html.EscapeString(err.Error()), nil)
		return
	}

	now := b.now()
	var upcoming []cp.Trip
	for _, t := range trips {
		if cp.DepartureDT(day, t.DepartureTime).After(now) {
			upcoming = append(upcoming, t)
		}
	}

	b.mu.Lock()
	watched := make(map[string]WatchMode, len(b.jobs))
	for k, j := range b.jobs {
		watched[k] = j.Mode
	}
	b.mu.Unlock()

	dateISO := day.Format("2006-01-02")
	dateCompact := day.Format("20060102")
	prevCompact := day.AddDate(0, 0, -1).Format("20060102")
	nextCompact := day.AddDate(0, 0, 1).Format("20060102")

	clsLabel := "2nd class"
	if cls == 1 {
		clsLabel = "1st class"
	}
	passLabel := ""
	if b.Cfg.Journey.GreenPass {
		passLabel = " · Green Rail Pass"
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "🚆 <b>%s → %s</b>\n%s · %s%s\n",
		html.EscapeString(origName), html.EscapeString(destName),
		day.Format("Mon 02 Jan 2006"), clsLabel, passLabel)

	var rows [][]telegram.InlineButton
	if len(upcoming) == 0 {
		sb.WriteString("\nNo upcoming trains found for this day.")
	} else {
		totalPages := (len(upcoming) + pageSize - 1) / pageSize
		if page < 0 {
			page = 0
		}
		if page >= totalPages {
			page = totalPages - 1
		}
		start := page * pageSize
		end := min(start+pageSize, len(upcoming))

		if totalPages > 1 {
			fmt.Fprintf(&sb, "Showing %d–%d of %d trains\n", start+1, end, len(upcoming))
		}
		sb.WriteString("\n")

		var trainBtns []telegram.InlineButton
		for i := start; i < end; i++ {
			t := upcoming[i]
			svc := cp.ServiceOf(t)
			tn := cp.TrainNumber(t)
			key := jobKey(dateISO, tn, t.DepartureTime)
			depDT := cp.DepartureDT(day, t.DepartureTime)
			reg, promo := cp.PriceOf(t, cls)
			price := reg
			if promo != nil {
				price = promo
			}

			mark := "✗"
			extra := ""
			if mode, isW := watched[key]; isW {
				if mode == ModeReserve {
					mark = "🎯"
					extra = " · watching"
				} else {
					mark = "👀"
					extra = " · alert"
				}
			} else if b.Cfg.Journey.GreenPass && depDT.Add(-cp.GreenWindow).After(now) {
				mark = "⏳"
				extra = fmt.Sprintf(" (opens %s)", depDT.Add(-cp.GreenWindow).Format("02 Jan 15:04"))
			} else if cp.Available(t, cls) {
				mark = "✅"
			}

			fmt.Fprintf(&sb, "%s <b>%s→%s</b> %s %s · %s%s\n",
				mark, t.DepartureTime, t.ArrivalTime,
				html.EscapeString(svc), html.EscapeString(tn),
				cp.Money(price), html.EscapeString(extra))

			trainBtns = append(trainBtns, telegram.InlineButton{
				Text:         fmt.Sprintf("%s %s %s %s", mark, t.DepartureTime, svc, tn),
				CallbackData: fmt.Sprintf("t:%s:%s:%s", dateCompact, tn, t.DepartureTime),
			})
		}
		for i := 0; i < len(trainBtns); i += 2 {
			j := min(i+2, len(trainBtns))
			rows = append(rows, trainBtns[i:j])
		}
		if totalPages > 1 {
			var pRow []telegram.InlineButton
			if page > 0 {
				pRow = append(pRow, telegram.InlineButton{
					Text:         "« Prev page",
					CallbackData: fmt.Sprintf("l:%s:%d", dateCompact, page-1),
				})
			}
			if page+1 < totalPages {
				pRow = append(pRow, telegram.InlineButton{
					Text:         "Next page »",
					CallbackData: fmt.Sprintf("l:%s:%d", dateCompact, page+1),
				})
			}
			rows = append(rows, pRow)
		}
		sb.WriteString("\nTap a train to watch, reserve, or probe:")
	}

	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	var navRow []telegram.InlineButton
	if day.After(todayStart) {
		navRow = append(navRow, telegram.InlineButton{Text: "◀️ Prev day", CallbackData: "l:" + prevCompact + ":0"})
	}
	navRow = append(navRow, telegram.InlineButton{Text: "🔄 Swap", CallbackData: "sw:" + dateCompact})
	navRow = append(navRow, telegram.InlineButton{Text: "Next day ▶️", CallbackData: "l:" + nextCompact + ":0"})
	rows = append(rows, navRow)
	rows = append(rows, []telegram.InlineButton{
		{Text: "🔄 Refresh", CallbackData: fmt.Sprintf("l:%s:%d", dateCompact, page)},
		{Text: "📊 Status", CallbackData: "st"},
	})

	b.sendOrEdit(ctx, editMsgID, sb.String(), &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (b *Bot) renderTrainDetail(ctx context.Context, dateCompact, trainNo, dep string, editMsgID int) {
	day, err := time.ParseInLocation("20060102", dateCompact, b.now().Location())
	if err != nil {
		b.sendOrEdit(ctx, editMsgID, "⚠️ Invalid date.", nil)
		return
	}
	origName, origCode, destName, destCode, err := b.resolveCurrentRoute()
	if err != nil {
		b.sendOrEdit(ctx, editMsgID, "⚠️ "+html.EscapeString(err.Error()), nil)
		return
	}
	cls := b.Cfg.Journey.TravelClass
	pax := b.Cfg.Journey.Passengers
	trips, err := b.CP.Search(origCode, destCode, day, cls, pax)
	if err != nil {
		b.sendOrEdit(ctx, editMsgID, "⚠️ CP search failed: "+html.EscapeString(err.Error()), nil)
		return
	}
	idx := -1
	for i, t := range trips {
		if cp.TrainNumber(t) == trainNo && t.DepartureTime == dep {
			idx = i
			break
		}
	}
	if idx < 0 {
		b.sendOrEdit(ctx, editMsgID, "⚠️ Train no longer listed for that day.", &telegram.InlineKeyboardMarkup{
			InlineKeyboard: [][]telegram.InlineButton{{{Text: "« Back to trains", CallbackData: "l:" + dateCompact + ":0"}}},
		})
		return
	}
	t := trips[idx]
	svc := cp.ServiceOf(t)
	reg, promo := cp.PriceOf(t, cls)
	price := reg
	if promo != nil {
		price = promo
	}
	clsLabel := "2nd"
	if cls == 1 {
		clsLabel = "1st"
	}
	now := b.now()
	depDT := cp.DepartureDT(day, t.DepartureTime)
	availLine := "Public search: ✗ Not saleable online"
	if b.Cfg.Journey.GreenPass && depDT.Add(-cp.GreenWindow).After(now) {
		availLine = fmt.Sprintf("Green Rail Pass window: ⏳ opens %s", depDT.Add(-cp.GreenWindow).Format("Mon 02 Jan 15:04"))
	} else if cp.Available(t, cls) {
		availLine = "Public search: ✅ On sale (use Probe to check real seats)"
	}

	key := jobKey(day.Format("2006-01-02"), trainNo, dep)
	b.mu.Lock()
	existing := b.jobs[key]
	b.mu.Unlock()

	var sb strings.Builder
	fmt.Fprintf(&sb, "🚆 <b>%s %s</b> · %s\n<b>%s → %s</b>\n%s → %s\n%s class · %s\n%s",
		html.EscapeString(svc), html.EscapeString(trainNo), day.Format("Mon 02 Jan 2006"),
		t.DepartureTime, t.ArrivalTime,
		html.EscapeString(origName), html.EscapeString(destName),
		clsLabel, cp.Money(price), html.EscapeString(availLine))
	if existing != nil {
		fmt.Fprintf(&sb, "\n\n🟢 Currently watching (%s)", existing.Mode)
	}

	link := cp.BookingLink(origCode, destCode, day, cls, pax, &idx, b.Cfg.Language)
	suffix := fmt.Sprintf("%s:%s:%s", dateCompact, trainNo, dep)

	var rows [][]telegram.InlineButton
	if existing != nil {
		rows = append(rows, []telegram.InlineButton{
			{Text: "🛑 Stop watching", CallbackData: "x:" + key},
			{Text: "🧪 Probe now", CallbackData: "p:" + suffix},
		})
	} else {
		rows = append(rows, []telegram.InlineButton{
			{Text: "🎯 Watch & Reserve", CallbackData: "w:r:" + suffix},
			{Text: "👀 Alert Only", CallbackData: "w:a:" + suffix},
		})
		rows = append(rows, []telegram.InlineButton{
			{Text: "🧪 Probe seat now (dry run)", CallbackData: "p:" + suffix},
		})
	}
	rows = append(rows, []telegram.InlineButton{
		{Text: "🌐 Open on cp.pt", URL: link},
		{Text: "« Back", CallbackData: "l:" + dateCompact + ":0"},
	})

	b.sendOrEdit(ctx, editMsgID, sb.String(), &telegram.InlineKeyboardMarkup{InlineKeyboard: rows})
}

func (b *Bot) handleProbe(ctx context.Context, dateCompact, trainNo, dep string, msgID int) {
	day, err := time.ParseInLocation("20060102", dateCompact, b.now().Location())
	if err != nil {
		return
	}
	origName, origCode, destName, destCode, err := b.resolveCurrentRoute()
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ "+html.EscapeString(err.Error()), false, nil)
		return
	}
	trips, err := b.CP.Search(origCode, destCode, day, b.Cfg.Journey.TravelClass, b.Cfg.Journey.Passengers)
	if err != nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ CP search failed: "+html.EscapeString(err.Error()), false, nil)
		return
	}
	var found *cp.Trip
	for i := range trips {
		if cp.TrainNumber(trips[i]) == trainNo && trips[i].DepartureTime == dep {
			t := trips[i]
			found = &t
			break
		}
	}
	if found == nil {
		_, _ = b.TG.SendMessage(ctx, b.ChatID, "⚠️ Train not found on CP search.", false, nil)
		return
	}

	res := b.Reserver.Reserve(*found, day, false)
	var icon string
	switch res.Status {
	case reserve.StatusDryRun:
		icon = "✅"
	case reserve.StatusNoSeat:
		icon = "⏳"
	case reserve.StatusAlreadyBooked:
		icon = "ℹ️"
	case reserve.StatusAuth:
		icon = "🔑"
	default:
		icon = "⚠️"
	}
	text := fmt.Sprintf("%s <b>Probe: %s %s</b> (%s %s)\n%s → %s\nStatus: <code>%s</code>\n%s",
		icon, html.EscapeString(cp.ServiceOf(*found)), html.EscapeString(trainNo),
		day.Format("Mon 02 Jan"), dep,
		html.EscapeString(origName), html.EscapeString(destName),
		html.EscapeString(res.Status), html.EscapeString(res.Message))

	suffix := fmt.Sprintf("%s:%s:%s", dateCompact, trainNo, dep)
	kb := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineButton{
			{
				{Text: "🎯 Watch & Reserve", CallbackData: "w:r:" + suffix},
				{Text: "« Back", CallbackData: "l:" + dateCompact + ":0"},
			},
		},
	}
	_, _ = b.TG.SendMessage(ctx, b.ChatID, text, false, kb)
	_ = msgID
}

// ---- Callbacks ----

func (b *Bot) handleCallback(ctx context.Context, q *telegram.CallbackQuery) {
	if q.Message == nil || !b.authorizedChat(q.Message.Chat.ID) {
		_ = b.TG.AnswerCallback(ctx, q.ID, "Unauthorized chat", false)
		return
	}
	msgID := q.Message.MessageID
	data := q.Data

	switch {
	case data == "st":
		_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
		b.cmdStatus(ctx, msgID)
	case data == "swap":
		_ = b.TG.AnswerCallback(ctx, q.ID, "Swapped", false)
		b.cmdSwap(ctx)
	case strings.HasPrefix(data, "sw:"):
		dateCompact := strings.TrimPrefix(data, "sw:")
		b.mu.Lock()
		b.origin, b.dest = b.dest, b.origin
		b.originCode, b.destCode = b.destCode, b.originCode
		b.saveStateLocked()
		b.mu.Unlock()
		_ = b.TG.AnswerCallback(ctx, q.ID, "Route swapped", false)
		if day, err := time.ParseInLocation("20060102", dateCompact, b.now().Location()); err == nil {
			b.renderTrainList(ctx, day, 0, msgID)
		}
	case data == "pau":
		_ = b.TG.AnswerCallback(ctx, q.ID, "Paused", false)
		b.setPaused(ctx, true, msgID)
	case data == "res":
		_ = b.TG.AnswerCallback(ctx, q.ID, "Resumed", false)
		b.setPaused(ctx, false, msgID)
	case data == "xa":
		b.mu.Lock()
		clear(b.jobs)
		b.saveStateLocked()
		b.mu.Unlock()
		b.wake()
		_ = b.TG.AnswerCallback(ctx, q.ID, "Stopped all watches", false)
		b.cmdStatus(ctx, msgID)
	case strings.HasPrefix(data, "x:"):
		key := strings.TrimPrefix(data, "x:")
		b.mu.Lock()
		delete(b.jobs, key)
		b.saveStateLocked()
		b.mu.Unlock()
		b.wake()
		_ = b.TG.AnswerCallback(ctx, q.ID, "Stopped watching", false)
		b.cmdStatus(ctx, msgID)
	case strings.HasPrefix(data, "l:"):
		parts := strings.Split(data, ":")
		if len(parts) < 3 {
			_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
			return
		}
		day, err := time.ParseInLocation("20060102", parts[1], b.now().Location())
		page, _ := strconv.Atoi(parts[2])
		if err != nil {
			_ = b.TG.AnswerCallback(ctx, q.ID, "Bad date", false)
			return
		}
		_ = b.TG.AnswerCallback(ctx, q.ID, "Loading trains…", false)
		b.renderTrainList(ctx, day, page, msgID)
	case strings.HasPrefix(data, "t:"):
		parts := strings.SplitN(data, ":", 4)
		if len(parts) < 4 {
			_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
			return
		}
		_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
		b.renderTrainDetail(ctx, parts[1], parts[2], parts[3], msgID)
	case strings.HasPrefix(data, "p:"):
		parts := strings.SplitN(data, ":", 4)
		if len(parts) < 4 {
			_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
			return
		}
		_ = b.TG.AnswerCallback(ctx, q.ID, "Probing CP…", false)
		b.handleProbe(ctx, parts[1], parts[2], parts[3], msgID)
	case strings.HasPrefix(data, "w:"):
		parts := strings.SplitN(data, ":", 5)
		if len(parts) < 5 {
			_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
			return
		}
		mode := ModeReserve
		if parts[1] == "a" {
			mode = ModeAlert
		}
		dateCompact, trainNo, dep := parts[2], parts[3], parts[4]
		day, err := time.ParseInLocation("20060102", dateCompact, b.now().Location())
		if err != nil {
			_ = b.TG.AnswerCallback(ctx, q.ID, "Bad date", false)
			return
		}
		origName, origCode, destName, destCode, err := b.resolveCurrentRoute()
		if err != nil {
			_ = b.TG.AnswerCallback(ctx, q.ID, err.Error(), true)
			return
		}
		trips, err := b.CP.Search(origCode, destCode, day, b.Cfg.Journey.TravelClass, b.Cfg.Journey.Passengers)
		if err != nil {
			_ = b.TG.AnswerCallback(ctx, q.ID, "CP search failed", true)
			return
		}
		var found *cp.Trip
		for i := range trips {
			if cp.TrainNumber(trips[i]) == trainNo && trips[i].DepartureTime == dep {
				t := trips[i]
				found = &t
				break
			}
		}
		if found == nil {
			_ = b.TG.AnswerCallback(ctx, q.ID, "Train not found", true)
			return
		}
		job := b.startWatch(origName, origCode, destName, destCode, day, *found, mode)
		_ = b.TG.AnswerCallback(ctx, q.ID, "Started watching!", false)
		b.sendWatchStarted(ctx, job, msgID)
	default:
		_ = b.TG.AnswerCallback(ctx, q.ID, "", false)
	}
}

func (b *Bot) startWatch(origName, origCode, destName, destCode string, day time.Time, trip cp.Trip, mode WatchMode) *WatchJob {
	tn := cp.TrainNumber(trip)
	dateISO := day.Format("2006-01-02")
	key := jobKey(dateISO, tn, trip.DepartureTime)
	job := &WatchJob{
		Key:         key,
		Origin:      origName,
		OriginCode:  origCode,
		Dest:        destName,
		DestCode:    destCode,
		Date:        dateISO,
		TrainNumber: tn,
		Departure:   trip.DepartureTime,
		Arrival:     trip.ArrivalTime,
		Service:     cp.ServiceOf(trip),
		Mode:        mode,
		GreenPass:   b.Cfg.Journey.GreenPass,
		TravelClass: b.Cfg.Journey.TravelClass,
		Passengers:  b.Cfg.Journey.Passengers,
		CreatedAt:   b.now().Format("2006-01-02T15:04:05"),
	}
	b.mu.Lock()
	b.jobs[key] = job
	b.paused = false
	b.saveStateLocked()
	b.mu.Unlock()
	b.wake()
	return job
}

func (b *Bot) sendWatchStarted(ctx context.Context, job *WatchJob, editMsgID int) {
	now := b.now()
	day, _ := time.ParseInLocation("2006-01-02", job.Date, now.Location())
	depDT := cp.DepartureDT(day, job.Departure)

	header := "🎯 <b>Watching &amp; Auto-Reserving</b>"
	if job.Mode == ModeAlert {
		header = "👀 <b>Watching (Alert Only)</b>"
	}
	note := "Checking CP now…"
	if job.GreenPass && depDT.Add(-cp.GreenWindow).After(now) {
		note = fmt.Sprintf("⏳ Waiting for Green Rail Pass 24h window (opens %s).",
			depDT.Add(-cp.GreenWindow).Format("Mon 02 Jan 15:04"))
	}
	text := fmt.Sprintf("%s\n%s · <b>%s → %s</b>\n%s %s\n%s → %s\n\n%s",
		header, day.Format("Mon 02 Jan"), job.Departure, job.Arrival,
		html.EscapeString(job.Service), html.EscapeString(job.TrainNumber),
		html.EscapeString(job.Origin), html.EscapeString(job.Dest),
		html.EscapeString(note))
	kb := &telegram.InlineKeyboardMarkup{
		InlineKeyboard: [][]telegram.InlineButton{{
			{Text: "🛑 Stop watching", CallbackData: "x:" + job.Key},
			{Text: "📊 Status", CallbackData: "st"},
		}},
	}
	b.sendOrEdit(ctx, editMsgID, text, kb)
}

func (b *Bot) sendOrEdit(ctx context.Context, editMsgID int, text string, kb *telegram.InlineKeyboardMarkup) {
	if editMsgID > 0 {
		if err := b.TG.EditMessage(ctx, b.ChatID, editMsgID, text, kb); err == nil {
			return
		}
	}
	_, _ = b.TG.SendMessage(ctx, b.ChatID, text, false, kb)
}

// ---- Background Watch Worker ----

func (b *Bot) watchLoop(ctx context.Context) {
	interval := b.Cfg.Poll.IntervalSeconds
	if interval < 7 {
		interval = 7
	}
	jitter := 1
	if b.Cfg.Poll.JitterSeconds != nil && *b.Cfg.Poll.JitterSeconds >= 0 {
		jitter = *b.Cfg.Poll.JitterSeconds
	}

	for ctx.Err() == nil {
		wait := b.ProcessWatchesOnce(ctx)
		if wait < 0 {
			// Idle or paused: sleep until a Telegram command wakes us.
			select {
			case <-ctx.Done():
				return
			case <-b.wakeCh:
				continue
			}
		}
		if wait == 0 {
			wait = time.Duration(interval)*time.Second + time.Duration(rand.Float64()*float64(jitter)*float64(time.Second))
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-b.wakeCh:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ProcessWatchesOnce evaluates all active watch jobs once.
// Returns:
//   - < 0 if idle or paused (caller should block until wakeCh)
//   - > 0 if all jobs are waiting for future 24h windows or active_hours (caller should sleep that duration)
//   - 0 if at least one job was actively polled (caller should sleep standard poll interval)
func (b *Bot) ProcessWatchesOnce(ctx context.Context) time.Duration {
	b.mu.Lock()
	if b.paused || len(b.jobs) == 0 {
		b.mu.Unlock()
		return -1
	}
	snapshot := make([]WatchJob, 0, len(b.jobs))
	for _, j := range b.jobs {
		snapshot = append(snapshot, *j)
	}
	b.mu.Unlock()

	now := b.now()
	var earliestOpen time.Time
	polledAny := false
	needKeepalive := false

	// Group active due jobs by (originCode, destCode, date, cls, pax) to avoid duplicate CP searches.
	type searchKey struct {
		orig, dest, date string
		cls, pax         int
	}
	searchCache := make(map[searchKey][]cp.Trip)
	searchErrs := make(map[searchKey]error)

	for _, job := range snapshot {
		if ctx.Err() != nil {
			return -1
		}
		day, err := time.ParseInLocation("2006-01-02", job.Date, now.Location())
		if err != nil {
			b.removeJob(job.Key)
			continue
		}
		depDT := cp.DepartureDT(day, job.Departure)
		if !depDT.After(now) {
			b.removeJob(job.Key)
			_, _ = b.TG.SendMessage(ctx, b.ChatID,
				fmt.Sprintf("⌛ <b>Train departed — stopped watching</b>\n%s · %s %s (%s → %s)",
					day.Format("Mon 02 Jan"), html.EscapeString(job.Service), html.EscapeString(job.TrainNumber),
					html.EscapeString(job.Origin), html.EscapeString(job.Dest)),
				true, nil)
			continue
		}

		// Green Rail Pass 24h window check.
		if job.GreenPass {
			opens := depDT.Add(-cp.GreenWindow)
			if opens.After(now) {
				if earliestOpen.IsZero() || opens.Before(earliestOpen) {
					earliestOpen = opens
				}
				continue
			}
		}

		// Respect active_hours unless the train departs within 2 hours.
		if len(b.Cfg.Poll.ActiveHours) >= 2 && !cp.InWindow(now.Format("15:04"), b.Cfg.Poll.ActiveHours) && depDT.Sub(now) > 2*time.Hour {
			if earliestOpen.IsZero() || now.Add(5*time.Minute).Before(earliestOpen) {
				earliestOpen = now.Add(5 * time.Minute)
			}
			continue
		}

		polledAny = true
		if job.Mode == ModeReserve {
			needKeepalive = true
		}

		sk := searchKey{job.OriginCode, job.DestCode, job.Date, job.TravelClass, job.Passengers}
		trips, cached := searchCache[sk]
		if !cached {
			if prevErr, failed := searchErrs[sk]; failed {
				err = prevErr
			} else {
				trips, err = b.CP.Search(job.OriginCode, job.DestCode, day, job.TravelClass, job.Passengers)
				if err != nil {
					searchErrs[sk] = err
				} else {
					searchCache[sk] = trips
				}
			}
		}
		if err != nil {
			b.updateJobNote(job.Key, fmt.Sprintf("search error: %v", err))
			continue
		}

		idx := -1
		for i, t := range trips {
			if cp.TrainNumber(t) == job.TrainNumber && t.DepartureTime == job.Departure {
				idx = i
				break
			}
		}
		if idx < 0 {
			b.updateJobNote(job.Key, "train not listed in search")
			continue
		}
		trip := trips[idx]
		if !cp.Available(trip, job.TravelClass) {
			b.mu.Lock()
			if cur, ok := b.jobs[job.Key]; ok {
				cur.Attempts++
				cur.Alerted = false
				cur.LastNote = fmt.Sprintf("not on sale yet (%d checks)", cur.Attempts)
			}
			b.mu.Unlock()
			continue
		}

		if job.Mode == ModeAlert {
			b.mu.Lock()
			cur, ok := b.jobs[job.Key]
			alreadyAlerted := ok && cur.Alerted
			if ok {
				cur.Attempts++
				cur.Alerted = true
				cur.LastNote = "available — alerted"
			}
			b.mu.Unlock()
			if ok && !alreadyAlerted {
				link := cp.BookingLink(job.OriginCode, job.DestCode, day, job.TravelClass, job.Passengers, &idx, b.Cfg.Language)
				_, _ = b.TG.SendMessage(ctx, b.ChatID,
					fmt.Sprintf("🚆 <b>Seat available!</b>\n%s · <b>%s → %s</b>\n%s %s\n%s → %s\n\n<a href=\"%s\">Book now →</a>",
						day.Format("Mon 02 Jan"), job.Departure, job.Arrival,
						html.EscapeString(job.Service), html.EscapeString(job.TrainNumber),
						html.EscapeString(job.Origin), html.EscapeString(job.Dest), link),
					false, nil)
			}
			continue
		}

		// ModeReserve: attempt €0 Green Rail Pass reservation.
		res := b.Reserver.Reserve(trip, day, true)
		b.handleReserveResult(ctx, job, day, idx, res)
	}

	if needKeepalive {
		b.Reserver.Auth.Keepalive()
	}

	if polledAny {
		return 0
	}
	if !earliestOpen.IsZero() {
		d := time.Until(earliestOpen)
		if d < time.Second {
			d = time.Second
		}
		if d > 5*time.Minute {
			d = 5 * time.Minute
		}
		return d
	}
	// Jobs may all have completed during this tick.
	b.mu.Lock()
	empty := len(b.jobs) == 0
	b.mu.Unlock()
	if empty {
		return -1
	}
	return 0
}

func (b *Bot) handleReserveResult(ctx context.Context, job WatchJob, day time.Time, idx int, res reserve.Result) {
	link := cp.BookingLink(job.OriginCode, job.DestCode, day, job.TravelClass, job.Passengers, &idx, b.Cfg.Language)
	tripSummary := fmt.Sprintf("%s · <b>%s → %s</b>\n%s %s\n%s → %s",
		day.Format("Mon 02 Jan"), job.Departure, job.Arrival,
		html.EscapeString(job.Service), html.EscapeString(job.TrainNumber),
		html.EscapeString(job.Origin), html.EscapeString(job.Dest))

	switch res.Status {
	case reserve.StatusConfirmed:
		b.removeJob(job.Key)
		seatLabel := res.Seat
		if seatLabel == "" {
			seatLabel = "seat not shown"
		}
		refLabel := res.Reference
		if refLabel == "" {
			refLabel = "?"
		}
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("✅ <b>Seat reserved!</b>\n%s\n%s · ref <code>%s</code>\n\nIt's in myCP → My trips.",
				tripSummary, html.EscapeString(seatLabel), html.EscapeString(refLabel)),
			false, nil)

	case reserve.StatusAlreadyBooked:
		b.removeJob(job.Key)
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("ℹ️ <b>Already booked this train</b>\n%s\nCP said: %s\nStopped watching.",
				tripSummary, html.EscapeString(cp.TruncateRunes(res.Message, 200))),
			true, nil)

	case reserve.StatusNoSeat:
		b.mu.Lock()
		cur, ok := b.jobs[job.Key]
		firstFull := false
		if ok {
			cur.Attempts++
			cur.AuthAlerted = false
			cur.LastNote = fmt.Sprintf("train full · %d attempt(s)", cur.Attempts)
			if !cur.FullNoted {
				cur.FullNoted = true
				firstFull = true
			}
		}
		b.mu.Unlock()
		if firstFull {
			_, _ = b.TG.SendMessage(ctx, b.ChatID,
				fmt.Sprintf("⏳ <b>Train full — watching</b>\n%s\nI'll keep retrying every %ds and book the moment a seat frees up.",
					tripSummary, max(b.Cfg.Poll.IntervalSeconds, 7)),
				true, nil)
		}

	case reserve.StatusAuth:
		b.mu.Lock()
		cur, ok := b.jobs[job.Key]
		sendAlert := false
		if ok {
			cur.Attempts++
			cur.LastNote = "CP login failed/expired"
			if !cur.AuthAlerted {
				cur.AuthAlerted = true
				sendAlert = true
			}
		}
		b.mu.Unlock()
		if sendAlert {
			_, _ = b.TG.SendMessage(ctx, b.ChatID,
				fmt.Sprintf("🔑 <b>CP login failed</b>\n%s\n%s\nBook by hand: <a href=\"%s\">Booking page →</a>",
					tripSummary, html.EscapeString(cp.TruncateRunes(res.Message, 200)), link),
				false, nil)
		}

	default:
		b.mu.Lock()
		cur, ok := b.jobs[job.Key]
		errs := 0
		if ok {
			cur.Attempts++
			cur.Errors++
			errs = cur.Errors
			cur.LastNote = fmt.Sprintf("error (%d/%d)", errs, watch.MaxReserveErrors)
		}
		b.mu.Unlock()
		if !ok {
			return
		}
		giveUp := errs >= watch.MaxReserveErrors
		if giveUp {
			b.removeJob(job.Key)
		}
		tail := "Will retry next poll."
		if giveUp {
			tail = "Stopped watching this train."
		}
		_, _ = b.TG.SendMessage(ctx, b.ChatID,
			fmt.Sprintf("⚠️ <b>Reserve failed</b> (%d/%d)\n%s\n<pre>%s</pre>\n%s <a href=\"%s\">Booking page →</a>",
				errs, watch.MaxReserveErrors, tripSummary,
				html.EscapeString(cp.TailRunes(res.Message, 500)), tail, link),
			false, nil)
	}
}

func (b *Bot) removeJob(key string) {
	b.mu.Lock()
	if _, ok := b.jobs[key]; ok {
		delete(b.jobs, key)
		b.saveStateLocked()
	}
	b.mu.Unlock()
}

func (b *Bot) updateJobNote(key, note string) {
	b.mu.Lock()
	if cur, ok := b.jobs[key]; ok {
		cur.LastNote = note
	}
	b.mu.Unlock()
}

// ---- Helpers ----

func jobKey(dateISO, trainNo, dep string) string {
	return fmt.Sprintf("%s|%s|%s", dateISO, trainNo, dep)
}

func splitRoute(s string) (string, string, bool) {
	for _, sep := range []string{"->", "→", "|", " to "} {
		if a, b, ok := strings.Cut(s, sep); ok {
			a, b = strings.TrimSpace(a), strings.TrimSpace(b)
			if a != "" && b != "" {
				return a, b, true
			}
		}
	}
	return "", "", false
}

// ParseDate parses user-friendly dates relative to now:
// empty / "today" / "hoje", "tomorrow" / "tom" / "amanha", "+N",
// weekday names (mon..sun / seg..dom), "DD/MM", "DD-MM", or "YYYY-MM-DD".
func ParseDate(input string, now time.Time) (time.Time, error) {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	s := strings.ToLower(strings.TrimSpace(cp.StripAccents(input)))
	if s == "" || s == "today" || s == "hoje" {
		return today, nil
	}
	if s == "tomorrow" || s == "tom" || s == "amanha" {
		return today.AddDate(0, 0, 1), nil
	}
	if strings.HasPrefix(s, "+") {
		n, err := strconv.Atoi(s[1:])
		if err != nil || n < 0 || n > 60 {
			return time.Time{}, fmt.Errorf("invalid day offset %q (use +1..+60)", input)
		}
		return today.AddDate(0, 0, n), nil
	}
	weekdays := map[string]time.Weekday{
		"sun": time.Sunday, "sunday": time.Sunday, "dom": time.Sunday, "domingo": time.Sunday,
		"mon": time.Monday, "monday": time.Monday, "seg": time.Monday, "segunda": time.Monday,
		"tue": time.Tuesday, "tuesday": time.Tuesday, "ter": time.Tuesday, "terca": time.Tuesday,
		"wed": time.Wednesday, "wednesday": time.Wednesday, "qua": time.Wednesday, "quarta": time.Wednesday,
		"thu": time.Thursday, "thursday": time.Thursday, "qui": time.Thursday, "quinta": time.Thursday,
		"fri": time.Friday, "friday": time.Friday, "sex": time.Friday, "sexta": time.Friday,
		"sat": time.Saturday, "saturday": time.Saturday, "sab": time.Saturday, "sabado": time.Saturday,
	}
	if wd, ok := weekdays[s]; ok {
		delta := (int(wd) - int(today.Weekday()) + 7) % 7
		return today.AddDate(0, 0, delta), nil
	}
	if t, err := time.ParseInLocation("2006-01-02", s, now.Location()); err == nil {
		return t, nil
	}
	for _, layout := range []string{"02/01", "2/1", "02-01", "2-1"} {
		if t, err := time.ParseInLocation(layout, s, now.Location()); err == nil {
			cand := time.Date(today.Year(), t.Month(), t.Day(), 0, 0, 0, 0, now.Location())
			if cand.Before(today) {
				cand = cand.AddDate(1, 0, 0)
			}
			return cand, nil
		}
	}
	return time.Time{}, fmt.Errorf("couldn't understand date %q", input)
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
