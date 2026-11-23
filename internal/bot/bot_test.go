package bot

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"cp-seat-watch/internal/auth"
	"cp-seat-watch/internal/config"
	"cp-seat-watch/internal/cp"
	"cp-seat-watch/internal/reserve"
	"cp-seat-watch/internal/telegram"
)

type fakeSearcher struct {
	mu       sync.Mutex
	fe       cp.FEConfig
	stations []cp.Station
	trips    []cp.Trip
	searches int
}

func (f *fakeSearcher) FE() cp.FEConfig { return f.fe }

func (f *fakeSearcher) Stations() ([]cp.Station, error) { return f.stations, nil }

func (f *fakeSearcher) StationCode(name string) (string, error) {
	target := cp.Norm(name)
	for _, s := range f.stations {
		if cp.Norm(s.Designation) == target || strings.Contains(cp.Norm(s.Designation), target) {
			return s.Code, nil
		}
	}
	return "", http.ErrMissingFile
}

func (f *fakeSearcher) Search(origin, dest string, day time.Time, cls, pax int) ([]cp.Trip, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.searches++
	return append([]cp.Trip(nil), f.trips...), nil
}

type tgCall struct {
	method string
	params map[string]any
}

type fakeEnv struct {
	mu       sync.Mutex
	calls    []tgCall
	updates  []map[string]any
	nextMsg  int
	nextUpd  int
	failCart int // number of POST /sale calls that return "train full"
	cartHits int
	canceled int
	confirm  int
}

func newFakeEnv(t *testing.T, fixedNow time.Time) (*fakeEnv, *fakeSearcher, *Bot) {
	t.Helper()
	env := &fakeEnv{}
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		defer env.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")

		// Telegram API
		if strings.HasPrefix(r.URL.Path, "/botTOKEN/") {
			method := strings.TrimPrefix(r.URL.Path, "/botTOKEN/")
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			env.calls = append(env.calls, tgCall{method: method, params: body})
			if method == "getUpdates" {
				u := env.updates
				env.updates = nil
				if u == nil {
					u = []map[string]any{}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": u})
				return
			}
			env.nextMsg++
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": map[string]any{"message_id": env.nextMsg}})
			return
		}

		// CP userinfo + ticketing API
		switch {
		case r.URL.Path == "/userinfo":
			_ = json.NewEncoder(w).Encode(map[string]any{"email": "user@example.com", "name": "Test User"})
		case r.Method == http.MethodPost && r.URL.Path == "/ticketing/sale":
			env.cartHits++
			if env.cartHits <= env.failCart {
				w.WriteHeader(500)
				_ = json.NewEncoder(w).Encode(map[string]any{"messages": []map[string]any{{"description": "WS:RES:116 There are not enough seats"}}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"saleID":      "SALE1",
				"reference":   "CP-REF99",
				"totalAmount": "€ 22,20",
				"travelData": map[string]any{
					"outwardTrip": []map[string]any{{
						"seatData": []map[string]any{{"carriageNumber": "21", "seatNumber": "42"}},
					}},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/ticketing/sale/SALE1/passengers":
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.Method == http.MethodGet && r.URL.Path == "/ticketing/sale/SALE1/items/available":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"code": "302", "designation": "Passe Ferrov. Verde"}})
		case r.Method == http.MethodPut && r.URL.Path == "/ticketing/sale/SALE1/items":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"saleID":      "SALE1",
				"reference":   "CP-REF99",
				"totalAmount": "€ 0,00",
				"travelData": map[string]any{
					"outwardTrip": []map[string]any{{
						"seatData": []map[string]any{{"carriageNumber": "21", "seatNumber": "42"}},
					}},
				},
			})
		case r.Method == http.MethodPut && r.URL.Path == "/ticketing/sale/SALE1/client":
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.Method == http.MethodPut && r.URL.Path == "/ticketing/sale/SALE1/confirm":
			env.confirm++
			_ = json.NewEncoder(w).Encode(map[string]any{"saleID": "SALE1", "reference": "CP-REF99"})
		case r.Method == http.MethodDelete && r.URL.Path == "/ticketing/sale/SALE1":
			env.canceled++
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)

	searcher := &fakeSearcher{
		fe: cp.FEConfig{TicketingAPIURL: srv.URL + "/ticketing"},
		stations: []cp.Station{
			{Code: "94-36004", Designation: "Coimbra-B"},
			{Code: "94-30007", Designation: "Lisboa Santa Apolonia"},
			{Code: "94-31039", Designation: "Lisboa Oriente"},
		},
		trips: []cp.Trip{
			{
				DepartureTime:  "15:39",
				ArrivalTime:    "17:33",
				Services:       "IC",
				SaleableOnline: true,
				TravelSections: []cp.TravelSection{{TrainNumber: json.RawMessage(`"523"`), ServiceCode: cp.ServiceCode{Code: "IC"}}},
				BasePrices:     []cp.BasePrice{{TravelClass: 2, PriceType: 1, CentsValue: 2220}},
			},
			{
				DepartureTime:  "18:56",
				ArrivalTime:    "20:50",
				Services:       "IC",
				SaleableOnline: true,
				TravelSections: []cp.TravelSection{{TrainNumber: json.RawMessage(`"620"`), ServiceCode: cp.ServiceCode{Code: "IC"}}},
				BasePrices:     []cp.BasePrice{{TravelClass: 2, PriceType: 1, CentsValue: 2220}},
			},
		},
	}

	cfg := &config.Config{
		Journey: config.Journey{
			Origin:      "Coimbra-B",
			Destination: "Lisboa Santa Apolonia",
			GreenPass:   true,
			TravelClass: 2,
			Passengers:  1,
		},
		CPCard: "20230001",
		Passenger: config.Passenger{
			Name:     "Test User",
			IDNumber: "12345678",
		},
		Telegram: config.Telegram{
			BotToken: "TOKEN",
			ChatID:   "777",
		},
		BaseDir: t.TempDir(),
	}
	a := auth.New("")
	a.UserinfoURL = srv.URL + "/userinfo"
	a.Tokens = auth.Tokens{
		AccessToken:  "valid-tok",
		RefreshToken: "valid-ref",
		ExpiresIn:    300,
		ObtainedAt:   time.Now().Unix(),
	}
	res := reserve.NewReserver(searcher.FE(), cfg, searcher, a, false)
	res.Stateless = true

	b, err := New(cfg, searcher, telegram.NewClient(srv.URL, "TOKEN"), res)
	if err != nil {
		t.Fatal(err)
	}
	b.Now = func() time.Time { return fixedNow }
	return env, searcher, b
}

