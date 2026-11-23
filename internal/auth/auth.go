package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"cp-seat-watch/internal/cp"
)

const (
	DefaultIssuer      = "https://login.cp.pt/realms/cpclients"
	DefaultAuthURL     = DefaultIssuer + "/protocol/openid-connect/auth"
	DefaultTokenURL    = DefaultIssuer + "/protocol/openid-connect/token"
	DefaultUserinfoURL = DefaultIssuer + "/protocol/openid-connect/userinfo"
	DefaultClientID    = "websitecp"
	DefaultRedirectURI = "https://www.cp.pt/cmd/callback"
)

var (
	reLoginFormAction   = regexp.MustCompile(`<form id="kc-form-login"[^>]*action="([^"]+)"`)
	reFeedbackText      = regexp.MustCompile(`kc-feedback-text[^>]*>\s*([^<\n]+)`)
	reGenericFormAction = regexp.MustCompile(`<form[^>]*action="([^"]+)"`)
	reCodeInBody        = regexp.MustCompile(`[?&]code=([^&"']+)`)
)

// LoginError indicates missing, rejected, or expired CP authentication.
type LoginError struct {
	Msg string
}

func (e *LoginError) Error() string { return e.Msg }

// IsLoginError reports whether err is or wraps a *LoginError.
func IsLoginError(err error) bool {
	var le *LoginError
	return errors.As(err, &le)
}

// Tokens represents the OIDC token payload stored in session.json.
type Tokens struct {
	AccessToken      string `json:"access_token,omitempty"`
	ExpiresIn        int    `json:"expires_in,omitempty"`
	RefreshExpiresIn int    `json:"refresh_expires_in,omitempty"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	TokenType        string `json:"token_type,omitempty"`
	IDToken          string `json:"id_token,omitempty"`
	NotBeforePolicy  int    `json:"not-before-policy,omitempty"`
	SessionState     string `json:"session_state,omitempty"`
	Scope            string `json:"scope,omitempty"`
	ObtainedAt       int64  `json:"obtained_at,omitempty"`
}

// DefaultCredentialsPath returns ~/.config/cp-seat-watch/credentials.json
// (respecting XDG_CONFIG_HOME).
func DefaultCredentialsPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "cp-seat-watch", "credentials.json")
}

// SavedCredentials returns (user, password, true) from CP_USER/CP_PASS or the
// saved credentials file, if present.
func SavedCredentials(credPath string) (string, string, bool) {
	if u, p := os.Getenv("CP_USER"), os.Getenv("CP_PASS"); u != "" && p != "" {
		return u, p, true
	}
	if credPath == "" {
		credPath = DefaultCredentialsPath()
	}
	raw, err := os.ReadFile(credPath)
	if err != nil {
		return "", "", false
	}
	var d struct {
		User     string `json:"user"`
		Password string `json:"password"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", "", false
	}
	if d.User != "" && d.Password != "" {
		return d.User, d.Password, true
	}
	return "", "", false
}

