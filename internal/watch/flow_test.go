package watch_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cp-seat-watch/internal/auth"
	"cp-seat-watch/internal/config"
	"cp-seat-watch/internal/cp"
	"cp-seat-watch/internal/reserve"
	"cp-seat-watch/internal/watch"
)

// -------------------------------------------------------------------------- //
// fake CP server (Keycloak + ticketing API)
// -------------------------------------------------------------------------- //

type recordedCall struct {
	Method string
	Path   string
	Body   map[string]any
}

type fakeCP struct {
	mu            sync.Mutex
	calls         []recordedCall
	modeSale      string // ok | full | full_class | full400 | error500
	offerPass     bool
	alreadyBooked bool
	passWorks     bool
	refreshOK     bool
	userinfoOK    bool
	requireConsent bool
	loginPassword string
	nextID        int
}

func newFakeCP() *fakeCP {
	return &fakeCP{
		modeSale:      "ok",
		offerPass:     true,
		passWorks:     true,
		refreshOK:     true,
		userinfoOK:    true,
		loginPassword: "secret",
		nextID:        1000,
	}
}

func (f *fakeCP) saleObj(saleID int, total string) map[string]any {
	return map[string]any{
		"saleID":      saleID,
		"reference":   fmt.Sprintf("CP-FAKE%d", saleID),
		"totalAmount": total,
		"balance":     total,
		"status":      map[string]any{"code": "PENDING"},
		"clientData":  map[string]any{"clientID": "me@example.com"},
		"messages":    []any{},
		"travelData": map[string]any{
			"outwardTrip": []any{
				map[string]any{
					"seatData": []any{
						map[string]any{"trainNumber": 523, "carriageNumber": 21, "seatNumber": 67},
					},
				},
			},
			"ticketData": []any{},
		},
	}
}

func (f *fakeCP) paths(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if method == "" || c.Method == method {
			out = append(out, c.Path)
		}
	}
	return out
}

func (f *fakeCP) countPath(method, path string) int {
	n := 0
	for _, p := range f.paths(method) {
		if p == path {
			n++
		}
	}
	return n
}