func (e *fakeEnv) sendMsg(t *testing.T, b *Bot, chat int64, text string) {
	t.Helper()
	e.mu.Lock()
	e.nextUpd++
	e.updates = append(e.updates, map[string]any{
		"update_id": e.nextUpd,
		"message":   map[string]any{"message_id": e.nextUpd, "chat": map[string]any{"id": chat}, "text": text},
	})
	e.calls = nil
	e.mu.Unlock()
	if err := b.PollOnce(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
}

func (e *fakeEnv) press(t *testing.T, b *Bot, chat int64, data string) {
	t.Helper()
	e.mu.Lock()
	e.nextUpd++
	e.updates = append(e.updates, map[string]any{
		"update_id": e.nextUpd,
		"callback_query": map[string]any{
			"id":      strconv.Itoa(e.nextUpd),
			"data":    data,
			"message": map[string]any{"message_id": 10, "chat": map[string]any{"id": chat}},
		},
	})
	e.calls = nil
	e.mu.Unlock()
	if err := b.PollOnce(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
}

func (e *fakeEnv) texts(method string) []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, c := range e.calls {
		if c.method == method {
			if txt, ok := c.params["text"].(string); ok {
				out = append(out, txt)
			}
		}
	}
	return out
}

func TestStartsIdleAndIgnoresUnauthorizedChat(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.Local)
	env, searcher, b := newFakeEnv(t, now)

	// Idle: ProcessWatchesOnce must return <0 without calling CP.
	if d := b.ProcessWatchesOnce(context.Background()); d >= 0 {
		t.Fatalf("expected idle (<0), got %v", d)
	}
	if searcher.searches != 0 {
		t.Fatalf("expected 0 CP searches while idle, got %d", searcher.searches)
	}

	// Unauthorized chat is ignored.
	env.sendMsg(t, b, 999, "/trains today")
	if len(env.texts("sendMessage")) != 0 {
		t.Fatal("should ignore unauthorized chat")
	}
}

func TestListTrainsAndRouteSwap(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.Local)
	env, _, b := newFakeEnv(t, now)

	env.sendMsg(t, b, 777, "/trains today")
	msgs := env.texts("sendMessage")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	if !strings.Contains(msgs[0], "15:39→17:33") || !strings.Contains(msgs[0], "18:56→20:50") {
		t.Fatalf("expected both trains listed, got:\n%s", msgs[0])
	}

	env.sendMsg(t, b, 777, "/swap")
	if !strings.Contains(env.texts("sendMessage")[0], "Lisboa Santa Apolonia → Coimbra-B") {
		t.Fatal("expected route swapped")
	}

	env.sendMsg(t, b, 777, "/route oriente -> coimbra")
	if !strings.Contains(env.texts("sendMessage")[0], "Lisboa Oriente → Coimbra-B") {
		t.Fatal("expected resolved route confirmation")
	}
}

