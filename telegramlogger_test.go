package telegramlogger_test

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	telegramlogger "github.com/jeffersongoncalves/laravel-go-telegram-logger"
)

const token = "123456:ABCDEFGHIJKLMNOPQRSTUVWXYZabcdef0123"

func record(message string, line int) telegramlogger.Record {
	return telegramlogger.Record{Level: slog.LevelError, File: "billing.go", Line: line, Message: message}
}

func TestGateDeduplicatesAndRateLimits(t *testing.T) {
	gate := telegramlogger.NewGate(telegramlogger.DefaultConfig())
	now := time.Now()
	r := record("boom", 1)
	if !gate.Allow(1, r, now) || gate.Allow(1, r, now.Add(time.Minute)) {
		t.Fatal("only the first occurrence in the 5-minute window passes")
	}
	closed := gate.Expired(now.Add(5 * time.Minute))
	if len(closed) != 1 || closed[0].Repeats != 1 {
		t.Fatalf("closed = %+v", closed)
	}

	cfg := telegramlogger.DefaultConfig()
	cfg.DedupWindow = 0
	limited := telegramlogger.NewGate(cfg)
	if !limited.Allow(1, r, now) || limited.Allow(1, r, now) || !limited.Allow(1, r, now.Add(time.Minute)) {
		t.Error("one message per group per minute by default")
	}
}

func TestRedaction(t *testing.T) {
	r := telegramlogger.NewRedactor(telegramlogger.DefaultConfig())
	for got, want := range map[string]string{
		r.Field("user_password", "hunter2"):                             "[REDACTED]",
		r.Field("auth", "Bearer abc.def"):                               "Bearer [REDACTED]",
		r.Text("https://api.telegram.org/bot" + token + "/sendMessage"): "https://api.telegram.org/bot[REDACTED]/sendMessage",
		r.Text("token " + token + " leaked"):                            "token [REDACTED] leaked",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestPayload(t *testing.T) {
	cfg := telegramlogger.DefaultConfig()
	cfg.Name = "Shop"
	cfg.Mentions[slog.LevelError] = "@devops_lead"
	cfg.Silent = []slog.Level{slog.LevelWarn}
	r := record("Payment <failed>", 42)
	r.Fields = []telegramlogger.Field{{Key: "order_id", Value: "7"}, {Key: "api_key", Value: "xyz"}}
	chat := telegramlogger.Chat{ID: "-100", ThreadID: 9}

	body := telegramlogger.Payload(r, chat, 0, cfg, telegramlogger.NewRedactor(cfg))
	text := body["text"].(string)
	for _, want := range []string{"@devops_lead\n<b>🔥 ERROR · Shop</b>", "Payment &lt;failed&gt;", "<code>billing.go:42</code>", "order_id"} {
		if !strings.Contains(text, want) {
			t.Errorf("text misses %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "xyz") || body["chat_id"] != "-100" || body["message_thread_id"] != int64(9) || body["parse_mode"] != "HTML" {
		t.Errorf("body = %v", body)
	}
	if _, ok := body["disable_notification"]; ok {
		t.Error("errors notify")
	}

	summary := telegramlogger.Payload(r, chat, 4, cfg, telegramlogger.NewRedactor(cfg))
	if text := summary["text"].(string); !strings.HasPrefix(text, "🔁 <b>🔥 ERROR · Shop</b>\nRepeated <b>5×</b> within the last 300s") {
		t.Errorf("summary = %q", text)
	}
	if summary["disable_notification"] != true {
		t.Error("summaries are silent")
	}
	r.Level = slog.LevelWarn
	if telegramlogger.Payload(r, chat, 0, cfg, telegramlogger.NewRedactor(cfg))["disable_notification"] != true {
		t.Error("silent levels are silent")
	}
}

// telegram fakes the Bot API and returns the paths and bodies it received.
func telegram(t *testing.T) (string, <-chan [2]any) {
	received := make(chan [2]any, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		received <- [2]any{r.URL.Path, body}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	return server.URL, received
}

func next(t *testing.T, received <-chan [2]any) (string, map[string]any) {
	t.Helper()
	select {
	case got := <-received:
		return got[0].(string), got[1].(map[string]any)
	case <-time.After(5 * time.Second):
		t.Fatal("nothing reached Telegram")
		return "", nil
	}
}

func TestPackageWrapsTheAppLogger(t *testing.T) {
	api, received := telegram(t)
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{telegramlogger.New(func(cfg *telegramlogger.Config) { cfg.APIURL = api })},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/boom", func(r *web.Request) *web.Response {
				return web.Fail(errors.New("checkout exploded"))
			})
		}},
	}, laraveltest.Env(map[string]string{
		"LOG_TELEGRAM_BOT_TOKEN": token, "LOG_TELEGRAM_CHAT_ID": "-100", "APP_NAME": "Shop",
	}))

	client.Get("/boom").AssertStatus(http.StatusInternalServerError)
	path, body := next(t, received)
	if path != "/bot"+token+"/sendMessage" || body["chat_id"] != "-100" {
		t.Errorf("path = %s, body = %v", path, body)
	}
	if text := body["text"].(string); !strings.Contains(text, "🔥 ERROR · Shop") || !strings.Contains(text, "checkout exploded") {
		t.Errorf("text = %q", text)
	}
}

func TestNoTokenOrChatRegistersNothing(t *testing.T) {
	logger := telegramlogger.New()
	laraveltest.New(t, laravel.Options{Packages: []laravel.Package{logger}},
		laraveltest.Env(map[string]string{"LOG_TELEGRAM_BOT_TOKEN": token}))
	if _, ok := logger.Config().ChatFor(slog.LevelError); ok {
		t.Error("no chat configured")
	}
}