func (f *fakeCP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &body); err != nil {
			body = map[string]any{"form": string(raw)}
		}
	}

	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{Method: r.Method, Path: r.URL.Path, Body: body})
	modeSale := f.modeSale
	offerPass := f.offerPass
	alreadyBooked := f.alreadyBooked
	passWorks := f.passWorks
	refreshOK := f.refreshOK
	userinfoOK := f.userinfoOK
	requireConsent := f.requireConsent
	loginPassword := f.loginPassword
	f.mu.Unlock()

	// Keycloak HTML login & consent endpoints for PKCE tests.
	switch r.URL.Path {
	case "/auth":
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><body><form id="kc-form-login" action="http://%s/login-action?tab=1&amp;sess=2" method="post"></form></body></html>`, r.Host)
		return
	case "/login-action":
		vals, _ := url.ParseQuery(string(raw))
		if vals.Get("password") != loginPassword {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, `<html><body><form id="kc-form-login" action="/login-action"><span class="kc-feedback-text">Invalid username or password.</span></form></body></html>`)
			return
		}
		if requireConsent {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<html><body><form id="kc-form-consent" action="http://%s/consent" method="post"></form></body></html>`, r.Host)
			return
		}
		http.Redirect(w, r, "https://www.cp.pt/cmd/callback?state=xyz&code=AUTH_CODE_123", http.StatusFound)
		return
	case "/consent":
		http.Redirect(w, r, "https://www.cp.pt/cmd/callback?state=xyz&code=CONSENT_CODE_456", http.StatusFound)
		return
	}

	writeJSON := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}

	if r.URL.Path == "/token" {
		vals, _ := url.ParseQuery(string(raw))
		if vals.Get("grant_type") == "authorization_code" {
			writeJSON(200, map[string]any{
				"access_token":       "AT_PKCE",
				"refresh_token":      "RT_PKCE",
				"expires_in":         300,
				"refresh_expires_in": 1800,
			})
			return
		}
		if !refreshOK {
			writeJSON(400, map[string]any{"error": "invalid_grant", "error_description": "Session not active"})
			return
		}
		writeJSON(200, map[string]any{
			"access_token":       "AT2",
			"refresh_token":      "RT2",
			"expires_in":         300,
			"refresh_expires_in": 1800,
		})
		return
	}

	if r.URL.Path == "/userinfo" {
		if !userinfoOK {
			writeJSON(401, map[string]any{"error": "invalid_token"})
			return
		}
		writeJSON(200, map[string]any{"email": "me@example.com", "name": "Me"})
		return
	}

	if r.Method == http.MethodPost && r.URL.Path == "/sale" {
		switch modeSale {
		case "full":
			writeJSON(500, map[string]any{
				"messages": []any{map[string]any{
					"code":        "WS:RES:9XX|116",
					"description": "Attention\nThere are not enough seats available for the complete request\nWS:RES:9XX|116",
				}},
				"message": "Reservation system error; WS:RES:116",
			})
			return
		case "full_class":
			writeJSON(500, map[string]any{"message": "There are no seats available in the class you selected"})
			return
		case "full400":
			writeJSON(400, map[string]any{"messages": []any{map[string]any{"code": "E123", "description": "Sem lugares disponíveis"}}})
			return
		case "error500":
			writeJSON(500, map[string]any{"message": "internal"})
			return
		}
		f.mu.Lock()
		f.nextID++
		id := f.nextID
		f.mu.Unlock()
		writeJSON(200, f.saleObj(id, "€ 22,20"))
		return
	}

	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) >= 2 && parts[0] == "sale" {
		var sid int
		fmt.Sscanf(parts[1], "%d", &sid)
		tail := strings.Join(parts[2:], "/")
		if r.Method == http.MethodDelete && tail == "" {
			writeJSON(200, map[string]any{})
			return
		}
		if r.Method == http.MethodGet && tail == "items/available" {
			if offerPass {
				writeJSON(200, []any{map[string]any{"code": "302", "designation": "Passe Ferrov. Verde"}})
			} else {
				writeJSON(200, []any{})
			}
			return
		}
		if r.Method == http.MethodPut && tail == "items" && alreadyBooked {
			writeJSON(500, map[string]any{"message": "You have already booked this train on the selected date\nSIV:BSC:5151"})
			return
		}
		if r.Method == http.MethodPut && tail == "items" {
			total := "€ 22,20"
			if passWorks {
				total = "€ 0,00"
			}
			writeJSON(200, f.saleObj(sid, total))
			return
		}
		if r.Method == http.MethodPut && (tail == "passengers" || tail == "client") {
			writeJSON(200, map[string]any{})
			return
		}
		if r.Method == http.MethodPut && tail == "confirm" {
			writeJSON(200, map[string]any{
				"saleID":    sid,
				"reference": fmt.Sprintf("CP-FAKE%d", sid),
				"status":    map[string]any{"code": "CONFIRMED"},
			})
			return
		}
	}

	writeJSON(404, map[string]any{"message": fmt.Sprintf("no route %s %s", r.Method, r.URL.Path)})
}

// -------------------------------------------------------------------------- //
// fake public search
// -------------------------------------------------------------------------- //

func makeTrip(dep time.Time, saleable bool) cp.Trip {
	return cp.Trip{
		DepartureTime:  dep.Format("15:04"),
		ArrivalTime:    dep.Add(114 * time.Minute).Format("15:04"),
		Services:       "IC",
		SaleableOnline: saleable,
		TravelSections: []cp.TravelSection{{
			TrainNumber:      json.RawMessage("523"),
			ServiceCode:      cp.ServiceCode{Code: "IC", Designation: "Intercidades"},
			DepartureStation: cp.Station{Code: "94-31039", Designation: "Lisboa Oriente"},
			ArrivalStation:   cp.Station{Code: "94-36004", Designation: "Coimbra-B"},
		}},
		BasePrices: []cp.BasePrice{{TravelClass: 2, PriceType: 1, CentsValue: 2220}},
	}
}

type fakeSearch struct {
	fe       cp.FEConfig
	dep      time.Time
	saleable bool
	searches int
}

func (s *fakeSearch) FE() cp.FEConfig { return s.fe }

