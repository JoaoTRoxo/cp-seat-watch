package cp

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

var quiet atomic.Bool

// SetQuiet suppresses routine Log output when true.
func SetQuiet(v bool) {
	quiet.Store(v)
}

// Log prints a timestamped line to stdout matching the watcher's log format.
func Log(format string, args ...any) {
	if quiet.Load() {
		return
	}
	msg := fmt.Sprintf(format, args...)
	fmt.Printf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), msg)
}

// latinFold maps composed Latin-1 Supplement and Latin Extended-A characters
// to their ASCII base letters so station names match regardless of accents.
var latinFold = map[rune]string{
	'À': "A", 'Á': "A", 'Â': "A", 'Ã': "A", 'Ä': "A", 'Å': "A", 'Æ': "AE",
	'Ç': "C", 'È': "E", 'É': "E", 'Ê': "E", 'Ë': "E",
	'Ì': "I", 'Í': "I", 'Î': "I", 'Ï': "I", 'Ð': "D", 'Ñ': "N",
	'Ò': "O", 'Ó': "O", 'Ô': "O", 'Õ': "O", 'Ö': "O", 'Ø': "O",
	'Ù': "U", 'Ú': "U", 'Û': "U", 'Ü': "U", 'Ý': "Y",
	'à': "a", 'á': "a", 'â': "a", 'ã': "a", 'ä': "a", 'å': "a", 'æ': "ae",
	'ç': "c", 'è': "e", 'é': "e", 'ê': "e", 'ë': "e",
	'ì': "i", 'í': "i", 'î': "i", 'ï': "i", 'ð': "d", 'ñ': "n",
	'ò': "o", 'ó': "o", 'ô': "o", 'õ': "o", 'ö': "o", 'ø': "o",
	'ù': "u", 'ú': "u", 'û': "u", 'ü': "u", 'ý': "y", 'ÿ': "y",
	'Ā': "A", 'ā': "a", 'Ă': "A", 'ă': "a", 'Ą': "A", 'ą': "a",
	'Ć': "C", 'ć': "c", 'Ĉ': "C", 'ĉ': "c", 'Ċ': "C", 'ċ': "c", 'Č': "C", 'č': "c",
	'Ď': "D", 'ď': "d", 'Đ': "D", 'đ': "d",
	'Ē': "E", 'ē': "e", 'Ĕ': "E", 'ĕ': "e", 'Ė': "E", 'ė': "e", 'Ę': "E", 'ę': "e", 'Ě': "E", 'ě': "e",
	'Ğ': "G", 'ğ': "g", 'Ģ': "G", 'ģ': "g",
	'Ī': "I", 'ī': "i", 'Ĭ': "I", 'ĭ': "i", 'Į': "I", 'į': "i", 'İ': "I", 'ı': "i",
	'Ĺ': "L", 'ĺ': "l", 'Ļ': "L", 'ļ': "l", 'Ľ': "L", 'ľ': "l", 'Ł': "L", 'ł': "l",
	'Ń': "N", 'ń': "n", 'Ņ': "N", 'ņ': "n", 'Ň': "N", 'ň': "n",
	'Ō': "O", 'ō': "o", 'Ŏ': "O", 'ŏ': "o", 'Ő': "O", 'ő': "o", 'Œ': "OE", 'œ': "oe",
	'Ŕ': "R", 'ŕ': "r", 'Ŗ': "R", 'ŗ': "r", 'Ř': "R", 'ř': "r",
	'Ś': "S", 'ś': "s", 'Ŝ': "S", 'ŝ': "s", 'Ş': "S", 'ş': "s", 'Š': "S", 'š': "s",
	'Ţ': "T", 'ţ': "t", 'Ť': "T", 'ť': "t",
	'Ū': "U", 'ū': "u", 'Ŭ': "U", 'ŭ': "u", 'Ů': "U", 'ů': "u", 'Ű': "U", 'ű': "u", 'Ų': "U", 'ų': "u",
	'Ź': "Z", 'ź': "z", 'Ż': "Z", 'ż': "z", 'Ž': "Z", 'ž': "z",
	'ß': "ss",
}