// SaveCredentials writes plain-text credentials to credPath with mode 0600
// inside a mode 0700 directory.
func SaveCredentials(credPath, user, password string) error {
	if credPath == "" {
		credPath = DefaultCredentialsPath()
	}
	dir := filepath.Dir(credPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)
	b, err := json.Marshal(map[string]string{"user": user, "password": password})
	if err != nil {
		return err
	}
	f, err := os.OpenFile(credPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(credPath, 0o600)
}

// Auth manages Keycloak OIDC tokens persisted in session.json (mode 0600).
type Auth struct {
	Path            string
	CredentialsPath string
	AuthURL         string
	TokenURL        string
	UserinfoURL     string
	ClientID        string
	RedirectURI     string

	Tokens Tokens
	mtime  time.Time
	client *http.Client

	// LoginFunc may be overridden in tests to stub the browser-style login flow.
	LoginFunc func(username, password string) (Tokens, error)
}

// New creates an Auth backed by sessionPath (or purely in-memory when
// sessionPath is empty) using the production CP endpoints.
func New(sessionPath string) *Auth {
	return &Auth{
		Path:            sessionPath,
		CredentialsPath: DefaultCredentialsPath(),
		AuthURL:         DefaultAuthURL,
		TokenURL:        DefaultTokenURL,
		UserinfoURL:     DefaultUserinfoURL,
		ClientID:        DefaultClientID,
		RedirectURI:     DefaultRedirectURI,
		client: &http.Client{
			Timeout:   30 * time.Second,
			Transport: cp.NewCompactTransport(),
		},
	}
}

func (a *Auth) Load() bool {
	if a.Path == "" {
		return a.Tokens.RefreshToken != ""
	}
	raw, err := os.ReadFile(a.Path)
	if err != nil {
		return false
	}
	var t Tokens
	if err := json.Unmarshal(raw, &t); err != nil {
		return false
	}
	a.Tokens = t
	if st, err := os.Stat(a.Path); err == nil {
		a.mtime = st.ModTime()
	}
	return a.Tokens.RefreshToken != ""
}

func (a *Auth) reloadIfChanged() {
	if a.Path == "" {
		return
	}
	st, err := os.Stat(a.Path)
	if err != nil {
		return
	}
	if !st.ModTime().Equal(a.mtime) {
		a.Load()
	}
}

func tmpPathFor(p string) string {
	ext := filepath.Ext(p)
	if ext != "" {
		return strings.TrimSuffix(p, ext) + ".tmp"
	}
	return p + ".tmp"
}

func (a *Auth) Save() error {
	if a.Path == "" {
		return nil // stateless / in-memory mode
	}
	b, err := json.MarshalIndent(a.Tokens, "", "  ")
	if err != nil {
		return err
	}
	tmp := tmpPathFor(a.Path)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	if err := os.Rename(tmp, a.Path); err != nil {
		return err
	}
	if st, err := os.Stat(a.Path); err == nil {
		a.mtime = st.ModTime()
	}
	return nil
}

func randomB64URL(n int) (string, error) {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (a *Auth) newBrowserClient(stopOnCallback bool) (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Jar:     jar,
		Timeout: 30 * time.Second,
	}
	if stopOnCallback {
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			// Preserve browser-like headers across redirects.
			req.Header.Set("User-Agent", cp.UA)
			req.Header.Set("Accept-Language", "en-GB,en;q=0.9")
			u := req.URL.String()
			if (a.RedirectURI != "" && strings.HasPrefix(u, a.RedirectURI)) || req.URL.Query().Get("code") != "" {
				return http.ErrUseLastResponse
			}
			return nil
		}
	}
	return client, nil
}

func doBrowserReq(client *http.Client, method, targetURL string, form url.Values) (*http.Response, string, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, targetURL, body)
	if err != nil {
		return nil, "", err
	}
	req.Header.Set("User-Agent", cp.UA)
	req.Header.Set("Accept-Language", "en-GB,en;q=0.9")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp, "", err
	}
	return resp, string(raw), nil
}

// Login performs Keycloak's authorization-code + PKCE flow and saves session.json.
func (a *Auth) Login(username, password string) (Tokens, error) {
	if a.LoginFunc != nil {
		return a.LoginFunc(username, password)
	}
	return a.loginImpl(username, password)
}

