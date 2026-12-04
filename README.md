![Laravel Go Telegram Logger](banners/laravel-go-telegram-logger.png)

# Laravel Go Telegram Logger

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-telegram-logger?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-telegram-logger/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-telegram-logger/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-telegram-logger/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-telegram-logger?style=flat-square)](LICENSE.md)

Send [Laravel for Go](https://laravel.com/go) logs to a Telegram chat through a bot. It covers:

- error grouping, plus deduplication with a "repeated N×" summary
- rate limiting and secret redaction
- per-level chats and forum topics, mentions and silent levels
- background delivery with 429/5xx retries

Go port of [jeffersongoncalves/laravel-telegram-logger](https://github.com/jeffersongoncalves/laravel-telegram-logger).

> Laravel for Go is in beta (0.x). This package follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-telegram-logger
```

Install the package in `bootstrap/app.go`:

```go
import telegramlogger "github.com/jeffersongoncalves/laravel-go-telegram-logger"

laravel.Options{
	Packages: []laravel.Package{telegramlogger.New()},
}
```

The package wraps the application's log handler, so everything logged with `slog.ErrorContext(ctx, ...)` and every server error the framework reports also goes to Telegram. Without a bot token and a chat it registers nothing, so local and test runs stay silent.

## Configuration

| Env | Default | Meaning |
|---|---|---|
| `LOG_TELEGRAM_BOT_TOKEN` | — | Bot token from @BotFather. Empty = nothing is sent |
| `LOG_TELEGRAM_CHAT_ID` | — | Chat, group or channel id (e.g. `-1001234567890`) |
| `LOG_TELEGRAM_THREAD_ID` | — | Forum topic id inside the chat |
| `LOG_TELEGRAM_LEVEL` | `error` | Lowest level sent (`debug`, `info`, `warning`, `error`, ...) |
| `TELEGRAM_LOGGER_DEDUP_WINDOW` | `300` | Seconds in which only the first record of a group is sent. `0` = off |
| `TELEGRAM_LOGGER_RATE_GLOBAL_MAX` | `30` | Max messages per minute app-wide. `0` = unlimited (Telegram allows ~20/min per group) |

Everything else goes in code:

```go
telegramlogger.New(func(cfg *telegramlogger.Config) {
	cfg.Name = "Shop"                                         // default: APP_NAME
	cfg.Grouping = telegramlogger.LevelMessage                // Callsite (default), Message, LevelMessage
	cfg.Mentions[slog.LevelError] = "@devops_lead"
	cfg.Chats[slog.LevelWarn] = telegramlogger.Chat{ID: "-100987", ThreadID: 12}
	cfg.Silent = []slog.Level{slog.LevelWarn}                 // sent with disable_notification
	cfg.RateLimitPerFingerprint = 1                           // per group per minute
	cfg.Redact = append(cfg.Redact, "cpf")                    // attribute-name fragments to mask
	cfg.RedactValuePatterns = append(cfg.RedactValuePatterns, `\d{3}\.\d{3}\.\d{3}-\d{2}`)
})
```

Grouping and redaction:

- By default, records are grouped by level plus call site (file:line).
- When grouping by message, numbers, UUIDs and hashes are normalized first.
- Attribute names containing `password`, `secret`, `token`, `authorization`, `api_key` or `apikey` are masked.
- Bearer tokens, JWTs, secret query parameters and bot tokens are masked too.

Messages use Telegram's HTML parse mode and stay under its 4096-character limit.

The handler is usable on its own too: `slog.New(telegramlogger.NewHandler(cfg))`.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