// StripAccents removes diacritical marks and folds composed Latin letters to ASCII.
func StripAccents(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if rep, ok := latinFold[r]; ok {
			b.WriteString(rep)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Norm lowercases, strips accents, collapses non-alphanumerics to single spaces, and trims.
func Norm(s string) string {
	stripped := strings.ToLower(StripAccents(s))
	var b strings.Builder
	b.Grow(len(stripped))
	inSpace := true
	for _, r := range stripped {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			inSpace = false
		} else if !inSpace {
			b.WriteByte(' ')
			inSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

// Minutes parses "HH:MM" (or "HH:MM:SS") into minutes since midnight.
func Minutes(hhmm string) int {
	parts := strings.Split(hhmm, ":")
	if len(parts) < 2 {
		return 0
	}
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	return h*60 + m
}

// InWindow reports whether hhmm falls inside [window[0], window[1]] inclusive,
// supporting windows that cross midnight.
func InWindow(hhmm string, window []string) bool {
	if len(window) < 2 {
		return true
	}
	lo, hi := Minutes(window[0]), Minutes(window[1])
	t := Minutes(hhmm)
	if lo <= hi {
		return lo <= t && t <= hi
	}
	return t >= lo || t <= hi
}

// DepartureDT combines a local calendar date and "HH:MM" into a local time.Time.
func DepartureDT(day time.Time, hhmm string) time.Time {
	parts := strings.Split(hhmm, ":")
	h, m := 0, 0
	if len(parts) >= 2 {
		h, _ = strconv.Atoi(parts[0])
		m, _ = strconv.Atoi(parts[1])
	}
	return time.Date(day.Year(), day.Month(), day.Day(), h, m, 0, 0, day.Location())
}

// ParseAmount parses European euro amounts like "€ 22,20" or "€ 0,00".
func ParseAmount(value string) (float64, bool) {
	if value == "" {
		return 0, false
	}
	r := strings.NewReplacer("€", "", "\u00a0", "", " ", "", ".", "", ",", ".")
	cleaned := strings.TrimSpace(r.Replace(value))
	v, err := strconv.ParseFloat(cleaned, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// Money formats euro cents as "€22.20" or "—" when nil.
func Money(cents *int) string {
	if cents == nil {
		return "—"
	}
	return fmt.Sprintf("€%.2f", float64(*cents)/100.0)
}

// BookingLink builds the cp.pt search result link straight to the train.
func BookingLink(origin, dest string, day time.Time, cls, pax int, index *int, lang string) string {
	q := url.Values{}
	q.Set("passageiros", strconv.Itoa(pax))
	q.Set("selectedClass", strconv.Itoa(cls))
	q.Set("startDate", day.Format("2006-01-02"))
	q.Set("departureStation", origin)
	q.Set("arrivalStation", dest)
	if index != nil {
		q.Set("detalheIdaIndex", strconv.Itoa(*index))
	}
	return fmt.Sprintf("https://www.cp.pt/%s/resultado-pesquisa?%s", lang, q.Encode())
}

// TruncateRunes returns at most max runes from s.
func TruncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max])
}

// TailRunes returns at most max trailing runes from s.
func TailRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[len(runes)-max:])
}

// APIMessage extracts the human-readable error text from a CP error response body.
func APIMessage(body string) string {
	var d any
	if err := json.Unmarshal([]byte(body), &d); err != nil {
		return TruncateRunes(strings.TrimSpace(body), 300)
	}
	m, ok := d.(map[string]any)
	if !ok {
		b, _ := json.Marshal(d)
		return TruncateRunes(string(b), 300)
	}
	var parts []string
	seen := make(map[string]struct{})
	add := func(s string) {
		if s == "" {
			return
		}
		if _, dup := seen[s]; dup {
			return
		}
		seen[s] = struct{}{}
		parts = append(parts, s)
	}
	for _, listKey := range []string{"messages", "errors"} {
		if rawList, ok := m[listKey].([]any); ok && len(rawList) > 0 {
			for _, item := range rawList {
				im, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if s, ok := im["description"].(string); ok && s != "" {
					add(s)
				} else if s, ok := im["message"].(string); ok && s != "" {
					add(s)
				} else {
					b, _ := json.Marshal(im)
					add(string(b))
				}
			}
			break
		}
	}
	for _, k := range []string{"description", "message", "error_description", "error"} {
		if v, exists := m[k]; exists && v != nil {
			s := fmt.Sprint(v)
			if s != "" {
				add(s)
			}
		}
	}
	if len(parts) > 0 {
		return TruncateRunes(strings.Join(parts, "; "), 300)
	}
	b, _ := json.Marshal(m)
	return TruncateRunes(string(b), 300)
}
