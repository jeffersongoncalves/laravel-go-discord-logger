// Package discordlogger sends Laravel for Go logs to Discord.
//
// It wraps the application's slog handler with error grouping, deduplication
// (plus an "occurred N×" summary), rate limiting, redaction, per-level webhooks
// and mentions, and background delivery with 429/5xx retries. Without a
// webhook URL it registers nothing, so local and test runs stay silent.
package discordlogger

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

// Config holds the package settings. Env vars set the common fields; change
// the rest with a configure function passed to [New].
type Config struct {
	// WebhookURL is LOG_DISCORD_WEBHOOK_URL. Empty = nothing is sent.
	WebhookURL string
	// Level is the lowest level sent. LOG_DISCORD_LEVEL, default error.
	Level slog.Level
	// Name shows in the embed title and as the webhook username. Defaults to APP_NAME.
	Name string
	// Grouping decides what makes two records "the same error".
	Grouping Grouping
	// Normalize strips numbers, UUIDs and hashes from messages before grouping.
	Normalize bool
	// DedupWindow sends only the first record of a group within the window.
	// DISCORD_LOGGER_DEDUP_WINDOW (seconds), default 60, 0 = off.
	DedupWindow time.Duration
	// DedupSummary sends "🔁 occurred N×" when a window with repeats closes.
	DedupSummary bool
	// RateLimitGlobal caps messages per minute app-wide. DISCORD_LOGGER_RATE_LIMIT,
	// default 30, 0 = unlimited.
	RateLimitGlobal int
	// RateLimitPerFingerprint caps messages per minute for one group, default 5, 0 = unlimited.
	RateLimitPerFingerprint int
	// Webhooks routes a level to its own webhook.
	Webhooks map[slog.Level]string
	// Mentions pings someone for a level, e.g. "@here" or "<@&role_id>".
	Mentions map[slog.Level]string
	// Redact lists case-insensitive attribute-name fragments whose values are masked.
	Redact []string
	// RedactValuePatterns are regexes matched against values and the message;
	// a (?P<safe>..) group is kept.
	RedactValuePatterns []string
}

// DefaultConfig returns the defaults, before env and code overrides.
func DefaultConfig() Config {
	return Config{
		Level:                   slog.LevelError,
		Grouping:                Callsite,
		Normalize:               true,
		DedupWindow:             time.Minute,
		DedupSummary:            true,
		RateLimitGlobal:         30,
		RateLimitPerFingerprint: 5,
		Webhooks:                map[slog.Level]string{},
		Mentions:                map[slog.Level]string{},
		Redact:                  []string{"password", "secret", "token", "authorization", "api_key", "apikey"},
		RedactValuePatterns: []string{
			`(?i)(?P<safe>bearer\s+)[a-z0-9._~+/=-]+`,
			`eyJ[\w-]+\.[\w-]+\.[\w-]+`,
			`(?i)(?P<safe>[?&](?:token|key|secret|signature|password)=)[^&\s]+`,
		},
	}
}

// WebhookFor returns the webhook for level, falling back to WebhookURL.
func (c Config) WebhookFor(level slog.Level) string {
	if url := c.Webhooks[level]; url != "" {
		return url
	}
	return c.WebhookURL
}

func (c Config) enabled() bool {
	if c.WebhookURL != "" {
		return true
	}
	for _, url := range c.Webhooks {
		if url != "" {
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
//	discordlogger.New(func(cfg *discordlogger.Config) {
//		cfg.Mentions[slog.LevelError] = "@here"
//	})
func New(configure ...func(cfg *Config)) *Logger {
	return &Logger{configure: configure}
}

// Register reads the env and, when a webhook is set, wraps the application's
// log handler so records also go to Discord.
func (l *Logger) Register(app *laravel.Registrar) error {
	env := app.Env()
	cfg := DefaultConfig()
	cfg.WebhookURL = env.String("LOG_DISCORD_WEBHOOK_URL", "")
	cfg.Level = ParseLevel(env.String("LOG_DISCORD_LEVEL", "error"), slog.LevelError)
	cfg.DedupWindow = time.Duration(env.Int("DISCORD_LOGGER_DEDUP_WINDOW", 60)) * time.Second
	cfg.RateLimitGlobal = env.Int("DISCORD_LOGGER_RATE_LIMIT", 30)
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
