package telegramlogger

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	textMax     = 4096
	messageMax  = 1500
	sectionMax  = 1000
	placeholder = "[REDACTED]"
)

// Bot tokens are always masked, whatever the configured patterns.
var botToken = regexp.MustCompile(`(?:(?P<safe>api\.telegram\.org/(?:file/)?bot)|\b)\d{5,}:[A-Za-z0-9_-]{30,}`)

// Redactor masks secrets in attribute values and free text.
type Redactor struct {
	keys     []string
	patterns []*regexp.Regexp
}

// NewRedactor returns a Redactor for cfg's Redact and RedactValuePatterns.
func NewRedactor(cfg Config) *Redactor {
	r := &Redactor{patterns: []*regexp.Regexp{botToken}}
	for _, key := range cfg.Redact {
		if key != "" {
			r.keys = append(r.keys, strings.ToLower(key))
		}
	}
	for _, pattern := range cfg.RedactValuePatterns {
		// ponytail: invalid custom patterns are skipped, not fatal.
		if compiled, err := regexp.Compile(pattern); err == nil {
			r.patterns = append(r.patterns, compiled)
		}
	}
	return r
}

// Text masks matches of the value patterns, keeping a (?P<safe>..) group.
func (r *Redactor) Text(value string) string {
	for _, pattern := range r.patterns {
		safe := pattern.SubexpIndex("safe")
		value = pattern.ReplaceAllStringFunc(value, func(match string) string {
			kept := ""
			if safe > 0 {
				if groups := pattern.FindStringSubmatch(match); groups != nil {
					kept = groups[safe]
				}
			}
			return kept + placeholder
		})
	}
	return value
}

// Field masks a value by key fragment, else by value patterns.
func (r *Redactor) Field(key, value string) string {
	key = strings.ToLower(key)
	if slices.ContainsFunc(r.keys, func(needle string) bool { return strings.Contains(key, needle) }) {
		return placeholder
	}
	return r.Text(value)
}

func truncate(value string, max int) string {
	if utf8.RuneCountInString(value) <= max {
		return value
	}
	return string([]rune(value)[:max-1]) + "…"
}

// e escapes for Telegram's HTML parse mode.
func e(value string) string {
	return html.EscapeString(value)
}

func levelName(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "ERROR"
	case level >= slog.LevelWarn:
		return "WARN"
	case level >= slog.LevelInfo:
		return "INFO"
	}
	return "DEBUG"
}

func emoji(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "🔥"
	case level >= slog.LevelWarn:
		return "⚠️"
	case level >= slog.LevelInfo:
		return "💡"
	}
	return "🐛"
}

// Payload returns the sendMessage body for a record (repeats > 0 makes it a
// dedup summary).
func Payload(record Record, chat Chat, repeats int, cfg Config, redactor *Redactor) map[string]any {
	name := cfg.Name
	if name == "" {
		name = "Log"
	}
	title := fmt.Sprintf("%s %s · %s", emoji(record.Level), levelName(record.Level), name)

	var text string
	if repeats > 0 {
		text = fmt.Sprintf("🔁 <b>%s</b>\nRepeated <b>%d×</b> within the last %ds (grouped).",
			e(title), repeats+1, int(cfg.DedupWindow.Seconds()))
	} else {
		foot := "\n\n<i>" + time.Now().UTC().Format("2006-01-02 15:04:05 UTC") + "</i>"
		text = fmt.Sprintf("<b>%s</b>\n%s", e(title), e(truncate(redactor.Text(record.Message), messageMax)))
		if mention := strings.TrimSpace(cfg.Mentions[record.Level]); mention != "" {
			text = e(mention) + "\n" + text
		}

		location := "unknown"
		if record.File != "" {
			location = fmt.Sprintf("%s:%d", record.File, record.Line)
		}
		sections := []string{"<b>Location</b>\n<code>" + e(location) + "</code>"}
		if len(record.Fields) > 0 {
			context := map[string]string{}
			for _, field := range record.Fields {
				context[field.Key] = redactor.Field(field.Key, field.Value)
			}
			pretty, _ := json.MarshalIndent(context, "", "  ")
			sections = append(sections, `<b>Context</b>`+"\n"+`<pre><code class="language-json">`+
				e(truncate(string(pretty), sectionMax))+"</code></pre>")
		}
		// Add sections while the message stays under Telegram's 4096-char limit.
		for _, section := range sections {
			candidate := text + "\n\n" + section
			if utf8.RuneCountInString(candidate+foot) > textMax {
				break
			}
			text = candidate
		}
		text += foot
	}

	body := map[string]any{
		"chat_id":              chat.ID,
		"parse_mode":           "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
		"text":                 text,
	}
	if chat.ThreadID != 0 {
		body["message_thread_id"] = chat.ThreadID
	}
	if repeats > 0 || slices.Contains(cfg.Silent, record.Level) {
		body["disable_notification"] = true
	}
	return body
}

// deliver sends queued records and closes dedup windows every second.
func (s *shared) deliver() {
	redactor := NewRedactor(s.config)
	url := strings.TrimRight(s.config.APIURL, "/") + "/bot" + strings.TrimSpace(s.config.Token) + "/sendMessage"
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		var batch []outgoing
		select {
		case message := <-s.queue:
			batch = append(batch, message)
		case now := <-tick.C:
			for _, summary := range s.gate.Expired(now) {
				batch = append(batch, outgoing{record: summary.Record, repeats: summary.Repeats})
			}
		}
		for _, message := range batch {
			chat, ok := s.config.ChatFor(message.record.Level)
			if !ok {
				continue
			}
			body, err := json.Marshal(Payload(message.record, chat, message.repeats, s.config, redactor))
			if err == nil {
				post(url, body, redactor)
			}
		}
	}
}

var client = &http.Client{Timeout: 10 * time.Second}

// post sends with retries: 429 honours parameters.retry_after (or Retry-After),
// 5xx/network errors back off, other 4xx give up. It writes to stderr, never
// to slog, so delivery can't feed back into Telegram.
func post(url string, body []byte, redactor *Redactor) {
	for _, backoff := range []int{1, 5, 15, 0} {
		wait := backoff
		response, err := client.Post(url, "application/json", bytes.NewReader(body))
		if err == nil {
			raw, _ := io.ReadAll(response.Body)
			response.Body.Close()
			switch {
			case response.StatusCode < 300:
				return
			case response.StatusCode == http.StatusTooManyRequests:
				var answer struct {
					Parameters struct {
						RetryAfter float64 `json:"retry_after"`
					} `json:"parameters"`
				}
				seconds := 0.0
				if json.Unmarshal(raw, &answer) == nil && answer.Parameters.RetryAfter > 0 {
					seconds = answer.Parameters.RetryAfter
				} else if header, err := strconv.ParseFloat(response.Header.Get("Retry-After"), 64); err == nil {
					seconds = header
				}
				if seconds > 0 {
					wait = int(min(max(math.Ceil(seconds), 1), 60))
				}
			case response.StatusCode < 500:
				fmt.Fprintf(os.Stderr, "[telegram-logger] %s rejected the message: HTTP %d\n", redactor.Text(url), response.StatusCode)
				return
			}
		}
		if wait == 0 {
			break
		}
		time.Sleep(time.Duration(wait) * time.Second)
	}
	fmt.Fprintf(os.Stderr, "[telegram-logger] gave up sending to %s after retries\n", redactor.Text(url))
}