func (s *fakeSearch) Stations() ([]cp.Station, error) {
	return []cp.Station{
		{Code: "94-31039", Designation: "Lisboa Oriente"},
		{Code: "94-36004", Designation: "Coimbra-B"},
	}, nil
}

func (s *fakeSearch) StationCode(name string) (string, error) {
	codes := map[string]string{
		"Lisboa Oriente": "94-31039",
		"Coimbra-B":      "94-36004",
	}
	code, ok := codes[name]
	if !ok {
		return "", fmt.Errorf("unknown station %s", name)
	}
	return code, nil
}

func (s *fakeSearch) Search(origin, dest string, day time.Time, cls, pax int) ([]cp.Trip, error) {
	s.searches++
	if day.Format("2006-01-02") != s.dep.Format("2006-01-02") {
		return nil, nil
	}
	return []cp.Trip{makeTrip(s.dep, s.saleable)}, nil
}

// -------------------------------------------------------------------------- //
// test harness
// -------------------------------------------------------------------------- //

type testEnv struct {
	t      *testing.T
	tmp    string
	fake   *fakeCP
	srv    *httptest.Server
	fe     cp.FEConfig
	dep    time.Time
	search *fakeSearch
	cfg    *config.Config
	sent   []string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	t.Setenv("CP_USER", "")
	t.Setenv("CP_PASS", "")

	tmp := t.TempDir()
	fake := newFakeCP()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	fe := cp.FallbackAPI()
	fe.TicketingAPIURL = srv.URL

	dep := time.Now().Add(3 * time.Hour).Truncate(time.Minute)
	search := &fakeSearch{fe: fe, dep: dep, saleable: true}

	cfg := &config.Config{
		Journey: config.Journey{
			Origin:      "Lisboa Oriente",
			Destination: "Coimbra-B",
			Dates:       config.DateSpec{Mode: "next_days", Days: 2},
			TimeWindow:  []string{"00:00", "23:59"},
			Services:    []string{"IC"},
			Train:       []config.FlexString{"523"},
			GreenPass:   true,
			TravelClass: 2,
			Passengers:  1,
		},
		AutoReserve: true,
		CPCard:      "1234567890",
		Passenger: config.Passenger{
			Name:     "Test Person",
			IDType:   "CC",
			IDNumber: "00000000ZZ0",
		},
		StateFile: filepath.Join(tmp, "state.json"),
		BaseDir:   tmp,
	}
	cfg.ApplyDefaults()

	env := &testEnv{
		t:      t,
		tmp:    tmp,
		fake:   fake,
		srv:    srv,
		fe:     fe,
		dep:    dep,
		search: search,
		cfg:    cfg,
	}
	env.writeSession(0, 1800, "AT1")
	return env
}

func (e *testEnv) writeSession(ageSec int64, refreshLeft int, at string) {
	e.t.Helper()
	p := filepath.Join(e.tmp, "session.json")
	tok := auth.Tokens{
		AccessToken:      at,
		RefreshToken:     "RT1",
		ExpiresIn:        300,
		RefreshExpiresIn: refreshLeft,
		ObtainedAt:       time.Now().Unix() - ageSec,
	}
	b, _ := json.Marshal(tok)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) newAuth() *auth.Auth {
	a := auth.New(filepath.Join(e.tmp, "session.json"))
	a.CredentialsPath = filepath.Join(e.tmp, "credentials.json")
	a.AuthURL = e.srv.URL + "/auth"
	a.TokenURL = e.srv.URL + "/token"
	a.UserinfoURL = e.srv.URL + "/userinfo"
	a.Load()
	return a
}

func (e *testEnv) newReserver() *reserve.Reserver {
	return reserve.NewReserver(e.fe, e.cfg, e.search, e.newAuth(), false)
}

func (e *testEnv) newWatcher() *watch.Watcher {
	e.t.Helper()
	w, err := watch.NewWatcher(e.cfg, e.search)
	if err != nil {
		e.t.Fatal(err)
	}
	w.Reserver = e.newReserver()
	w.SendFunc = func(text string, silent bool) {
		e.sent = append(e.sent, text)
	}
	return w
}

// -------------------------------------------------------------------------- //
// ReserveFlow tests
// -------------------------------------------------------------------------- //

