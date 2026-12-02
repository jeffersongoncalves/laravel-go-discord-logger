package discordlogger_test

import (
	"encoding/json"
	"errors"
	"fmt"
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

	discordlogger "github.com/jeffersongoncalves/laravel-go-discord-logger"
)

func record(message string, line int) discordlogger.Record {
	return discordlogger.Record{Level: slog.LevelError, File: "billing.go", Line: line, Message: message}
}

func TestNormalizedMessagesShareAFingerprint(t *testing.T) {
	a, b := record("User 123 not found", 1), record("User 456 not found", 2)
	if discordlogger.Fingerprint(a, discordlogger.Message, true) != discordlogger.Fingerprint(b, discordlogger.Message, true) {
		t.Error("normalized messages should share a fingerprint")
	}
	if discordlogger.Fingerprint(a, discordlogger.Message, false) == discordlogger.Fingerprint(b, discordlogger.Message, false) {
		t.Error("raw messages differ")
	}
	if discordlogger.Fingerprint(a, discordlogger.Callsite, true) == discordlogger.Fingerprint(b, discordlogger.Callsite, true) {
		t.Error("different lines are different callsites")
	}
}

func TestGateDeduplicatesAndSummarizes(t *testing.T) {
	gate := discordlogger.NewGate(discordlogger.DefaultConfig())
	now := time.Now()
	r := record("boom", 1)

	if !gate.Allow(1, r, now) || gate.Allow(1, r, now.Add(10*time.Second)) || gate.Allow(1, r, now.Add(20*time.Second)) {
		t.Fatal("only the first occurrence in the window passes")
	}
	if len(gate.Expired(now.Add(30*time.Second))) != 0 {
		t.Fatal("window still open")
	}
	closed := gate.Expired(now.Add(61 * time.Second))
	if len(closed) != 1 || closed[0].Repeats != 2 {
		t.Fatalf("closed = %+v, want one summary with 2 repeats", closed)
	}
	if !gate.Allow(1, r, now.Add(62*time.Second)) {
		t.Error("a new window starts")
	}
}

func TestGateRateLimits(t *testing.T) {
	cfg := discordlogger.DefaultConfig()
	cfg.DedupWindow, cfg.RateLimitGlobal, cfg.RateLimitPerFingerprint = 0, 3, 2
	gate := discordlogger.NewGate(cfg)
	now := time.Now()
	r := record("boom", 1)

	for i, c := range []struct {
		key  uint64
		at   time.Time
		want bool
	}{
		{1, now, true}, {1, now, true}, {1, now, false}, // per-fingerprint cap
		{2, now, true}, {3, now, false}, // global cap
		{3, now.Add(time.Minute), true}, // next minute
	} {
		if got := gate.Allow(c.key, r, c.at); got != c.want {
			t.Errorf("step %d: Allow = %v, want %v", i, got, c.want)
		}
	}
}

func TestRedaction(t *testing.T) {
	r := discordlogger.NewRedactor(discordlogger.DefaultConfig())
	for got, want := range map[string]string{
		r.Field("user_password", "hunter2"):                                "[REDACTED]",
		r.Field("auth", "Bearer abc.def"):                                  "Bearer [REDACTED]",
		r.Text("https://discord.com/api/webhooks/123/s3cr3t-token failed"): "https://discord.com/api/webhooks/123/[REDACTED] failed",
		r.Text("GET /cb?token=abc&page=2"):                                 "GET /cb?token=[REDACTED]&page=2",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}

func TestPayload(t *testing.T) {
	cfg := discordlogger.DefaultConfig()
	cfg.Name = "Shop"
	cfg.Mentions[slog.LevelError] = "@here"
	r := record("Payment failed", 42)
	r.Fields = []discordlogger.Field{{Key: "order_id", Value: "7"}, {Key: "api_key", Value: "xyz"}}

	body := discordlogger.Payload(r, 0, cfg, discordlogger.NewRedactor(cfg))
	embed := body["embeds"].([]map[string]any)[0]
	if embed["title"] != "🚨 ERROR · Shop" || embed["description"] != "Payment failed" {
		t.Errorf("embed = %v", embed)
	}
	fields := embed["fields"].([]map[string]string)
	if fields[0]["value"] != "billing.go:42" {
		t.Errorf("location = %q", fields[0]["value"])
	}
	if c := fields[1]["value"]; !strings.Contains(c, `"order_id": "7"`) || strings.Contains(c, "xyz") {
		t.Errorf("context = %q", c)
	}
	if body["content"] != "@here" {
		t.Error("errors ping the mention")
	}

	summary := discordlogger.Payload(r, 4, cfg, discordlogger.NewRedactor(cfg))
	if title := summary["embeds"].([]map[string]any)[0]["title"].(string); !strings.HasPrefix(title, "🔁 occurred 5×") {
		t.Errorf("summary title = %q", title)
	}
	if _, ok := summary["content"]; ok {
		t.Error("summaries don't ping")
	}
}

// discord fakes a webhook and returns the bodies it received.
func discord(t *testing.T) (string, <-chan map[string]any) {
	received := make(chan map[string]any, 16)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		received <- body
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	return server.URL, received
}

func next(t *testing.T, received <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case body := <-received:
		return body
	case <-time.After(5 * time.Second):
		t.Fatal("nothing reached the webhook")
		return nil
	}
}

func TestHandlerSendsOncePerGroup(t *testing.T) {
	url, received := discord(t)
	cfg := discordlogger.DefaultConfig()
	cfg.WebhookURL, cfg.Name = url, "Shop"
	logger := slog.New(discordlogger.NewHandler(cfg))

	logger.Warn("below the level")
	for id := range 3 {
		logger.With("user_id", id).Error("User not found", "password", "x")
	}

	embed := next(t, received)["embeds"].([]any)[0].(map[string]any)
	if embed["description"] != "User not found" {
		t.Errorf("description = %v", embed["description"])
	}
	context := embed["fields"].([]any)[1].(map[string]any)["value"].(string)
	if !strings.Contains(context, `"user_id": "0"`) || strings.Contains(context, `"x"`) {
		t.Errorf("context = %q", context)
	}
	select {
	case extra := <-received:
		t.Errorf("repeats should be deduplicated, got %v", extra)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestPackageWrapsTheAppLogger(t *testing.T) {
	url, received := discord(t)
	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{discordlogger.New()},
		Routes: laravel.Routes{Web: func(route *routing.Router, _ *config.Config) {
			route.Get("/boom", func(r *web.Request) *web.Response {
				// The app reports server errors through its logger, which the package wraps.
				return web.Fail(errors.New("checkout exploded"))
			})
		}},
	}, laraveltest.Env(map[string]string{"LOG_DISCORD_WEBHOOK_URL": url, "APP_NAME": "Shop"}))

	client.Get("/boom").AssertStatus(http.StatusInternalServerError)
	embed := next(t, received)["embeds"].([]any)[0].(map[string]any)
	if embed["title"] != "🚨 ERROR · Shop" {
		t.Errorf("title = %v", embed["title"])
	}
	if !strings.Contains(fmt.Sprint(embed), "checkout exploded") {
		t.Errorf("embed should carry the error: %v", embed)
	}
}

func TestNoWebhookRegistersNothing(t *testing.T) {
	logger := discordlogger.New()
	laraveltest.New(t, laravel.Options{Packages: []laravel.Package{logger}})
	if logger.Config().WebhookURL != "" {
		t.Error("no webhook configured")
	}
}
