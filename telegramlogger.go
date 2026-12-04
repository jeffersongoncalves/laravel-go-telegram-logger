// Package telegramlogger sends Laravel for Go logs to a Telegram chat through a bot.
//
// It wraps the application's slog handler with error grouping, deduplication
// (plus a "repeated N×" summary), rate limiting, redaction, per-level chats and
// forum topics, mentions, silent levels and background delivery with 429/5xx
// retries. Without a bot token and chat it registers nothing, so local and
// test runs stay silent.
package telegramlogger

import (
	"log/slog"
	"strings"
	"time"

	laravel "go.laravel.com"
)

// Grouping decides what makes two records "the same error".
type Grouping int

const (
	// Callsite groups by level + source file + line of the log call.
	Callsite Grouping = iota
	// Message groups by message text only.
	Message
	// LevelMessage groups by level + message text.
	LevelMessage
)

// Chat is where a message goes: a chat and, for forum supergroups, a topic.
type Chat struct {
	ID       string
	ThreadID int64 // 0 = no topic
}

// Config holds the package settings. Env vars set the common fields; change
// the rest with a configure function passed to [New].
type Config struct {
	// Token is LOG_TELEGRAM_BOT_TOKEN. Empty = nothing is sent.
	Token string
	// Chat is the default chat: LOG_TELEGRAM_CHAT_ID + optional LOG_TELEGRAM_THREAD_ID.
	Chat Chat
	// Level is the lowest level sent. LOG_TELEGRAM_LEVEL, default error.
	Level slog.Level
	// Name shows in the message title. Defaults to APP_NAME.
	Name string
	// Grouping decides what makes two records "the same error".
	Grouping Grouping
	// Normalize strips numbers, UUIDs and hashes from messages before grouping.
	Normalize bool
	// DedupWindow sends only the first record of a group within the window.
	// TELEGRAM_LOGGER_DEDUP_WINDOW (seconds), default 300, 0 = off.
	DedupWindow time.Duration
	// DedupSummary sends "🔁 repeated N×" when a window with repeats closes.
	DedupSummary bool
	// RateLimitGlobal caps messages per minute app-wide. TELEGRAM_LOGGER_RATE_GLOBAL_MAX,
	// default 30, 0 = unlimited (Telegram allows ~20/min per group).
	RateLimitGlobal int
	// RateLimitPerFingerprint caps messages per minute for one group, default 1, 0 = unlimited.
	RateLimitPerFingerprint int
	// Chats routes a level to its own chat or topic.
	Chats map[slog.Level]Chat
	// Mentions prefixes a level's messages, e.g. "@devops_lead".
	Mentions map[slog.Level]string
	// Silent lists levels sent with disable_notification.
	Silent []slog.Level
	// Redact lists case-insensitive attribute-name fragments whose values are masked.
	Redact []string
	// RedactValuePatterns are regexes matched against values and the message;
	// a (?P<safe>..) group is kept.
	RedactValuePatterns []string
	// APIURL is the Bot API base, default https://api.telegram.org.
	APIURL string
}

// DefaultConfig returns the defaults, before env and code overrides.
func DefaultConfig() Config {
	return Config{
		Level:                   slog.LevelError,
		Grouping:                Callsite,
		Normalize:               true,
		DedupWindow:             5 * time.Minute,
		DedupSummary:            true,
		RateLimitGlobal:         30,
		RateLimitPerFingerprint: 1,
		Chats:                   map[slog.Level]Chat{},
		Mentions:                map[slog.Level]string{},
		Redact:                  []string{"password", "secret", "token", "authorization", "api_key", "apikey"},
		RedactValuePatterns: []string{
			`(?i)(?P<safe>bearer\s+)[a-z0-9._~+/=-]+`,
			`eyJ[\w-]+\.[\w-]+\.[\w-]+`,
			`(?i)(?P<safe>[?&](?:token|key|secret|signature|password)=)[^&\s]+`,
		},
		APIURL: "https://api.telegram.org",
	}
}

// ChatFor returns the chat for level, falling back to Chat. ok is false when
// neither has an id.
func (c Config) ChatFor(level slog.Level) (Chat, bool) {
	if chat, found := c.Chats[level]; found && chat.ID != "" {
		return chat, true
	}
	return c.Chat, c.Chat.ID != ""
}

func (c Config) enabled() bool {
	if strings.TrimSpace(c.Token) == "" {
		return false
	}
	if c.Chat.ID != "" {
		return true
	}
	for _, chat := range c.Chats {
		if chat.ID != "" {
			return true
		}
	}
	return false
}

// ParseLevel maps Laravel's level names (debug, info, notice, warning, error,
// critical, alert, emergency) to slog levels.
func ParseLevel(name string, fallback slog.Level) slog.Level {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return slog.LevelDebug
	case "info", "notice":
		return slog.LevelInfo
	case "warning", "warn":
		return slog.LevelWarn
	case "error", "critical", "alert", "emergency":
		return slog.LevelError
	}
	return fallback
}

// Logger is the package. Install it with [New].
type Logger struct {
	configure []func(cfg *Config)
	config    Config
}

// New returns the package. Each configure function runs after the env is read:
//
//	telegramlogger.New(func(cfg *telegramlogger.Config) {
//		cfg.Mentions[slog.LevelError] = "@devops_lead"
//	})
func New(configure ...func(cfg *Config)) *Logger {
	return &Logger{configure: configure}
}

// Register reads the env and, when a bot token and chat are set, wraps the
// application's log handler so records also go to Telegram.
func (l *Logger) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.Token = strings.TrimSpace(env.String("LOG_TELEGRAM_BOT_TOKEN", ""))
	cfg.Chat = Chat{ID: env.String("LOG_TELEGRAM_CHAT_ID", ""), ThreadID: int64(env.Int("LOG_TELEGRAM_THREAD_ID", 0))}
	cfg.Level = ParseLevel(env.String("LOG_TELEGRAM_LEVEL", "error"), slog.LevelError)
	cfg.DedupWindow = time.Duration(env.Int("TELEGRAM_LOGGER_DEDUP_WINDOW", 300)) * time.Second
	cfg.RateLimitGlobal = env.Int("TELEGRAM_LOGGER_RATE_GLOBAL_MAX", 30)
	for _, configure := range l.configure {
		configure(&cfg)
	}
	if cfg.Name == "" {
		cfg.Name = app.Config().App.Name
	}
	l.config = cfg
	if !cfg.enabled() {
		return nil
	}

	handler := NewHandler(cfg)
	app.LogHandler(func(next slog.Handler) slog.Handler {
		return slog.NewMultiHandler(next, handler)
	})
	return nil
}

// Config returns the settings Register settled on.
func (l *Logger) Config() Config {
	return l.config
}
