package reserve

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cp-seat-watch/internal/auth"
	"cp-seat-watch/internal/config"
	"cp-seat-watch/internal/cp"
)

// Green Rail Pass discount item 302 ("Passe Ferrov. Verde") in SIV.
var (
	PassCodes = map[string]bool{"302": true}
	PassHints = []string{
		"rail green pass",
		"green rail pass",
		"passe ferroviario verde",
		"passe ferroviário verde",
		"passe ferrov. verde",
	}

	// Both wordings seen from POST /sale (HTTP 500) on a full IC on 2026-11-15.
	ReNoSeats = regexp.MustCompile(`(?i)not enough seats|no seats available|WS:RES:11[46]|sem lugares|lugares (suficientes|dispon)`)

	// Applying the pass when you already hold a reservation on that train
	// (HTTP 500 from PUT /sale/{id}/items, seen 2026-11-15). Final for that day.
	ReAlreadyBooked = regexp.MustCompile(`(?i)already booked this train|SIV:BSC:5151`)
)

// APIError represents an HTTP error response from the ticketing API.
type APIError struct {
	Message string
	Code    int
	Body    string
}

func (e *APIError) Error() string { return e.Message }

// Ticketing talks to cp.pt's authenticated ticketing-api.
type Ticketing struct {
	FE      cp.FEConfig
	Auth    *auth.Auth
	BaseURL string
	Client  *http.Client
}

func NewTicketing(fe cp.FEConfig, a *auth.Auth) *Ticketing {
	return &Ticketing{
		FE:      fe,
		Auth:    a,
		BaseURL: strings.TrimRight(fe.TicketingAPIURL, "/"),
		Client: &http.Client{
			Timeout:   60 * time.Second,
			Transport: cp.NewCompactTransport(),
		},
	}
}

// Call executes an authenticated JSON request against the ticketing API and
// returns the raw response body.
func (t *Ticketing) Call(method, path string, body any, clientID string) (json.RawMessage, error) {
	if t.FE.TicketingAPIKey == "" && t.BaseURL == strings.TrimRight(cp.FallbackAPI().TicketingAPIURL, "/") {
		t.FE = cp.FetchFEConfig()
		if t.FE.TicketingAPIURL != "" {
			t.BaseURL = strings.TrimRight(t.FE.TicketingAPIURL, "/")
		}
	}
	tok, err := t.Auth.AccessToken()
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, t.BaseURL+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Api-Key", t.FE.TicketingAPIKey)
	req.Header.Set("x-cp-connect-id", t.FE.XCCK)
	req.Header.Set("x-cp-connect-secret", t.FE.XCCS)
	req.Header.Set("x-access-token", tok)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", cp.UA)
	req.Header.Set("Referer", "https://www.cp.pt/")
	if clientID != "" {
		req.Header.Set("x-cp-client-id", clientID)
	}

	resp, err := t.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		text := string(raw)
		return nil, &APIError{
			Message: fmt.Sprintf("%s %s → %d: %s", method, path, resp.StatusCode, cp.APIMessage(text)),
			Code:    resp.StatusCode,
			Body:    text,
		}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return json.RawMessage("{}"), nil
	}
	return json.RawMessage(raw), nil
}

// Sale holds the parsed ticketing cart / reservation fields alongside the
// original JSON payload for lossless dumping to probe.json / confirmed.json.
type Sale struct {
	SaleID      config.FlexString `json:"saleID"`
	Reference   string            `json:"reference"`
	TotalAmount string            `json:"totalAmount"`
	Balance     string            `json:"balance"`
	Status      *struct {
		Code string `json:"code"`
	} `json:"status"`
	ClientData *struct {
		ClientID string `json:"clientID"`
	} `json:"clientData"`
	Messages   []any `json:"messages"`
	TravelData *struct {
		OutwardTrip []struct {
			SeatData []struct {
				CarriageNumber config.FlexString `json:"carriageNumber"`
				SeatNumber     config.FlexString `json:"seatNumber"`
			} `json:"seatData"`
		} `json:"outwardTrip"`
		TicketData []struct {
			Code *struct {
				Designation string `json:"designation"`
			} `json:"code"`
			ItemData *struct {
				Amount string `json:"amount"`
			} `json:"itemData"`
			Items []struct {
				ItemType string `json:"itemType"`
				Code     *struct {
					Designation string `json:"designation"`
				} `json:"code"`
				ItemData *struct {
					Amount string `json:"amount"`
				} `json:"itemData"`
			} `json:"items"`
		} `json:"ticketData"`
	} `json:"travelData"`

	Raw json.RawMessage `json:"-"`
}

