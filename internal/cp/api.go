package cp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const UA = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0 Safari/537.36"

// GreenWindow is CP's 24-hour reservation rule for Green Rail Pass tickets.
const GreenWindow = 24 * time.Hour

// FEConfig holds the public API endpoints and keys shipped by cp.pt/fe-config.json.
type FEConfig struct {
	TravelAPIURL    string `json:"travelApiUrl"`
	TravelAPIKey    string `json:"travelApiKey"`
	TicketingAPIURL string `json:"ticketingApiUrl"`
	TicketingAPIKey string `json:"ticketingApiKey"`
	XCCK            string `json:"xcck"`
	XCCS            string `json:"xccs"`
}

// FallbackAPI returns cp.pt's default API base URLs. Public browser API keys
// are fetched at runtime from https://www.cp.pt/fe-config.json rather than
// embedded in the source code.
func FallbackAPI() FEConfig {
	return FEConfig{
		TravelAPIURL:    "https://api-gateway.cp.pt/cp/services/travel-api",
		TicketingAPIURL: "https://api-gateway.cp.pt/cp/services/ticketing-api",
	}
}

// FetchFEConfig reads https://www.cp.pt/fe-config.json and merges onto FallbackAPI.
func FetchFEConfig() FEConfig {
	cfg := FallbackAPI()
	client := &http.Client{Timeout: 20 * time.Second}
	req, err := http.NewRequest(http.MethodGet, "https://www.cp.pt/fe-config.json", nil)
	if err != nil {
		return cfg
	}
	req.Header.Set("User-Agent", UA)
	resp, err := client.Do(req)
	if err != nil {
		Log("could not fetch API config from cp.pt/fe-config.json (%v)", err)
		return cfg
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		Log("could not fetch API config from cp.pt/fe-config.json (HTTP %d)", resp.StatusCode)
		return cfg
	}
	var live FEConfig
	if err := json.NewDecoder(resp.Body).Decode(&live); err != nil {
		Log("could not parse API config from cp.pt/fe-config.json (%v)", err)
		return cfg
	}
	if live.TravelAPIURL != "" {
		cfg.TravelAPIURL = live.TravelAPIURL
	}
	if live.TravelAPIKey != "" {
		cfg.TravelAPIKey = live.TravelAPIKey
	}
	if live.TicketingAPIURL != "" {
		cfg.TicketingAPIURL = live.TicketingAPIURL
	}
	if live.TicketingAPIKey != "" {
		cfg.TicketingAPIKey = live.TicketingAPIKey
	}
	if live.XCCK != "" {
		cfg.XCCK = live.XCCK
	}
	if live.XCCS != "" {
		cfg.XCCS = live.XCCS
	}
	return cfg
}

type Station struct {
	Code        string `json:"code"`
	Designation string `json:"designation"`
}

type ServiceCode struct {
	Code        string `json:"code"`
	Designation string `json:"designation"`
}

type TravelSection struct {
	TrainNumber      json.RawMessage `json:"trainNumber"`
	DepartureStation Station         `json:"departureStation"`
	ArrivalStation   Station         `json:"arrivalStation"`
	ServiceCode      ServiceCode     `json:"serviceCode"`
}

type BasePrice struct {
	TravelClass int `json:"travelClass"`
	PriceType   int `json:"priceType"`
	CentsValue  int `json:"centsValue"`
}

type Trip struct {
	DepartureTime  string          `json:"departureTime"`
	ArrivalTime    string          `json:"arrivalTime"`
	Services       string          `json:"services"`
	SaleableOnline bool            `json:"saleableOnline"`
	TravelSections []TravelSection `json:"travelSections"`
	BasePrices     []BasePrice     `json:"basePrices"`
}

// TrainNumber returns the first section's train number as a string, or "?".
func TrainNumber(t Trip) string {
	if len(t.TravelSections) == 0 || len(t.TravelSections[0].TrainNumber) == 0 {
		return "?"
	}
	raw := strings.TrimSpace(string(t.TravelSections[0].TrainNumber))
	if raw == "" || raw == "null" {
		return "?"
	}
	var s string
	if err := json.Unmarshal(t.TravelSections[0].TrainNumber, &s); err == nil {
		if s == "" {
			return "?"
		}
		return s
	}
	return raw
}

