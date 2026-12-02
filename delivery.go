package discordlogger

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	embedMax       = 6000
	fieldValueMax  = 1024
	descriptionMax = 4000
	placeholder    = "[REDACTED]"
)

// The webhook token is always masked, whatever the configured patterns.
var webhookToken = regexp.MustCompile(`(?i)(?P<safe>discord(?:app)?\.com/api(?:/v\d+)?/webhooks/\d+/)[\w-]+`)

// Redactor masks secrets in attribute values and free text.
type Redactor struct {
	keys     []string
	patterns []*regexp.Regexp
}

// NewRedactor returns a Redactor for cfg's Redact and RedactValuePatterns.
func NewRedactor(cfg Config) *Redactor {
	r := &Redactor{patterns: []*regexp.Regexp{webhookToken}}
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

func color(level slog.Level) int {
	switch {
	case level >= slog.LevelError:
		return 0xE74C3C
	case level >= slog.LevelWarn:
		return 0xF1C40F
	case level >= slog.LevelInfo:
		return 0x3498DB
	}
	return 0x607D8B
}

func emoji(level slog.Level) string {
	switch {
	case level >= slog.LevelError:
		return "🚨"
	case level >= slog.LevelWarn:
		return "⚠️"
	case level >= slog.LevelInfo:
		return "ℹ️"
	}
	return "🐛"
}

// Payload returns the webhook JSON body for a record (repeats > 0 makes it a
// dedup summary).
func Payload(record Record, repeats int, cfg Config, redactor *Redactor) map[string]any {
	name := cfg.Name
	if name == "" {
		name = "Log"
	}
	title := fmt.Sprintf("%s %s · %s", emoji(record.Level), levelName(record.Level), name)
	if repeats > 0 {
		title = fmt.Sprintf("🔁 occurred %d× · %s", repeats+1, title)
	}
	description := truncate(redactor.Text(record.Message), descriptionMax)

	location := "unknown"
	if record.File != "" {
		location = fmt.Sprintf("%s:%d", record.File, record.Line)
	}
	fields := []map[string]string{{"name": "Location", "value": truncate(location, fieldValueMax)}}
	if len(record.Fields) > 0 {
		context := map[string]string{}
		for _, field := range record.Fields {
			context[field.Key] = redactor.Field(field.Key, field.Value)
		}
		pretty, _ := json.MarshalIndent(context, "", "  ")
		fields = append(fields, map[string]string{
			"name":  "Context",
			"value": "```\n" + truncate(string(pretty), fieldValueMax-8) + "\n```",
		})
	}

	// Drop fields from the end until the embed fits Discord's 6000-char limit.
	used := utf8.RuneCountInString(title) + utf8.RuneCountInString(description)
	kept := fields[:0]
	for _, field := range fields {
		used += utf8.RuneCountInString(field["name"]) + utf8.RuneCountInString(field["value"])
		if used <= embedMax {
			kept = append(kept, field)
		}
	}

	body := map[string]any{
		"username": name,
		"embeds": []map[string]any{{
			"title":       title,
			"description": description,
			"color":       color(record.Level),
			"timestamp":   time.Now().UTC().Format(time.RFC3339),
			"fields":      kept,
		}},
	}
	if mention := cfg.Mentions[record.Level]; mention != "" && repeats == 0 {
		body["content"] = mention
		body["allowed_mentions"] = map[string]any{"parse": []string{"everyone", "roles", "users"}}
	}
	return body
}

// deliver sends queued records and closes dedup windows every second.
func (s *shared) deliver() {
	redactor := NewRedactor(s.config)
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
			url := s.config.WebhookFor(message.record.Level)
			if url == "" {
				continue
			}
			body, err := json.Marshal(Payload(message.record, message.repeats, s.config, redactor))
			if err == nil {
				s.send(url, body)
			}
		}
	}
}

var client = &http.Client{Timeout: 10 * time.Second}

// post sends with retries: 429 honours Retry-After, 5xx/network errors back
// off, other 4xx give up. It writes to stderr, never to slog, so delivery
// can't feed back into Discord.
func post(url string, body []byte) {
	for _, backoff := range []int{1, 5, 15, 0} {
		wait := backoff
		response, err := client.Post(url, "application/json", bytes.NewReader(body))
		if err == nil {
			response.Body.Close()
			switch {
			case response.StatusCode < 300:
				return
			case response.StatusCode == http.StatusTooManyRequests:
				if seconds, err := strconv.ParseFloat(response.Header.Get("Retry-After"), 64); err == nil {
					wait = int(min(max(math.Ceil(seconds), 1), 60))
				}
			case response.StatusCode < 500:
				fmt.Fprintf(os.Stderr, "[discord-logger] Discord rejected the message: HTTP %d\n", response.StatusCode)
				return
			}
		}
		if wait == 0 {
			break
		}
		time.Sleep(time.Duration(wait) * time.Second)
	}
	fmt.Fprintln(os.Stderr, "[discord-logger] gave up sending after retries")
}