func parseSale(raw json.RawMessage) (*Sale, error) {
	var s Sale
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	s.Raw = raw
	return &s, nil
}

// PrettyJSON formats a raw JSON blob with 2-space indentation.
func PrettyJSON(raw json.RawMessage) []byte {
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return raw
	}
	return buf.Bytes()
}

// SeatsOf returns human-readable seat assignments ("carriage 21 seat 67").
func SeatsOf(sale *Sale) []string {
	if sale == nil || sale.TravelData == nil {
		return nil
	}
	var out []string
	for _, s := range sale.TravelData.OutwardTrip {
		for _, sd := range s.SeatData {
			out = append(out, fmt.Sprintf("carriage %s seat %s", sd.CarriageNumber, sd.SeatNumber))
		}
	}
	return out
}

// Summarise prints a compact summary of a cart / reservation to stdout.
func Summarise(sale *Sale) {
	if sale == nil {
		return
	}
	fmt.Printf("  saleID      %s  ref %s\n", sale.SaleID, sale.Reference)
	fmt.Printf("  total       %s   balance %s\n", sale.TotalAmount, sale.Balance)
	statusCode := ""
	if sale.Status != nil {
		statusCode = sale.Status.Code
	}
	fmt.Printf("  status      %s\n", statusCode)
	if sale.TravelData != nil {
		for _, t := range sale.TravelData.TicketData {
			dsg := ""
			if t.Code != nil {
				dsg = t.Code.Designation
			}
			amt := ""
			if t.ItemData != nil {
				amt = t.ItemData.Amount
			}
			fmt.Printf("  ticket      %s amount=%s\n", dsg, amt)
			for _, it := range t.Items {
				idsg := ""
				if it.Code != nil {
					idsg = it.Code.Designation
				}
				iamt := ""
				if it.ItemData != nil {
					iamt = it.ItemData.Amount
				}
				fmt.Printf("    + %s %s %s\n", it.ItemType, idsg, iamt)
			}
		}
	}
	for _, seat := range SeatsOf(sale) {
		fmt.Printf("  seat        %s\n", seat)
	}
	for _, m := range sale.Messages {
		fmt.Printf("  message     %v\n", m)
	}
}

// SaleBody builds the POST /sale payload matching cp.pt's checkout request.
func SaleBody(trip cp.Trip, day string, quantity, cls int) map[string]any {
	secs := make([]map[string]any, 0, len(trip.TravelSections))
	for _, s := range trip.TravelSections {
		secs = append(secs, map[string]any{
			"trainNumber":      s.TrainNumber,
			"departureStation": map[string]any{"code": s.DepartureStation.Code},
			"arrivalStation":   map[string]any{"code": s.ArrivalStation.Code},
			"serviceCode": map[string]any{
				"code":        s.ServiceCode.Code,
				"designation": s.ServiceCode.Designation,
			},
		})
	}
	return map[string]any{
		"quantity":    quantity,
		"travelClass": map[string]any{"code": strconv.Itoa(cls)},
		"travelDate":  day,
		"outwardTrip": secs,
		"seatOptions": nil,
		"lang":        "EN",
	}
}