// ServiceOf returns the service code (e.g. "IC", "AP") for the trip.
func ServiceOf(t Trip) string {
	if t.Services != "" {
		return t.Services
	}
	if len(t.TravelSections) > 0 && t.TravelSections[0].ServiceCode.Code != "" {
		return t.TravelSections[0].ServiceCode.Code
	}
	return "?"
}

// PriceOf returns (regular, cheapest promo) in euro cents for the given class.
func PriceOf(t Trip, cls int) (*int, *int) {
	var reg, promo *int
	for _, p := range t.BasePrices {
		if p.TravelClass != cls {
			continue
		}
		v := p.CentsValue
		if p.PriceType == 1 || p.PriceType == 100 {
			if reg == nil || v < *reg {
				cp := v
				reg = &cp
			}
		} else {
			if promo == nil || v < *promo {
				cp := v
				promo = &cp
			}
		}
	}
	return reg, promo
}

// Available reports whether the public search marks the trip as bookable in cls.
func Available(t Trip, cls int) bool {
	if !t.SaleableOnline {
		return false
	}
	reg, promo := PriceOf(t, cls)
	return reg != nil || promo != nil
}

// Searcher is the interface used by Watcher and Reserver to query public CP data.
type Searcher interface {
	FE() FEConfig
	Stations() ([]Station, error)
	StationCode(name string) (string, error)
	Search(origin, destination string, day time.Time, cls, pax int) ([]Trip, error)
}

// TravelClient talks to cp.pt's public travel-api (no login required).
type TravelClient struct {
	Lang      string
	Config    FEConfig
	BaseURL   string
	Client    *http.Client
	autoFetch bool
	mu        sync.Mutex
	stations  []Station
}

// NewCompactTransport returns a low-footprint HTTP transport suited for a
// single-threaded polling daemon (small idle connection pool).
func NewCompactTransport() *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
}

func NewTravelClient(lang string, fe *FEConfig) *TravelClient {
	if lang == "" {
		lang = "en"
	}
	var f FEConfig
	autoFetch := false
	if fe != nil {
		f = *fe
	} else {
		f = FetchFEConfig()
		autoFetch = true
	}
	return &TravelClient{
		Lang:      strings.ToUpper(lang),
		Config:    f,
		BaseURL:   strings.TrimRight(f.TravelAPIURL, "/"),
		autoFetch: autoFetch,
		Client: &http.Client{
			Timeout:   40 * time.Second,
			Transport: NewCompactTransport(),
		},
	}
}

// ClearStationsCache releases the cached station list so it can be garbage
// collected once origin and destination codes are resolved.
func (c *TravelClient) ClearStationsCache() {
	c.stations = nil
}

func (c *TravelClient) ensureConfig() (FEConfig, string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.autoFetch && c.Config.TravelAPIKey == "" {
		c.Config = FetchFEConfig()
		if c.Config.TravelAPIURL != "" {
			c.BaseURL = strings.TrimRight(c.Config.TravelAPIURL, "/")
		}
	}
	return c.Config, c.BaseURL
}

func (c *TravelClient) FE() FEConfig {
	cfg, _ := c.ensureConfig()
	return cfg
}

func (c *TravelClient) doJSON(method, path string, payload any, out any, timeout time.Duration) error {
	cfg, baseURL := c.ensureConfig()
	url := baseURL + path
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", cfg.TravelAPIKey)
	req.Header.Set("x-cp-connect-id", cfg.XCCK)
	req.Header.Set("x-cp-connect-secret", cfg.XCCS)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", UA)
	req.Header.Set("Referer", "https://www.cp.pt/")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	cli := c.Client
	if cli == nil {
		cli = &http.Client{Timeout: timeout}
	} else if timeout > 0 && cli.Timeout != timeout {
		clone := *cli
		clone.Timeout = timeout
		cli = &clone
	}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, APIMessage(string(raw)))
	}
	if len(raw) == 0 || out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