func (a *Auth) loginImpl(username, password string) (Tokens, error) {
	verifier, err := randomB64URL(64)
	if err != nil {
		return Tokens{}, err
	}
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])
	state, err := randomB64URL(16)
	if err != nil {
		return Tokens{}, err
	}

	params := url.Values{
		"client_id":             {a.ClientID},
		"redirect_uri":          {a.RedirectURI},
		"response_type":         {"code"},
		"scope":                 {"openid profile email"},
		"state":                 {state},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}

	client, err := a.newBrowserClient(true)
	if err != nil {
		return Tokens{}, err
	}

	_, page, err := doBrowserReq(client, http.MethodGet, a.AuthURL+"?"+params.Encode(), nil)
	if err != nil {
		return Tokens{}, &LoginError{Msg: fmt.Sprintf("could not load login page: %v", err)}
	}

	m := reLoginFormAction.FindStringSubmatch(page)
	if m == nil {
		if !strings.Contains(page, "kc-form-login") {
			return Tokens{}, &LoginError{Msg: "unexpected login page (no form) — layout changed?"}
		}
		return Tokens{}, &LoginError{Msg: "could not find the login form action"}
	}
	action := strings.ReplaceAll(m[1], "&amp;", "&")

	form := url.Values{
		"username":     {username},
		"password":     {password},
		"credentialId": {""},
	}
	resp, page, err := doBrowserReq(client, http.MethodPost, action, form)
	if err != nil {
		return Tokens{}, &LoginError{Msg: fmt.Sprintf("login submit failed: %v", err)}
	}

	if strings.Contains(page, "kc-form-login") {
		if em := reFeedbackText.FindStringSubmatch(page); em != nil {
			return Tokens{}, &LoginError{Msg: strings.TrimSpace(em[1])}
		}
		return Tokens{}, &LoginError{Msg: "login rejected"}
	}

	// Optional consent screen.
	if strings.Contains(page, "kc-consent") || strings.Contains(page, "kc-form-consent") {
		if cm := reGenericFormAction.FindStringSubmatch(page); cm != nil {
			cAction := strings.ReplaceAll(cm[1], "&amp;", "&")
			resp, page, err = doBrowserReq(client, http.MethodPost, cAction, url.Values{"accept": {"Yes"}})
			if err != nil {
				return Tokens{}, &LoginError{Msg: fmt.Sprintf("consent submit failed: %v", err)}
			}
		}
	}

	code := extractAuthCode(resp, page)
	if code == "" {
		final := ""
		if loc := resp.Header.Get("Location"); loc != "" {
			final = loc
		} else if resp.Request != nil && resp.Request.URL != nil {
			final = resp.Request.URL.String()
		}
		return Tokens{}, &LoginError{Msg: fmt.Sprintf("no authorization code in redirect: %s", cp.TruncateRunes(final, 120))}
	}

	tokenForm := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {a.ClientID},
		"code":          {code},
		"redirect_uri":  {a.RedirectURI},
		"code_verifier": {verifier},
	}
	tResp, tBody, err := doBrowserReq(client, http.MethodPost, a.TokenURL, tokenForm)
	if err != nil {
		return Tokens{}, &LoginError{Msg: fmt.Sprintf("token exchange failed: %v", err)}
	}
	if tResp.StatusCode < 200 || tResp.StatusCode >= 300 {
		return Tokens{}, &LoginError{Msg: fmt.Sprintf("token exchange refused (%d): %s", tResp.StatusCode, cp.APIMessage(tBody))}
	}
	var t Tokens
	if err := json.Unmarshal([]byte(tBody), &t); err != nil {
		return Tokens{}, &LoginError{Msg: fmt.Sprintf("invalid token response: %v", err)}
	}
	t.ObtainedAt = time.Now().Unix()
	a.Tokens = t
	if err := a.Save(); err != nil {
		return Tokens{}, err
	}
	return t, nil
}

func extractAuthCode(resp *http.Response, page string) string {
	if loc := resp.Header.Get("Location"); loc != "" {
		if u, err := url.Parse(loc); err == nil {
			if c := u.Query().Get("code"); c != "" {
				return c
			}
		}
	}
	if resp.Request != nil && resp.Request.URL != nil {
		if c := resp.Request.URL.Query().Get("code"); c != "" {
			return c
		}
	}
	if m := reCodeInBody.FindStringSubmatch(page); m != nil {
		if unescaped, err := url.QueryUnescape(m[1]); err == nil {
			return unescaped
		}
		return m[1]
	}
	return ""
}