func TestProbeAndWatchAutoReserveFlow(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.Local)
	env, _, b := newFakeEnv(t, now)
	env.failCart = 1 // First cart attempt is full, second succeeds.

	// Probe runs a dry run and cancels the cart when a seat is found.
	env.failCart = 0
	env.press(t, b, 777, "p:20261124:620:18:56")
	if env.canceled != 1 || env.confirm != 0 {
		t.Fatalf("probe should cancel and not confirm: canceled=%d confirm=%d", env.canceled, env.confirm)
	}
	if !strings.Contains(env.texts("sendMessage")[0], "dry_run") {
		t.Fatalf("expected dry_run status in probe reply: %v", env.texts("sendMessage"))
	}

	// Start watch & reserve with first attempt full.
	env.cartHits = 0
	env.failCart = 1
	env.press(t, b, 777, "w:r:20261124:620:18:56")
	if len(b.jobs) != 1 {
		t.Fatalf("expected 1 watch job, got %d", len(b.jobs))
	}

	// First tick: train full → silent notification, job stays active.
	env.calls = nil
	if d := b.ProcessWatchesOnce(context.Background()); d != 0 {
		t.Fatalf("expected active poll (0), got %v", d)
	}
	if len(b.jobs) != 1 {
		t.Fatal("job should stay active after full train")
	}
	if !strings.Contains(env.texts("sendMessage")[0], "Train full") {
		t.Fatalf("expected Train full notice, got %v", env.texts("sendMessage"))
	}

	// Second tick: seat opens → confirmed and job automatically removed!
	env.calls = nil
	b.ProcessWatchesOnce(context.Background())
	if env.confirm != 1 {
		t.Fatalf("expected 1 confirmation, got %d", env.confirm)
	}
	if len(b.jobs) != 0 {
		t.Fatalf("expected job removed after confirmation, got %d", len(b.jobs))
	}
	if !strings.Contains(env.texts("sendMessage")[0], "Seat reserved!") {
		t.Fatalf("expected reservation confirmation, got %v", env.texts("sendMessage"))
	}
}

func TestPauseResumeStopAndPersistence(t *testing.T) {
	now := time.Date(2026, 11, 24, 10, 0, 0, 0, time.Local)
	env, searcher, b := newFakeEnv(t, now)

	env.sendMsg(t, b, 777, "/watch today 523")
	if len(b.jobs) != 1 {
		t.Fatalf("expected 1 job from /watch, got %d", len(b.jobs))
	}

	// Reload into a fresh Bot instance from the same state directory.
	b2, err := New(b.Cfg, searcher, b.TG, b.Reserver)
	if err != nil {
		t.Fatal(err)
	}
	if len(b2.jobs) != 1 {
		t.Fatalf("expected persisted job across restart, got %d (state path %s)", len(b2.jobs), filepath.Base(b.StatePath))
	}

	env.sendMsg(t, b, 777, "/pause")
	if d := b.ProcessWatchesOnce(context.Background()); d >= 0 {
		t.Fatalf("paused bot should return <0, got %v", d)
	}

	env.sendMsg(t, b, 777, "/resume")
	env.sendMsg(t, b, 777, "/stop")
	if len(b.jobs) != 0 {
		t.Fatal("expected 0 jobs after /stop")
	}
}

func TestParseDate(t *testing.T) {
	now := time.Date(2026, 11, 23, 18, 0, 0, 0, time.Local) // Monday
	cases := map[string]string{
		"":           "2026-11-23",
		"today":      "2026-11-23",
		"hoje":       "2026-11-23",
		"tomorrow":   "2026-11-24",
		"amanhã":     "2026-11-24",
		"+3":         "2026-11-26",
		"fri":        "2026-11-27",
		"dom":        "2026-11-29",
		"25/11":      "2026-11-25",
		"2026-12-01": "2026-12-01",
	}
	for in, want := range cases {
		got, err := ParseDate(in, now)
		if err != nil {
			t.Errorf("ParseDate(%q) error: %v", in, err)
			continue
		}
		if got.Format("2006-01-02") != want {
			t.Errorf("ParseDate(%q) = %s, want %s", in, got.Format("2006-01-02"), want)
		}
	}
}