func (c *TravelClient) Stations() ([]Station, error) {
	if c.stations != nil {
		return c.stations, nil
	}
	var list []Station
	if err := c.doJSON(http.MethodGet, "/stations", nil, &list, 30*time.Second); err != nil {
		return nil, err
	}
	c.stations = list
	return c.stations, nil
}

func (c *TravelClient) StationCode(name string) (string, error) {
	list, err := c.Stations()
	if err != nil {
		return "", err
	}
	target := Norm(name)
	for _, s := range list {
		if Norm(s.Designation) == target {
			return s.Code, nil
		}
	}
	var partial []Station
	for _, s := range list {
		if strings.Contains(Norm(s.Designation), target) {
			partial = append(partial, s)
		}
	}
	if len(partial) == 1 {
		return partial[0].Code, nil
	}
	if len(partial) == 0 {
		return "", fmt.Errorf("station not found: %q (try `cp-seat-watch stations %s`)", name, name)
	}
	limit := len(partial)
	if limit > 10 {
		limit = 10
	}
	opts := make([]string, limit)
	for i := 0; i < limit; i++ {
		opts[i] = fmt.Sprintf("%s (%s)", partial[i].Designation, partial[i].Code)
	}
	return "", fmt.Errorf("ambiguous station %q: %s", name, strings.Join(opts, ", "))
}

type journeyRequest struct {
	ArrivalStationCode   string              `json:"arrivalStationCode"`
	Classes              []int               `json:"classes"`
	ConfigID             int                 `json:"configID"`
	DepartureStationCode string              `json:"departureStationCode"`
	Lang                 string              `json:"lang"`
	Quantities           []quantitySpec      `json:"quantities"`
	ReturnDate           any                 `json:"returnDate"`
	ReturnTimeLimit      timeLimitSpec       `json:"returnTimeLimit"`
	SaleableOnly         bool                `json:"saleableOnly"`
	SearchType           int                 `json:"searchType"`
	Services             []string            `json:"services"`
	TimeLimit            timeLimitSpec       `json:"timeLimit"`
	TravelDate           string              `json:"travelDate"`
	Username             string              `json:"username"`
}

type quantitySpec struct {
	Quantity int `json:"quantity"`
	Type     int `json:"type"`
}

type timeLimitSpec struct {
	EndTime   string `json:"endTime"`
	LimitType int    `json:"limitType"`
	StartTime string `json:"startTime"`
}

type journeyResponse struct {
	OutwardTrip []Trip `json:"outwardTrip"`
}

func (c *TravelClient) Search(origin, destination string, day time.Time, cls, pax int) ([]Trip, error) {
	now := time.Now()
	isToday := day.Year() == now.Year() && day.Month() == now.Month() && day.Day() == now.Day()
	start := "00:00"
	limitType := 0
	if isToday {
		start = now.Format("15:04")
		limitType = 2
	}
	body := journeyRequest{
		ArrivalStationCode:   destination,
		Classes:              []int{cls},
		ConfigID:             200,
		DepartureStationCode: origin,
		Lang:                 c.Lang,
		Quantities:           []quantitySpec{{Quantity: pax, Type: 1}}, // 1 = adult
		ReturnDate:           nil,
		ReturnTimeLimit:      timeLimitSpec{EndTime: "23:59", LimitType: 0, StartTime: "00:00"},
		SaleableOnly:         false,
		SearchType:           3,
		Services:             []string{},
		TimeLimit:            timeLimitSpec{EndTime: "23:59", LimitType: limitType, StartTime: start},
		TravelDate:           day.Format("2006-01-02"),
		Username:             "sivNetticket",
	}
	var res journeyResponse
	if err := c.doJSON(http.MethodPost, "/journeys", body, &res, 40*time.Second); err != nil {
		return nil, err
	}
	return res.OutwardTrip, nil
}
