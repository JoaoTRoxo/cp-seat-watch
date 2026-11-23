package watch

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"cp-seat-watch/internal/config"
	"cp-seat-watch/internal/cp"
	"cp-seat-watch/internal/reserve"
	"cp-seat-watch/internal/telegram"
)

// MaxReserveErrors is the retry cap for real failures (pass refused, confirm
// failed, API errors). Full trains ("no_seat") never count toward this limit.
const MaxReserveErrors = 3

var validWeekdays = map[string]bool{
	"mon": true, "tue": true, "wed": true, "thu": true,
	"fri": true, "sat": true, "sun": true,
}

var weekdayNames = [7]string{"sun", "mon", "tue", "wed", "thu", "fri", "sat"}

func weekdayShort(d time.Time) string {
	return weekdayNames[d.Weekday()]
}

func weekdayTitle(d time.Time) string {
	s := weekdayShort(d)
	return strings.ToUpper(s[:1]) + s[1:]
}

func localToday() time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
}

// AlertState tracks per-train notification and reservation state in state.json.
type AlertState struct {
	Available bool   `json:"available"`
	AlertedAt string `json:"alerted_at,omitempty"`
	Reserved  bool   `json:"reserved,omitempty"`
	Reference string `json:"reference,omitempty"`
	FullNoted bool   `json:"full_noted,omitempty"`
	Errors    int    `json:"errors,omitempty"`
}

// State is persisted to state.json across restarts.
type State struct {
	Alerts       map[string]*AlertState `json:"alerts"`
	ReservedDays map[string]string      `json:"reserved_days"`
	Started      string                 `json:"started"`
	AuthAlerted  string                 `json:"auth_alerted,omitempty"`
}

// Row represents a single matching future departure from a scan.
type Row struct {
	Date      time.Time
	Index     int
	Trip      cp.Trip
	Service   string
	Key       string
	Departure time.Time
	Opens     *time.Time
	Available bool
}

// Watcher polls CP's travel-api, sends Telegram alerts, and optionally
// auto-reserves Green Rail Pass seats.
type Watcher struct {
	Cfg         *config.Config
	Lang        string
	CP          cp.Searcher
	Origin      string
	Dest        string
	OriginName  string
	DestName    string
	Cls         int
	Pax         int
	Window      []string
	Services    map[string]bool
	TrainFilter map[string]bool
	Weekdays    map[string]bool
	Green       bool
	AutoReserve bool
	Stateless   bool
	Verbose     bool
	StatePath   string
	State       *State

	Reserver *reserve.Reserver
	SendFunc func(text string, silent bool)

	lastStateJSON  []byte
	lastPendingMsg string
	lastScanFailed bool
}

func NewWatcher(cfg *config.Config, searcher cp.Searcher) (*Watcher, error) {
	cfg.ApplyDefaults()
	j := cfg.Journey
	if searcher == nil {
		searcher = cp.NewTravelClient(cfg.Language, nil)
	}
	origin, err := searcher.StationCode(j.Origin)
	if err != nil {
		return nil, err
	}
	dest, err := searcher.StationCode(j.Destination)
	if err != nil {
		return nil, err
	}
	if tc, ok := searcher.(*cp.TravelClient); ok {
		tc.ClearStationsCache()
	}

	services := make(map[string]bool, len(j.Services))
	for _, s := range j.Services {
		services[strings.ToUpper(s)] = true
	}
	trains := make(map[string]bool, len(j.Train))
	for _, t := range j.Train {
		trains[string(t)] = true
	}
	weekdays := make(map[string]bool, len(j.Weekdays))
	var badDays []string
	for _, d := range j.Weekdays {
		short := strings.ToLower(d)
		if len(short) > 3 {
			short = short[:3]
		}
		if !validWeekdays[short] {
			badDays = append(badDays, short)
		} else {
			weekdays[short] = true
		}
	}
	if len(badDays) > 0 {
		slices.Sort(badDays)
		return nil, fmt.Errorf("unknown weekday(s) %v; use Mon..Sun", badDays)
	}

	statePath := ""
	if !cfg.Stateless && cfg.StateFile != "" {
		statePath = cfg.ResolvePath(cfg.StateFile)
	}

	w := &Watcher{
		Cfg:         cfg,
		Lang:        cfg.Language,
		CP:          searcher,
		Origin:      origin,
		Dest:        dest,
		OriginName:  j.Origin,
		DestName:    j.Destination,
		Cls:         j.TravelClass,
		Pax:         j.Passengers,
		Window:      j.TimeWindow,
		Services:    services,
		TrainFilter: trains,
		Weekdays:    weekdays,
		Green:       j.GreenPass,
		AutoReserve: cfg.AutoReserve,
		Stateless:   cfg.Stateless,
		StatePath:   statePath,
	}
	w.State = w.loadState()
	return w, nil
}

