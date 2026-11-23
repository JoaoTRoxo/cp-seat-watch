package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"cp-seat-watch/internal/cp"
)

const DefaultBaseURL = "https://api.telegram.org"

var (
	reAnchor   = regexp.MustCompile(`<a href="([^"]+)">([^<]*)</a>`)
	reTag      = regexp.MustCompile(`<[^>]+>`)
	httpClient = &http.Client{
		Timeout:   20 * time.Second,
		Transport: cp.NewCompactTransport(),
	}
)

// InlineButton represents a Telegram inline keyboard button.
type InlineButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
	URL          string `json:"url,omitempty"`
}

// InlineKeyboardMarkup represents a Telegram inline keyboard.
type InlineKeyboardMarkup struct {
	InlineKeyboard [][]InlineButton `json:"inline_keyboard"`
}

// BotCommand registers a slash command in Telegram's command menu.
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

type Chat struct {
	ID int64 `json:"id"`
}

type Message struct {
	MessageID int    `json:"message_id"`
	Chat      Chat   `json:"chat"`
	Text      string `json:"text"`
}

type CallbackQuery struct {
	ID      string   `json:"id"`
	Data    string   `json:"data"`
	Message *Message `json:"message"`
}

type Update struct {
	UpdateID      int64          `json:"update_id"`
	Message       *Message       `json:"message"`
	CallbackQuery *CallbackQuery `json:"callback_query"`
}

// APIError is returned on Telegram HTTP or API-level failures without exposing
// the request URL (which embeds the bot token).
type APIError struct {
	Method      string
	Code        int
	Description string
}

func (e *APIError) Error() string {
	if e.Description != "" {
		return fmt.Sprintf("telegram %s (%d): %s", e.Method, e.Code, e.Description)
	}
	return fmt.Sprintf("telegram %s: HTTP %d", e.Method, e.Code)
}

// Client talks to the Telegram Bot API using a compact HTTP transport.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func NewClient(baseURL, token string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Token:   token,
		HTTP: &http.Client{
			Transport: cp.NewCompactTransport(),
		},
	}
}

func (c *Client) Call(ctx context.Context, method string, params map[string]any, timeout time.Duration, out any) error {
	if c.Token == "" {
		return fmt.Errorf("telegram bot token not configured")
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	b, err := json.Marshal(params)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	endpoint := fmt.Sprintf("%s/bot%s/%s", c.BaseURL, c.Token, method)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(b))
	if err != nil {
		return fmt.Errorf("telegram %s request failed", method)
	}
	req.Header.Set("Content-Type", "application/json")

	cli := c.HTTP
	if cli == nil {
		cli = httpClient
	}
	resp, err := cli.Do(req)
	if err != nil {
		// Never leak the endpoint URL (which contains the bot token).
		return fmt.Errorf("telegram %s network error: %s", method, redactToken(err.Error(), c.Token))
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("telegram %s read error: %v", method, err)
	}
	var env struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		Description string          `json:"description"`
	}
	_ = json.Unmarshal(raw, &env)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || !env.OK {
		desc := env.Description
		if desc == "" {
			desc = cp.TruncateRunes(string(raw), 200)
		}
		return &APIError{Method: method, Code: resp.StatusCode, Description: desc}
	}
	if out != nil && len(env.Result) > 0 {
		return json.Unmarshal(env.Result, out)
	}
	return nil
}

func redactToken(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "<redacted>")
}

func (c *Client) SendMessage(ctx context.Context, chatID, text string, silent bool, markup *InlineKeyboardMarkup) (int, error) {
	params := map[string]any{
		"chat_id":                  chatID,
		"text":                     cp.TruncateRunes(text, 4096),
		"parse_mode":               "HTML",
		"disable_notification":     silent,
		"disable_web_page_preview": true,
	}
	if markup != nil {
		params["reply_markup"] = markup
	}
	var msg Message
	if err := c.Call(ctx, "sendMessage", params, 30*time.Second, &msg); err != nil {
		return 0, err
	}
	return msg.MessageID, nil
}

func (c *Client) EditMessage(ctx context.Context, chatID string, messageID int, text string, markup *InlineKeyboardMarkup) error {
	params := map[string]any{
		"chat_id":                  chatID,
		"message_id":               messageID,
		"text":                     cp.TruncateRunes(text, 4096),
		"parse_mode":               "HTML",
		"disable_web_page_preview": true,
	}
	if markup != nil {
		params["reply_markup"] = markup
	} else {
		params["reply_markup"] = InlineKeyboardMarkup{InlineKeyboard: [][]InlineButton{}}
	}
	err := c.Call(ctx, "editMessageText", params, 30*time.Second, nil)
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "message is not modified") {
		return nil
	}
	return err
}

func (c *Client) AnswerCallback(ctx context.Context, callbackID, text string, alert bool) error {
	params := map[string]any{
		"callback_query_id": callbackID,
		"text":              cp.TruncateRunes(text, 200),
		"show_alert":        alert,
	}
	return c.Call(ctx, "answerCallbackQuery", params, 20*time.Second, nil)
}

func (c *Client) GetUpdates(ctx context.Context, offset int64, timeoutSec int) ([]Update, error) {
	if timeoutSec < 0 {
		timeoutSec = 0
	}
	if timeoutSec > 50 {
		timeoutSec = 50
	}
	params := map[string]any{
		"offset":          offset,
		"timeout":         timeoutSec,
		"allowed_updates": []string{"message", "callback_query"},
	}
	var updates []Update
	err := c.Call(ctx, "getUpdates", params, time.Duration(timeoutSec+15)*time.Second, &updates)
	return updates, err
}

func (c *Client) SetMyCommands(ctx context.Context, cmds []BotCommand) error {
	return c.Call(ctx, "setMyCommands", map[string]any{"commands": cmds}, 20*time.Second, nil)
}

// Send posts an HTML-formatted message via the Telegram Bot API.
func Send(token, chatID, text string, silent bool) bool {
	if token == "" || chatID == "" {
		return false
	}
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/sendMessage", token)
	payload := map[string]any{
		"chat_id":                  chatID,
		"text":                     text,
		"parse_mode":               "HTML",
		"disable_notification":     silent,
		"disable_web_page_preview": true,
	}
	b, err := json.Marshal(payload)
	if err != nil {
		cp.Log("telegram error: %v", err)
		return false
	}
	resp, err := httpClient.Post(endpoint, "application/json", bytes.NewReader(b))
	if err != nil {
		cp.Log("telegram error: %s", redactToken(err.Error(), token))
		return false
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		cp.Log("telegram error %d: %s", resp.StatusCode, cp.TruncateRunes(string(raw), 200))
		return false
	}
	var res struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		cp.Log("telegram error: %v", err)
		return false
	}
	return res.OK
}

// StripHTML converts Telegram HTML notifications into readable plain text.
func StripHTML(s string) string {
	plain := reAnchor.ReplaceAllString(s, "$2 $1")
	plain = reTag.ReplaceAllString(plain, "")
	return html.UnescapeString(plain)
}