// Relogin signs in again from CP_USER/CP_PASS or the --remember file.
func (a *Auth) Relogin() bool {
	user, pw, ok := SavedCredentials(a.CredentialsPath)
	if !ok {
		return false
	}
	if _, err := a.Login(user, pw); err != nil {
		cp.Log("re-login with the saved credentials failed: %v", err)
		return false
	}
	cp.Log("session ended; logged in again with the saved credentials")
	return true
}

func (a *Auth) apiClient() *http.Client {
	if a.client == nil {
		a.client = &http.Client{
			Timeout:   30 * time.Second,
			Transport: cp.NewCompactTransport(),
		}
	}
	return a.client
}

// Refresh exchanges the refresh_token for a new access_token.
func (a *Auth) Refresh() bool {
	if a.Tokens.RefreshToken == "" {
		return false
	}
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {a.ClientID},
		"refresh_token": {a.Tokens.RefreshToken},
	}
	resp, body, err := doBrowserReq(a.apiClient(), http.MethodPost, a.TokenURL, form)
	if err != nil {
		cp.Log("token refresh failed: %v", err)
		return false
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		cp.Log("token refresh refused (%d): %s", resp.StatusCode, cp.APIMessage(body))
		return false
	}
	var t Tokens
	if err := json.Unmarshal([]byte(body), &t); err != nil {
		cp.Log("token refresh failed: %v", err)
		return false
	}
	t.ObtainedAt = time.Now().Unix()
	if t.RefreshToken == "" {
		t.RefreshToken = a.Tokens.RefreshToken
	}
	a.Tokens = t
	if err := a.Save(); err != nil {
		cp.Log("failed saving refreshed session: %v", err)
	}
	return true
}

func (a *Auth) age() int64 {
	return time.Now().Unix() - a.Tokens.ObtainedAt
}

// AccessToken returns a valid access token, refreshing or re-logging in if needed.
func (a *Auth) AccessToken() (string, error) {
	a.reloadIfChanged()
	if a.Tokens.AccessToken == "" {
		if !a.Relogin() {
			return "", &LoginError{Msg: "not logged in — run `cp-seat-watch login`"}
		}
	}
	expiresIn := int64(a.Tokens.ExpiresIn)
	if expiresIn == 0 {
		expiresIn = 300
	}
	if a.age() > expiresIn-30 {
		if !a.Refresh() && !a.Relogin() {
			return "", &LoginError{Msg: "session expired — run `cp-seat-watch login`"}
		}
	}
	return a.Tokens.AccessToken, nil
}

// Keepalive refreshes before Keycloak's idle timeout, and logs in again (if
// credentials are saved) once CP's 30-minute session cap ends it.
func (a *Auth) Keepalive() bool {
	a.reloadIfChanged()
	if a.Tokens.RefreshToken == "" {
		return false
	}
	idle := int64(a.Tokens.RefreshExpiresIn)
	if idle == 0 {
		return true // offline token
	}
	age := a.age()
	if float64(age) < float64(idle)/2.0 {
		return true
	}
	if age >= idle-30 {
		return a.Relogin()
	}
	return a.Refresh()
}

// Claims fetches the OIDC userinfo claims for the active session.
func (a *Auth) Claims() (map[string]any, error) {
	tok, err := a.AccessToken()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, a.UserinfoURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("User-Agent", cp.UA)
	req.Header.Set("Accept-Language", "en-GB,en;q=0.9")

	resp, err := a.apiClient().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, &LoginError{Msg: fmt.Sprintf("CP rejected the session (%d)", resp.StatusCode)}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("userinfo HTTP %d: %s", resp.StatusCode, cp.APIMessage(string(raw)))
	}
	var claims map[string]any
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, err
	}
	return claims, nil
}