// -- state ----------------------------------------------------------------- //

func (w *Watcher) loadState() *State {
	st := &State{}
	if !w.Stateless && w.StatePath != "" {
		if raw, err := os.ReadFile(w.StatePath); err == nil {
			_ = json.Unmarshal(raw, st)
			w.lastStateJSON = raw
		}
	}
	if st.Alerts == nil {
		st.Alerts = make(map[string]*AlertState)
	}
	if st.ReservedDays == nil {
		st.ReservedDays = make(map[string]string)
	}
	if st.Started == "" {
		st.Started = time.Now().Format("2006-01-02T15:04:05")
	}
	return st
}

func (w *Watcher) saveState() {
	if w.Stateless || w.StatePath == "" {
		return
	}
	b, err := json.MarshalIndent(w.State, "", "  ")
	if err != nil {
		return
	}
	if bytes.Equal(b, w.lastStateJSON) {
		return
	}
	ext := filepath.Ext(w.StatePath)
	tmp := strings.TrimSuffix(w.StatePath, ext) + ".tmp"
	if ext == "" {
		tmp = w.StatePath + ".tmp"
	}
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return
	}
	if err := os.Rename(tmp, w.StatePath); err == nil {
		w.lastStateJSON = b
	}
}

func (w *Watcher) pruneState() {
	today := localToday().Format("2006-01-02")
	for k := range w.State.Alerts {
		day := strings.SplitN(k, "|", 2)[0]
		if day < today {
			delete(w.State.Alerts, k)
		}
	}
	for k := range w.State.ReservedDays {
		if k < today {
			delete(w.State.ReservedDays, k)
		}
	}
}

// -- dates ----------------------------------------------------------------- //

func (w *Watcher) Dates() []time.Time {
	spec := w.Cfg.Journey.Dates
	today := localToday()
	var start, end time.Time
	if spec.Mode == "range" {
		from, err1 := time.ParseInLocation("2006-01-02", spec.From, today.Location())
		to, err2 := time.ParseInLocation("2006-01-02", spec.To, today.Location())
		if err1 != nil || err2 != nil {
			return nil
		}
		start = from
		if start.Before(today) {
			start = today
		}
		end = to
	} else {
		days := spec.Days
		if days <= 0 {
			days = 7
		}
		start = today
		end = today.AddDate(0, 0, days-1)
	}
	// cp.pt sells at most 60 days ahead.
	maxEnd := today.AddDate(0, 0, 60)
	if end.After(maxEnd) {
		end = maxEnd
	}
	var out []time.Time
	for d := start; !d.After(end); d = d.AddDate(0, 0, 1) {
		if len(w.Weekdays) == 0 || w.Weekdays[weekdayShort(d)] {
			out = append(out, d)
		}
	}
	return out
}

// -- filtering ------------------------------------------------------------- //

