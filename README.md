![Laravel Go Discord Logger](banners/laravel-go-discord-logger.png)

# Laravel Go Discord Logger

[![Release](https://img.shields.io/github/v/release/jeffersongoncalves/laravel-go-discord-logger?style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-discord-logger/releases)
[![Tests](https://img.shields.io/github/actions/workflow/status/jeffersongoncalves/laravel-go-discord-logger/tests.yml?branch=main&label=tests&style=flat-square)](https://github.com/jeffersongoncalves/laravel-go-discord-logger/actions/workflows/tests.yml)
[![License](https://img.shields.io/github/license/jeffersongoncalves/laravel-go-discord-logger?style=flat-square)](LICENSE.md)

Send [Laravel for Go](https://laravel.com/go) logs to Discord: error grouping, deduplication with an "occurred N×" summary, rate limiting, secret redaction, per-level webhooks and mentions, and background delivery with 429/5xx retries.

Go port of [jeffersongoncalves/laravel-discord-logger](https://github.com/jeffersongoncalves/laravel-discord-logger).

> Laravel for Go is in beta (0.x). This package follows it and may break with it until 1.0.

## Installation

```bash
go get github.com/jeffersongoncalves/laravel-go-discord-logger
```

Install the package in `bootstrap/app.go`:

```go
import discordlogger "github.com/jeffersongoncalves/laravel-go-discord-logger"

laravel.Options{
	Packages: []laravel.Package{discordlogger.New()},
}
```

The package wraps the application's log handler, so everything logged with `slog.ErrorContext(ctx, ...)` and every server error the framework reports also goes to Discord. Without a webhook URL it registers nothing, so local and test runs stay silent.

## Configuration

| Env | Default | Meaning |
|---|---|---|
| `LOG_DISCORD_WEBHOOK_URL` | — | Discord webhook. Empty = nothing is sent |
| `LOG_DISCORD_LEVEL` | `error` | Lowest level sent (`debug`, `info`, `warning`, `error`, ...) |
| `DISCORD_LOGGER_DEDUP_WINDOW` | `60` | Seconds in which only the first record of a group is sent. `0` = off |
| `DISCORD_LOGGER_RATE_LIMIT` | `30` | Max messages per minute app-wide. `0` = unlimited |

Everything else goes in code:

```go
discordlogger.New(func(cfg *discordlogger.Config) {
	cfg.Name = "Shop"                                      // default: APP_NAME
	cfg.Grouping = discordlogger.LevelMessage              // Callsite (default), Message, LevelMessage
	cfg.Mentions[slog.LevelError] = "@here"                // or "<@&role_id>"
	cfg.Webhooks[slog.LevelWarn] = os.Getenv("DISCORD_WARN_WEBHOOK")
	cfg.RateLimitPerFingerprint = 5                        // per group per minute
	cfg.Redact = append(cfg.Redact, "cpf")                 // attribute-name fragments to mask
	cfg.RedactValuePatterns = append(cfg.RedactValuePatterns, `\d{3}\.\d{3}\.\d{3}-\d{2}`)
})
```

Records are grouped by level + call site (file:line) by default. Messages are normalized (numbers, UUIDs, hashes) before grouping by message. Attribute names containing `password`, `secret`, `token`, `authorization`, `api_key` or `apikey` are masked, as are bearer tokens, JWTs, secret query parameters and the webhook token itself.

The handler is usable on its own too: `slog.New(discordlogger.NewHandler(cfg))`.

## Testing

```bash
go test ./...
```

## License

The MIT License (MIT). See [LICENSE](LICENSE.md).