func TestBooksFreeSeatInSiteOrder(t *testing.T) {
	e := newTestEnv(t)
	w := e.newWatcher()
	hits := w.Check()
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
	var salePaths []string
	for _, p := range e.fake.paths("") {
		if strings.HasPrefix(p, "/sale") {
			salePaths = append(salePaths, p)
		}
	}
	if len(salePaths) != 6 {
		t.Fatalf("expected 6 sale calls, got %v", salePaths)
	}
	sid := strings.Split(salePaths[1], "/")[2]
	want := []string{
		"/sale",
		"/sale/" + sid + "/passengers",
		"/sale/" + sid + "/items/available",
		"/sale/" + sid + "/items",
		"/sale/" + sid + "/client",
		"/sale/" + sid + "/confirm",
	}
	for i := range want {
		if salePaths[i] != want[i] {
			t.Fatalf("call %d = %q, want %q (all: %v)", i, salePaths[i], want[i], salePaths)
		}
	}

	var itemsBody map[string]any
	for _, c := range e.fake.calls {
		if c.Method == http.MethodPut && strings.HasSuffix(c.Path, "/items") {
			itemsBody = c.Body
		}
	}
	reqItems := itemsBody["requestedItems"].([]any)
	firstItem := reqItems[0].(map[string]any)
	if firstItem["inputData"] != "1234567890" {
		t.Fatalf("expected cp_card 1234567890, got %v", firstItem["inputData"])
	}

	lastMsg := e.sent[len(e.sent)-1]
	if !strings.Contains(lastMsg, "Seat reserved") || !strings.Contains(lastMsg, "carriage 21 seat 67") {
		t.Fatalf("unexpected confirmation message: %s", lastMsg)
	}

	rawState, err := os.ReadFile(filepath.Join(e.tmp, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st watch.State
	if err := json.Unmarshal(rawState, &st); err != nil {
		t.Fatal(err)
	}
	if _, ok := st.ReservedDays[e.dep.Format("2006-01-02")]; !ok {
		t.Fatalf("expected day in reserved_days: %+v", st.ReservedDays)
	}
	foundReserved := false
	for _, a := range st.Alerts {
		if a.Reserved {
			foundReserved = true
		}
	}
	if !foundReserved {
		t.Fatalf("expected alert to be marked reserved")
	}

	// Next polls (and a restart) must not book again.
	postsBefore := len(e.fake.paths(http.MethodPost))
	e.newWatcher().Check()
	e.newWatcher().Check()
	if got := len(e.fake.paths(http.MethodPost)); got != postsBefore {
		t.Fatalf("expected no more POSTs after booking, had %d now %d", postsBefore, got)
	}
	if _, err := os.Stat(filepath.Join(e.tmp, "confirmed.json")); err != nil {
		t.Fatalf("expected confirmed.json to exist: %v", err)
	}
}

func TestFullTrainKeepsTryingWithoutGivingUp(t *testing.T) {
	e := newTestEnv(t)
	e.fake.modeSale = "full"
	w := e.newWatcher()
	for range 5 {
		w.Check()
	}
	if got := e.fake.countPath(http.MethodPost, "/sale"); got != 5 {
		t.Fatalf("expected 5 POST /sale attempts, got %d", got)
	}
	if len(e.sent) != 1 || !strings.Contains(e.sent[0], "not enough seats") {
		t.Fatalf("expected 1 train-full alert, got %v", e.sent)
	}
	// A seat frees up.
	e.fake.modeSale = "ok"
	w.Check()
	if !strings.Contains(e.sent[len(e.sent)-1], "Seat reserved") {
		t.Fatalf("expected reservation after seat opens, got %v", e.sent)
	}
}

func TestPassNotOfferedCancelsCartAndCapsRetries(t *testing.T) {
	e := newTestEnv(t)
	e.fake.offerPass = false
	w := e.newWatcher()
	for range 5 {
		w.Check()
	}
	if got := e.fake.countPath(http.MethodPost, "/sale"); got != watch.MaxReserveErrors {
		t.Fatalf("expected %d POST /sale attempts, got %d", watch.MaxReserveErrors, got)
	}
	if got := len(e.fake.paths(http.MethodDelete)); got != watch.MaxReserveErrors {
		t.Fatalf("expected %d DELETE cancels, got %d", watch.MaxReserveErrors, got)
	}
	if !strings.Contains(e.sent[len(e.sent)-1], "Giving up") {
		t.Fatalf("expected 'Giving up' in last alert: %s", e.sent[len(e.sent)-1])
	}
	if strings.Contains(strings.Join(e.fake.paths(""), " "), "/confirm") {
		t.Fatalf("must never call /confirm when pass not offered")
	}
}

func TestAlreadyBookedElsewhereStopsForTheDay(t *testing.T) {
	e := newTestEnv(t)
	e.fake.alreadyBooked = true
	w := e.newWatcher()
	for range 4 {
		w.Check()
	}
	if got := e.fake.countPath(http.MethodPost, "/sale"); got != 1 {
		t.Fatalf("expected 1 POST /sale, got %d", got)
	}
	if got := len(e.fake.paths(http.MethodDelete)); got != 1 {
		t.Fatalf("expected 1 DELETE to release seat, got %d", got)
	}
	if len(e.sent) != 1 || !strings.Contains(e.sent[0], "already have this train") {
		t.Fatalf("unexpected alerts: %v", e.sent)
	}
	if strings.Contains(strings.Join(e.fake.paths(""), " "), "/confirm") {
		t.Fatalf("must not confirm when already booked")
	}
}

func TestPassRefusedCancels(t *testing.T) {
	e := newTestEnv(t)
	e.fake.passWorks = false
	res := e.newReserver().Reserve(makeTrip(e.dep, true), e.dep, true)
	if res.Status != reserve.StatusNotFree {
		t.Fatalf("got status %q, want %q", res.Status, reserve.StatusNotFree)
	}
	if !strings.Contains(res.Message, "cart cancelled") {
		t.Fatalf("expected cart cancelled in message, got %q", res.Message)
	}
}

func TestProbeDoesNotConfirm(t *testing.T) {
	e := newTestEnv(t)
	res := e.newReserver().Reserve(makeTrip(e.dep, true), e.dep, false)
	if res.Status != reserve.StatusDryRun {
		t.Fatalf("got status %q, want %q", res.Status, reserve.StatusDryRun)
	}
	for _, p := range e.fake.paths("") {
		if strings.HasSuffix(p, "/confirm") {
			t.Fatalf("probe must not call /confirm")
		}
	}
	if got := len(e.fake.paths(http.MethodDelete)); got != 1 {
		t.Fatalf("expected 1 DELETE cancel, got %d", got)
	}
}

func TestEveryFullTrainWordingIsNoSeat(t *testing.T) {
	for _, mode := range []string{"full", "full_class", "full400"} {
		t.Run(mode, func(t *testing.T) {
			e := newTestEnv(t)
			e.fake.modeSale = mode
			res := e.newReserver().Reserve(makeTrip(e.dep, true), e.dep, true)
			if res.Status != reserve.StatusNoSeat {
				t.Fatalf("mode %s: got %q, want %q (%s)", mode, res.Status, reserve.StatusNoSeat, res.Message)
			}
		})
	}
}

func TestServerErrorIsErrorNotFullTrain(t *testing.T) {
	e := newTestEnv(t)
	e.fake.modeSale = "error500"
	res := e.newReserver().Reserve(makeTrip(e.dep, true), e.dep, true)
	if res.Status != reserve.StatusError {
		t.Fatalf("got %q, want %q", res.Status, reserve.StatusError)
	}
}

// -------------------------------------------------------------------------- //
// Session & Auth tests
// -------------------------------------------------------------------------- //

func TestExpiredAccessTokenIsRefreshed(t *testing.T) {
	e := newTestEnv(t)
	e.writeSession(400, 1800, "AT1")
	w := e.newWatcher()
	w.Check()
	if e.fake.countPath(http.MethodPost, "/token") == 0 {
		t.Fatalf("expected /token refresh call")
	}
	if !strings.Contains(e.sent[len(e.sent)-1], "Seat reserved") {
		t.Fatalf("expected Seat reserved, got %v", e.sent)
	}
	p := filepath.Join(e.tmp, "session.json")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var saved auth.Tokens
	_ = json.Unmarshal(raw, &saved)
	if saved.AccessToken != "AT2" {
		t.Fatalf("expected AT2, got %q", saved.AccessToken)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("expected mode 0600, got %o", perm)
	}
}

func TestDeadSessionAlertsOnceThenRecoversAfterLogin(t *testing.T) {
	e := newTestEnv(t)
	e.writeSession(4000, 1800, "AT1")
	e.fake.refreshOK = false
	w := e.newWatcher()
	w.Check()
	w.Check()
	if len(e.sent) != 1 || !strings.Contains(e.sent[0], "login expired") {
		t.Fatalf("expected 1 login expired alert, got %v", e.sent)
	}
	if e.fake.countPath(http.MethodPost, "/sale") != 0 {
		t.Fatalf("expected no /sale calls while logged out")
	}

	// Simulate user running `cp-seat-watch login` in another shell.
	time.Sleep(15 * time.Millisecond)
	e.writeSession(0, 1800, "AT-fresh")
	e.fake.refreshOK = true
	w.Check()
	if !strings.Contains(e.sent[len(e.sent)-1], "Seat reserved") {
		t.Fatalf("expected recovery after fresh session.json, got %v", e.sent)
	}
}

func TestDeadSessionRelogsFromEnv(t *testing.T) {
	e := newTestEnv(t)
	e.writeSession(4000, 1800, "AT1")
	e.fake.refreshOK = false

	a := e.newAuth()
	var called []string
	a.LoginFunc = func(user, pw string) (auth.Tokens, error) {
		called = append(called, user)
		a.Tokens = auth.Tokens{
			AccessToken:      "AT3",
			RefreshToken:     "RT3",
			ExpiresIn:        300,
			RefreshExpiresIn: 1800,
			ObtainedAt:       time.Now().Unix(),
		}
		_ = a.Save()
		return a.Tokens, nil
	}
	t.Setenv("CP_USER", "me@example.com")
	t.Setenv("CP_PASS", "x")

	tok, err := a.AccessToken()
	if err != nil {
		t.Fatal(err)
	}
	if tok != "AT3" {
		t.Fatalf("got %q, want AT3", tok)
	}
	if len(called) != 1 || called[0] != "me@example.com" {
		t.Fatalf("unexpected login calls: %v", called)
	}
}

func TestDeadSessionRelogsFromSavedFile(t *testing.T) {
	e := newTestEnv(t)
	e.writeSession(4000, 1800, "AT1")
	e.fake.refreshOK = false

	a := e.newAuth()
	if err := auth.SaveCredentials(a.CredentialsPath, "me@example.com", "x"); err != nil {
		t.Fatal(err)
	}
	var seen [][2]string
	a.LoginFunc = func(user, pw string) (auth.Tokens, error) {
		seen = append(seen, [2]string{user, pw})
		a.Tokens = auth.Tokens{
			AccessToken:      "AT4",
			RefreshToken:     "RT4",
			ExpiresIn:        300,
			RefreshExpiresIn: 1800,
			ObtainedAt:       time.Now().Unix(),
		}
		_ = a.Save()
		return a.Tokens, nil
	}

	tok, err := a.AccessToken()
	if err != nil {
		t.Fatal(err)
	}
	if tok != "AT4" {
		t.Fatalf("got %q, want AT4", tok)
	}
	if len(seen) != 1 || seen[0] != [2]string{"me@example.com", "x"} {
		t.Fatalf("unexpected credentials passed: %v", seen)
	}
}

func TestKeepaliveRefreshesBeforeIdleTimeout(t *testing.T) {
	e := newTestEnv(t)
	a := e.newAuth()
	if !a.Keepalive() {
		t.Fatalf("expected keepalive true on fresh session")
	}
	if e.fake.countPath(http.MethodPost, "/token") != 0 {
		t.Fatalf("fresh session should not refresh")
	}
	e.writeSession(1000, 1800, "AT1") // past half of 1800s idle limit
	a = e.newAuth()
	if !a.Keepalive() {
		t.Fatalf("expected keepalive refresh to succeed")
	}
	if e.fake.countPath(http.MethodPost, "/token") == 0 {
		t.Fatalf("expected /token refresh call")
	}
}

func TestPKCELoginFlowAndConsent(t *testing.T) {
	e := newTestEnv(t)
	a := e.newAuth()

	// Bad password is rejected with Keycloak feedback text.
	if _, err := a.Login("me@example.com", "wrong"); err == nil || !strings.Contains(err.Error(), "Invalid username or password") {
		t.Fatalf("expected login rejection, got %v", err)
	}

	// Direct callback redirect succeeds and persists tokens.
	tok, err := a.Login("me@example.com", "secret")
	if err != nil {
		t.Fatalf("expected PKCE login to succeed: %v", err)
	}
	if tok.AccessToken != "AT_PKCE" {
		t.Fatalf("got %q, want AT_PKCE", tok.AccessToken)
	}

	// Consent screen flow succeeds.
	e.fake.requireConsent = true
	tok, err = a.Login("me@example.com", "secret")
	if err != nil {
		t.Fatalf("expected consent login to succeed: %v", err)
	}
	if tok.AccessToken != "AT_PKCE" {
		t.Fatalf("got %q, want AT_PKCE", tok.AccessToken)
	}
}

// -------------------------------------------------------------------------- //
// Alerts & Filters tests
// -------------------------------------------------------------------------- //

func TestManualModeAlertsOncePerOpening(t *testing.T) {
	e := newTestEnv(t)
	e.cfg.AutoReserve = false
	w := e.newWatcher()
	w.Check()
	w.Check()
	if len(e.sent) != 1 || !strings.Contains(e.sent[0], "Seat available") {
		t.Fatalf("expected 1 Seat available alert, got %v", e.sent)
	}
	e.search.saleable = false
	w.Check()
	e.search.saleable = true
	w.Check()
	if len(e.sent) != 2 {
		t.Fatalf("expected 2 alerts after flip, got %d", len(e.sent))
	}
	if len(e.fake.paths("")) != 0 {
		t.Fatalf("manual mode must never touch ticketing API: %v", e.fake.paths(""))
	}
}

func TestGreenPassWaitsFor24hWindow(t *testing.T) {
	e := newTestEnv(t)
	e.dep = time.Now().Truncate(time.Minute).Add(30 * time.Hour)
	e.search.dep = e.dep
	e.cfg.Journey.Dates = config.DateSpec{Mode: "next_days", Days: 3}
	w := e.newWatcher()
	if hits := w.Check(); len(hits) != 0 {
		t.Fatalf("expected 0 hits outside 24h window, got %d", len(hits))
	}
	if len(e.fake.paths("")) != 0 {
		t.Fatalf("must not touch ticketing outside 24h window")
	}
}

func TestWeekdayFilter(t *testing.T) {
	e := newTestEnv(t)
	now := time.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	short := strings.ToLower(today.Weekday().String()[:3])
	e.cfg.Journey.Weekdays = []string{short}
	e.cfg.Journey.Dates = config.DateSpec{Mode: "next_days", Days: 7}
	w, err := watch.NewWatcher(e.cfg, e.search)
	if err != nil {
		t.Fatal(err)
	}
	days := w.Dates()
	if len(days) != 1 || days[0].Format("2006-01-02") != today.Format("2006-01-02") {
		t.Fatalf("expected [%s], got %v", today.Format("2006-01-02"), days)
	}
}

func TestPastRangeIsEmptyNotCrash(t *testing.T) {
	e := newTestEnv(t)
	e.cfg.Journey.Dates = config.DateSpec{Mode: "range", From: "2026-01-01", To: "2026-01-02"}
	w := e.newWatcher()
	if days := w.Dates(); len(days) != 0 {
		t.Fatalf("expected empty dates for past range, got %v", days)
	}
	w.Describe(false)
	if hits := w.Check(); len(hits) != 0 {
		t.Fatalf("expected 0 hits for past range, got %d", len(hits))
	}
}

// -------------------------------------------------------------------------- //
// Unit tests for helpers
// -------------------------------------------------------------------------- //

func TestTextAndTimeHelpers(t *testing.T) {
	if got := cp.Norm("Lisboa - Santa Apolónia"); got != "lisboa santa apolonia" {
		t.Fatalf("Norm accent fold = %q", got)
	}
	if got := cp.Norm("São Bento / Guimarães"); got != "sao bento guimaraes" {
		t.Fatalf("Norm Portuguese accents = %q", got)
	}
	if v, ok := cp.ParseAmount("€ 22,20"); !ok || v != 22.20 {
		t.Fatalf("ParseAmount(€ 22,20) = %v, %v", v, ok)
	}
	if v, ok := cp.ParseAmount("€ 0,00"); !ok || v != 0.0 {
		t.Fatalf("ParseAmount(€ 0,00) = %v, %v", v, ok)
	}
	if !cp.InWindow("23:45", []string{"23:00", "01:00"}) || !cp.InWindow("00:30", []string{"23:00", "01:00"}) {
		t.Fatalf("InWindow should support crossing midnight")
	}
	if cp.InWindow("12:00", []string{"23:00", "01:00"}) {
		t.Fatalf("12:00 should not be in 23:00..01:00")
	}
}

func TestStatelessWritesNothingToDisk(t *testing.T) {
	e := newTestEnv(t)
	emptyDir := t.TempDir()
	e.cfg.Stateless = true
	e.cfg.BaseDir = emptyDir
	e.cfg.StateFile = ""

	a := auth.New("") // stateless in-memory auth
	a.AuthURL = e.srv.URL + "/auth"
	a.TokenURL = e.srv.URL + "/token"
	a.UserinfoURL = e.srv.URL + "/userinfo"
	a.Tokens = auth.Tokens{
		AccessToken:      "AT1",
		RefreshToken:     "RT1",
		ExpiresIn:        300,
		RefreshExpiresIn: 1800,
		ObtainedAt:       time.Now().Unix() - 400, // forces refresh in memory
	}

	w, err := watch.NewWatcher(e.cfg, e.search)
	if err != nil {
		t.Fatal(err)
	}
	w.Reserver = reserve.NewReserver(e.fe, e.cfg, e.search, a, false)
	w.SendFunc = func(text string, silent bool) { e.sent = append(e.sent, text) }

	hits := w.Check()
	if len(hits) != 1 {
		t.Fatalf("expected 1 hit, got %d", len(hits))
	}
	if len(e.sent) == 0 || !strings.Contains(e.sent[len(e.sent)-1], "Seat reserved") {
		t.Fatalf("expected Seat reserved in stateless mode, got %v", e.sent)
	}
	if a.Tokens.AccessToken != "AT2" {
		t.Fatalf("expected in-memory refresh to AT2, got %q", a.Tokens.AccessToken)
	}

	entries, err := os.ReadDir(emptyDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected zero files written in stateless mode, found %d", len(entries))
	}
}

func TestDirtyStateAvoidsRedundantWrites(t *testing.T) {
	e := newTestEnv(t)
	e.cfg.AutoReserve = false
	w := e.newWatcher()
	w.Check()

	statePath := filepath.Join(e.tmp, "state.json")
	info1, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)

	// Second check with no state changes must not touch state.json.
	w.Check()
	info2, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !info1.ModTime().Equal(info2.ModTime()) {
		t.Fatalf("state.json was rewritten despite no changes (%v vs %v)", info1.ModTime(), info2.ModTime())
	}
}

func TestConfigApplyEnv(t *testing.T) {
	t.Setenv("CP_TELEGRAM_BOT_TOKEN", "tok-env")
	t.Setenv("CP_TELEGRAM_CHAT_ID", "99999")
	t.Setenv("CP_CARD", "7777777777")
	t.Setenv("CP_PASSENGER_ID", "12345678")
	t.Setenv("STATE_DIRECTORY", "/var/lib/cp-seat-watch")

	var cfg config.Config
	cfg.ApplyDefaults()
	cfg.ApplyEnv()

	if cfg.Telegram.BotToken != "tok-env" || string(cfg.Telegram.ChatID) != "99999" {
		t.Fatalf("unexpected telegram env: %+v", cfg.Telegram)
	}
	if string(cfg.CPCard) != "7777777777" || string(cfg.Passenger.IDNumber) != "12345678" {
		t.Fatalf("unexpected passenger/card env: %q / %q", cfg.CPCard, cfg.Passenger.IDNumber)
	}
	if cfg.BaseDir != "/var/lib/cp-seat-watch" {
		t.Fatalf("expected BaseDir from STATE_DIRECTORY, got %q", cfg.BaseDir)
	}
}