func (w *Watcher) Matches(trip cp.Trip) bool {
	dep := trip.DepartureTime
	if dep == "" || !cp.InWindow(dep, w.Window) {
		return false
	}
	svc := strings.ToUpper(cp.ServiceOf(trip))
	if len(w.Services) > 0 {
		matched := false
		for s := range w.Services {
			if strings.Contains(svc, s) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(w.TrainFilter) > 0 && !w.TrainFilter[cp.TrainNumber(trip)] {
		return false
	}
	return true
}

func (w *Watcher) Scan() []Row {
	var rows []Row
	now := time.Now()
	days := w.Dates()
	failed := 0
	for _, day := range days {
		trips, err := w.CP.Search(w.Origin, w.Dest, day, w.Cls, w.Pax)
		if err != nil {
			failed++
			cp.Log("%s: search failed (%v)", day.Format("2006-01-02"), err)
			continue
		}
		for idx, trip := range trips {
			if !w.Matches(trip) {
				continue
			}
			dep := trip.DepartureTime
			depDT := cp.DepartureDT(day, dep)
			if !depDT.After(now) {
				continue
			}
			var opens *time.Time
			if w.Green {
				t := depDT.Add(-cp.GreenWindow)
				opens = &t
			}
			rows = append(rows, Row{
				Date:      day,
				Index:     idx,
				Trip:      trip,
				Service:   cp.ServiceOf(trip),
				Key:       fmt.Sprintf("%s|%s|%s", day.Format("2006-01-02"), cp.TrainNumber(trip), dep),
				Departure: depDT,
				Opens:     opens,
				Available: cp.Available(trip, w.Cls),
			})
		}
	}
	w.lastScanFailed = len(days) > 0 && failed == len(days)
	return rows
}

// -- one pass -------------------------------------------------------------- //

type pendingWindow struct {
	opens time.Time
	day   time.Time
	dep   string
}

func (w *Watcher) Check() []Row {
	var hits []Row
	var pending []pendingWindow
	now := time.Now()
	w.pruneState()

	for _, row := range w.Scan() {
		dayKey := row.Date.Format("2006-01-02")
		if w.AutoReserve {
			if _, booked := w.State.ReservedDays[dayKey]; booked {
				continue // already holding a seat for this journey that day
			}
		}
		if row.Opens != nil && row.Opens.After(now) {
			pending = append(pending, pendingWindow{
				opens: *row.Opens,
				day:   row.Date,
				dep:   row.Trip.DepartureTime,
			})
			continue
		}

		st, ok := w.State.Alerts[row.Key]
		if !ok {
			st = &AlertState{}
			w.State.Alerts[row.Key] = st
		}
		if st.Reserved {
			continue
		}
		if !row.Available {
			st.Available = false
			continue
		}

		hits = append(hits, row)
		if w.AutoReserve {
			w.tryReserve(row, st)
		} else if !st.Available {
			w.alert(row)
			st.AlertedAt = now.Format("2006-01-02T15:04:05")
		}
		st.Available = true
	}

	w.saveState()
	if len(hits) == 0 && len(pending) > 0 {
		earliest := pending[0]
		for _, p := range pending[1:] {
			if p.opens.Before(earliest.opens) {
				earliest = p
			}
		}
		msg := fmt.Sprintf("reservation window for %s %s opens %s",
			earliest.day.Format("2006-01-02"), earliest.dep, earliest.opens.Format("02 Jan 15:04"))
		if w.Verbose || msg != w.lastPendingMsg {
			cp.Log("%s", msg)
			w.lastPendingMsg = msg
		}
	} else {
		w.lastPendingMsg = ""
	}
	return hits
}

// -- messages -------------------------------------------------------------- //

func (w *Watcher) send(text string, silent bool) {
	if w.SendFunc != nil {
		w.SendFunc(text, silent)
		return
	}
	tok, chat := w.Cfg.Telegram.BotToken, string(w.Cfg.Telegram.ChatID)
	if tok != "" && chat != "" {
		if telegram.Send(tok, chat, text, silent) {
			cp.Log("telegram sent")
		} else {
			cp.Log("TELEGRAM FAILED")
		}
		return
	}
	cp.Log("(telegram not configured — printing instead)")
	fmt.Println(telegram.StripHTML(text))
}

func (w *Watcher) tripLine(row Row) string {
	t, day := row.Trip, row.Date
	clsLabel := "2nd"
	if w.Cls == 1 {
		clsLabel = "1st"
	}
	return fmt.Sprintf("%s %s · <b>%s → %s</b>\n%s %s · %s class\n%s → %s",
		weekdayTitle(day), day.Format("02 Jan"),
		t.DepartureTime, t.ArrivalTime,
		row.Service, cp.TrainNumber(t), clsLabel,
		html.EscapeString(w.OriginName), html.EscapeString(w.DestName))
}

func (w *Watcher) link(row Row) string {
	idx := row.Index
	return cp.BookingLink(w.Origin, w.Dest, row.Date, w.Cls, w.Pax, &idx, w.Lang)
}

func (w *Watcher) alert(row Row) {
	reg, promo := cp.PriceOf(row.Trip, w.Cls)
	var price string
	if w.Green {
		price = "€0 · Green Rail Pass"
	} else {
		if promo != nil {
			price = cp.Money(promo)
		} else {
			price = cp.Money(reg)
		}
		if promo != nil && reg != nil && *promo < *reg {
			price += fmt.Sprintf(" (was %s)", cp.Money(reg))
		}
	}
	cp.Log("AVAILABLE %s %s", row.Key, price)
	w.send(fmt.Sprintf("🚆 <b>Seat available</b>\n%s · %s\n\n<a href=\"%s\">Book now →</a>",
		w.tripLine(row), price, w.link(row)), false)
}

// -- auto-reserve ---------------------------------------------------------- //

func (w *Watcher) reserver() *reserve.Reserver {
	if w.Reserver == nil {
		w.Reserver = reserve.NewReserver(w.CP.FE(), w.Cfg, w.CP, nil, false)
	}
	return w.Reserver
}

func (w *Watcher) tryReserve(row Row, st *AlertState) {
	if st.Errors >= MaxReserveErrors {
		return
	}
	if w.Verbose || !st.FullNoted {
		cp.Log("auto-reserve: %s …", row.Key)
	}
	res := w.reserver().Reserve(row.Trip, row.Date, true)
	if w.Verbose || res.Status != reserve.StatusNoSeat || !st.FullNoted {
		cp.Log("auto-reserve: %s — %s", res.Status, res.Message)
	}
	link := fmt.Sprintf(`<a href="%s">Booking page →</a>`, w.link(row))

	switch res.Status {
	case reserve.StatusConfirmed:
		st.Reserved = true
		st.Reference = res.Reference
		w.State.ReservedDays[row.Date.Format("2006-01-02")] = row.Key
		w.State.AuthAlerted = ""
		seatLabel := res.Seat
		if seatLabel == "" {
			seatLabel = "seat not shown"
		}
		refLabel := res.Reference
		if refLabel == "" {
			refLabel = "?"
		}
		w.send(fmt.Sprintf("✅ <b>Seat reserved</b>\n%s\n%s · ref %s\n\nIt's in myCP → My trips.",
			w.tripLine(row), html.EscapeString(seatLabel), html.EscapeString(refLabel)), false)
		return

	case reserve.StatusAlreadyBooked:
		st.Reserved = true
		st.Reference = "booked elsewhere"
		w.State.ReservedDays[row.Date.Format("2006-01-02")] = row.Key
		w.send(fmt.Sprintf("ℹ️ <b>You already have this train</b>\n%s\nCP said: %s\nNot trying again for this day.",
			w.tripLine(row), html.EscapeString(cp.TruncateRunes(res.Message, 200))), true)
		return

	case reserve.StatusNoSeat:
		// The search says bookable but CP wouldn't build a cart: the train is
		// full. Keep trying every poll; tell the user once.
		w.State.AuthAlerted = ""
		if !st.FullNoted {
			st.FullNoted = true
			w.send(fmt.Sprintf("⏳ <b>Train full — watching</b>\n%s\nCP said: %s\nI'll book the moment a seat frees up.",
				w.tripLine(row), html.EscapeString(cp.TruncateRunes(res.Message, 200))), true)
		}
		return

	case reserve.StatusAuth:
		if w.State.AuthAlerted == "" {
			w.State.AuthAlerted = time.Now().Format("2006-01-02T15:04:05")
			w.send(fmt.Sprintf("🔑 <b>CP login expired — can't auto-reserve</b>\n%s\n\n"+
				"CP ends logins after 30 minutes. Run "+
				"<code>cp-seat-watch login</code> on the "+
				"watcher machine (add <code>--remember</code> to let it "+
				"log in again by itself). Book by hand meanwhile: %s",
				w.tripLine(row), link), false)
		}
		return
	}

	// not_free / error: something real went wrong — limited retries.
	st.Errors++
	last := st.Errors >= MaxReserveErrors
	tail := "Will retry next poll. Or book by hand: "
	if last {
		tail = "Giving up on this train — book by hand: "
	}
	w.send(fmt.Sprintf("⚠️ <b>Auto-reserve failed</b> (%d/%d)\n%s\n<pre>%s</pre>\n%s%s",
		st.Errors, MaxReserveErrors, w.tripLine(row),
		html.EscapeString(cp.TailRunes(res.Message, 600)), tail, link), false)
}

func (w *Watcher) Keepalive() {
	if w.AutoReserve {
		w.reserver().Auth.Keepalive()
	}
}

// -- loop & display -------------------------------------------------------- //

func sleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (w *Watcher) Run(ctx context.Context) {
	interval := w.Cfg.Poll.IntervalSeconds
	if interval < 7 {
		interval = 7
	}
	jitter := 1
	if w.Cfg.Poll.JitterSeconds != nil {
		jitter = *w.Cfg.Poll.JitterSeconds
		if jitter < 0 {
			jitter = 0
		}
	}
	hours := w.Cfg.Poll.ActiveHours

	w.Describe(true)
	failures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		if !cp.InWindow(time.Now().Format("15:04"), hours) {
			w.Keepalive()
			if !sleepCtx(ctx, 300*time.Second) {
				return
			}
			continue
		}
		hits := w.Check()
		if w.lastScanFailed {
			failures++
			backoff := min(120*time.Second, time.Duration(30<<min(failures-1, 2))*time.Second)
			cp.Log("all searches failed; backing off %s", backoff)
			w.Keepalive()
			if !sleepCtx(ctx, backoff) {
				return
			}
			continue
		}
		failures = 0
		if w.Verbose {
			if len(hits) > 0 {
				cp.Log("%d bookable now", len(hits))
			} else {
				cp.Log("no seats in window")
			}
		}
		w.Keepalive()
		delay := time.Duration(interval)*time.Second + time.Duration(rand.Float64()*float64(jitter)*float64(time.Second))
		if !sleepCtx(ctx, delay) {
			return
		}
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

func (w *Watcher) Describe(announce bool) {
	days := w.Dates()
	span := "no dates left in range"
	if len(days) > 0 {
		span = fmt.Sprintf("%s..%s", days[0].Format("2006-01-02"), days[len(days)-1].Format("2006-01-02"))
	}
	cp.Log("watching %s (%s) → %s (%s)", w.OriginName, w.Origin, w.DestName, w.Dest)

	svcDesc := "any"
	if len(w.Services) > 0 {
		svcDesc = fmt.Sprintf("%v", sortedKeys(w.Services))
	}
	var extra strings.Builder
	if len(w.TrainFilter) > 0 {
		fmt.Fprintf(&extra, " · train %v", sortedKeys(w.TrainFilter))
	}
	if len(w.Weekdays) > 0 {
		fmt.Fprintf(&extra, " · %s", strings.Join(sortedKeys(w.Weekdays), "/"))
	}
	if w.Green {
		extra.WriteString(" · Green Rail Pass (24h reservations)")
	}
	if w.AutoReserve {
		extra.WriteString(" · AUTO-RESERVE")
	}
	cp.Log("%s · %s–%s · class %d · %d pax · services %s%s",
		span, w.Window[0], w.Window[1], w.Cls, w.Pax, svcDesc, extra.String())

	if announce && w.Cfg.Telegram.BotToken != "" && w.Cfg.Telegram.ChatID != "" {
		suffix := ""
		if w.AutoReserve {
			suffix = " · auto-reserve on"
		}
		telegram.Send(
			w.Cfg.Telegram.BotToken,
			string(w.Cfg.Telegram.ChatID),
			fmt.Sprintf("👀 Watching %s → %s\n%s, %s–%s%s",
				w.OriginName, w.DestName, span, w.Window[0], w.Window[1], suffix),
			true,
		)
	}
}

// PrintTable prints the current availability table for `--check` / `check`.
func (w *Watcher) PrintTable() {
	rows := w.Scan()
	now := time.Now()
	var dayOrder []string
	byDay := make(map[string][]Row)
	for _, r := range rows {
		dk := r.Date.Format("2006-01-02")
		if _, seen := byDay[dk]; !seen {
			dayOrder = append(dayOrder, dk)
		}
		byDay[dk] = append(byDay[dk], r)
	}

	bookable := 0
	for _, dk := range dayOrder {
		items := byDay[dk]
		fmt.Printf("\n%s  (%d trains in window)\n", dk, len(items))
		for _, r := range items {
			t := r.Trip
			reg, promo := cp.PriceOf(t, w.Cls)
			var mark, note string
			if r.Opens != nil && r.Opens.After(now) {
				mark = "⏳"
				note = fmt.Sprintf("  pass window opens %s", r.Opens.Format("02 Jan 15:04"))
			} else if r.Available {
				mark = "✅"
				bookable++
			} else {
				mark = "✗ "
			}
			if st, ok := w.State.Alerts[r.Key]; ok && st.Reserved {
				note += fmt.Sprintf("  reserved (%s)", st.Reference)
			}
			price := reg
			if promo != nil {
				price = promo
			}
			fmt.Printf("  %s %s→%s %-3s %5s %s%s\n",
				mark, t.DepartureTime, t.ArrivalTime,
				r.Service, cp.TrainNumber(t), cp.Money(price), note)
		}
	}
	if len(rows) == 0 {
		fmt.Println("\nNo matching trains in the date range.")
	}
	fmt.Printf("\n%d bookable trip(s) right now (per the public search).\n", bookable)
}