// Result statuses match the Python CLI exit codes and watcher dispatch.
const (
	StatusConfirmed     = "confirmed"
	StatusDryRun        = "dry_run"
	StatusNoSeat        = "no_seat"
	StatusNotFree       = "not_free"
	StatusAlreadyBooked = "already_booked"
	StatusAuth          = "auth"
	StatusError         = "error"
)

// Result is the outcome of a single reservation attempt.
type Result struct {
	Status    string
	Message   string
	Reference string
	Seat      string
	Sale      *Sale
}

// ExitCode maps a reservation result status to the CLI exit code.
func (r Result) ExitCode() int {
	switch r.Status {
	case StatusConfirmed, StatusDryRun:
		return 0
	case StatusNoSeat:
		return 2
	case StatusAuth:
		return 3
	case StatusAlreadyBooked:
		return 4
	default:
		return 1
	}
}

type availableItem struct {
	Code        config.FlexString `json:"code"`
	Designation string            `json:"designation"`
}

// Reserver drives cp.pt's €0 Green Rail Pass checkout flow.
type Reserver struct {
	FE        cp.FEConfig
	Cfg       *config.Config
	CP        cp.Searcher
	Auth      *auth.Auth
	TK        *Ticketing
	Verbose   bool
	Stateless bool
	BaseDir   string

	account map[string]any
}

func NewReserver(fe cp.FEConfig, cfg *config.Config, searcher cp.Searcher, a *auth.Auth, verbose bool) *Reserver {
	if searcher == nil {
		searcher = cp.NewTravelClient(cfg.Language, &fe)
	}
	baseDir := cfg.BaseDir
	if baseDir == "" {
		baseDir = "."
	}
	if a == nil {
		sessionPath := filepath.Join(baseDir, "session.json")
		if cfg.Stateless {
			sessionPath = ""
		}
		a = auth.New(sessionPath)
		a.Load()
	}
	return &Reserver{
		FE:        fe,
		Cfg:       cfg,
		CP:        searcher,
		Auth:      a,
		TK:        NewTicketing(fe, a),
		Verbose:   verbose,
		Stateless: cfg.Stateless,
		BaseDir:   baseDir,
	}
}

func (r *Reserver) Account() (map[string]any, error) {
	if r.account == nil {
		claims, err := r.Auth.Claims()
		if err != nil {
			return nil, err
		}
		if claims == nil {
			claims = map[string]any{}
		}
		r.account = claims
	}
	return r.account, nil
}

func (r *Reserver) say(format string, args ...any) {
	if r.Verbose {
		fmt.Printf(format+"\n", args...)
	}
}

func (r *Reserver) findPassItem(saleID, clientID string) (*availableItem, error) {
	raw, err := r.TK.Call(http.MethodGet, fmt.Sprintf("/sale/%s/items/available", saleID), nil, clientID)
	if err != nil {
		return nil, err
	}
	var list []availableItem
	if err := json.Unmarshal(raw, &list); err != nil {
		var wrapper struct {
			Items []availableItem `json:"items"`
		}
		if err2 := json.Unmarshal(raw, &wrapper); err2 != nil {
			return nil, err
		}
		list = wrapper.Items
	}
	for i := range list {
		it := &list[i]
		code := string(it.Code)
		dsg := strings.ToLower(it.Designation)
		if PassCodes[code] {
			return it, nil
		}
		for _, hint := range PassHints {
			if strings.Contains(dsg, hint) {
				return it, nil
			}
		}
	}
	return nil, nil
}

func (r *Reserver) cancel(saleID, clientID string) string {
	if _, err := r.TK.Call(http.MethodDelete, fmt.Sprintf("/sale/%s", saleID), nil, clientID); err != nil {
		return fmt.Sprintf("could not cancel cart %s (%v); it expires on its own", saleID, err)
	}
	return "cart cancelled, seat released"
}

func strClaim(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// Reserve executes the website's €0 Green Rail Pass checkout sequence:
// cart → passengers → pass discount → client details → confirm.
func (r *Reserver) Reserve(trip cp.Trip, day time.Time, confirm bool) Result {
	dayStr := day.Format("2006-01-02")
	paxN := r.Cfg.Journey.Passengers
	if paxN <= 0 {
		paxN = 1
	}
	cls := r.Cfg.Journey.TravelClass
	if cls <= 0 {
		cls = 2
	}
	passenger := r.Cfg.Passenger
	card := strings.TrimSpace(string(r.Cfg.CPCard))

	// 1. Who are we.
	acct, err := r.Account()
	if err != nil {
		if auth.IsLoginError(err) {
			return Result{Status: StatusAuth, Message: err.Error()}
		}
		return Result{Status: StatusError, Message: fmt.Sprintf("could not read the CP account: %v", err)}
	}
	clientID := strClaim(acct, "email")
	if clientID == "" {
		clientID = strClaim(acct, "preferred_username")
	}

	// 2. Cart — this is where CP allocates the seat, or refuses.
	rawSale, err := r.TK.Call(http.MethodPost, "/sale", SaleBody(trip, dayStr, paxN, cls), clientID)
	if err != nil {
		if auth.IsLoginError(err) {
			return Result{Status: StatusAuth, Message: err.Error()}
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if apiErr.Code == http.StatusUnauthorized || apiErr.Code == http.StatusForbidden {
				r.account = nil
				return Result{Status: StatusAuth, Message: apiErr.Error()}
			}
			// CP answers a full train with HTTP 500 "There are not enough seats
			// available for the complete request" (WS:RES:116), seen 2026-11-15.
			if ReNoSeats.MatchString(apiErr.Body) || (apiErr.Code < 500 && apiErr.Code != http.StatusTooManyRequests) {
				msg := cp.APIMessage(apiErr.Body)
				if msg == "" {
					msg = apiErr.Error()
				}
				return Result{Status: StatusNoSeat, Message: msg}
			}
			return Result{Status: StatusError, Message: apiErr.Error()}
		}
		return Result{Status: StatusError, Message: fmt.Sprintf("POST /sale failed: %v", err)}
	}

	sale, err := parseSale(rawSale)
	if err != nil {
		return Result{Status: StatusError, Message: fmt.Sprintf("invalid /sale response: %v", err)}
	}
	saleID := string(sale.SaleID)
	if saleID == "" {
		msg := cp.APIMessage(string(rawSale))
		if msg == "" {
			msg = "no cart created"
		}
		return Result{Status: StatusNoSeat, Message: msg, Sale: sale}
	}
	if sale.ClientData != nil && sale.ClientData.ClientID != "" {
		clientID = sale.ClientData.ClientID
	}
	r.say("Cart %s created.", saleID)
	if r.Verbose {
		Summarise(sale)
	}

	bail := func(status, msg string) Result {
		return Result{
			Status:  status,
			Message: fmt.Sprintf("%s — %s", msg, r.cancel(saleID, clientID)),
			Sale:    sale,
		}
	}

	handleErr := func(err error) Result {
		if auth.IsLoginError(err) {
			return bail(StatusAuth, err.Error())
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if ReAlreadyBooked.MatchString(apiErr.Body) {
				return bail(StatusAlreadyBooked, cp.APIMessage(apiErr.Body))
			}
			return bail(StatusError, apiErr.Error())
		}
		return bail(StatusError, err.Error())
	}

	// 3. Traveller, like the site does before items.
	if passenger.Name != "" && passenger.IDNumber != "" {
		idType := passenger.IDType
		if idType == "" {
			idType = "CC"
		}
		idDsg := passenger.IDDesignation
		if idDsg == "" {
			idDsg = "Cartão de Cidadão"
		}
		paxList := make([]map[string]any, paxN)
		for i := 0; i < paxN; i++ {
			paxList[i] = map[string]any{
				"idtype": map[string]any{
					"code":        idType,
					"designation": idDsg,
				},
				"passengerID":   string(passenger.IDNumber),
				"passengerName": passenger.Name,
			}
		}
		if _, err := r.TK.Call(http.MethodPut, fmt.Sprintf("/sale/%s/passengers", saleID),
			map[string]any{"salePassengers": paxList}, clientID); err != nil {
			return handleErr(err)
		}
	}

	// 4. The pass.
	if amt, ok := cp.ParseAmount(sale.TotalAmount); !ok || amt != 0.0 {
		if card == "" {
			return bail(StatusNotFree, "no CP card number configured (`cp_card`)")
		}
		item, err := r.findPassItem(saleID, clientID)
		if err != nil {
			return handleErr(err)
		}
		if item == nil {
			return bail(StatusNotFree, fmt.Sprintf("CP did not offer the Green Rail Pass on this train (total %s)", sale.TotalAmount))
		}
		r.say("Applying Green Rail Pass (item %s) …", item.Code)
		reqItems := make([]map[string]any, paxN)
		for i := 0; i < paxN; i++ {
			reqItems[i] = map[string]any{
				"itemCode":     string(item.Code),
				"relatedTrain": nil,
				"ticketIndex":  i,
				"type":         "DISCOUNT",
				"inputData":    card,
			}
		}
		updatedRaw, err := r.TK.Call(http.MethodPut, fmt.Sprintf("/sale/%s/items", saleID),
			map[string]any{"requestedItems": reqItems}, clientID)
		if err != nil {
			return handleErr(err)
		}
		if len(bytes.TrimSpace(updatedRaw)) > 2 { // non-empty JSON object
			if updated, err := parseSale(updatedRaw); err == nil {
				sale = updated
			}
		}
		if r.Verbose {
			Summarise(sale)
		}
		if amt2, ok2 := cp.ParseAmount(sale.TotalAmount); !ok2 || amt2 != 0.0 {
			return bail(StatusNotFree, fmt.Sprintf("pass refused — total is still %s", sale.TotalAmount))
		}
	}

	seat := strings.Join(SeatsOf(sale), ", ")
	if seat == "" {
		cp.Log("warning: CP allocated no seat number on this cart")
	}
	if !confirm {
		seatLabel := seat
		if seatLabel == "" {
			seatLabel = "no seat number"
		}
		return bail(StatusDryRun, fmt.Sprintf("total €0, %s; not confirmed", seatLabel))
	}

	// 5. Buyer details, then confirm — the site's €0 checkout path.
	buyerEmail := strClaim(acct, "email")
	if buyerEmail == "" {
		buyerEmail = clientID
	}
	buyerName := passenger.Name
	if buyerName == "" {
		buyerName = strClaim(acct, "name")
	}
	if _, err := r.TK.Call(http.MethodPut, fmt.Sprintf("/sale/%s/client", saleID), map[string]any{
		"clientEmail":  buyerEmail,
		"clientID":     clientID,
		"clientMobile": string(passenger.Mobile),
		"clientName":   buyerName,
	}, clientID); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			cp.Log("setting buyer details failed (%v); confirming anyway", apiErr)
		} else {
			return handleErr(err)
		}
	}

	outRaw, err := r.TK.Call(http.MethodPut, fmt.Sprintf("/sale/%s/confirm", saleID), nil, clientID)
	if err != nil {
		return handleErr(err)
	}
	out, err := parseSale(outRaw)
	if err != nil {
		out = &Sale{Raw: outRaw}
	}

	if !r.Stateless && r.BaseDir != "" {
		_ = os.WriteFile(filepath.Join(r.BaseDir, "confirmed.json"), PrettyJSON(outRaw), 0o644)
	}

	ref := out.Reference
	if ref == "" {
		ref = sale.Reference
	}
	if seat == "" {
		seat = strings.Join(SeatsOf(out), ", ")
	}
	seatMsg := seat
	if seatMsg == "" {
		seatMsg = "seat"
	}
	return Result{
		Status:    StatusConfirmed,
		Message:   fmt.Sprintf("reserved %s (ref %s)", seatMsg, ref),
		Reference: ref,
		Seat:      seat,
		Sale:      out,
	}
}
