package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo"
)

func sign(secret, msg string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(msg))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerifySlackSignature(t *testing.T) {
	const secret, body = "s3cret", `{"type":"event_callback"}`
	now := time.Unix(1_800_000_000, 0)
	at := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) }
	valid := func(ts string) string { return "v0=" + sign(secret, "v0:"+ts+":"+body) }

	tests := []struct {
		name, secret, ts, sig string
		want                  bool
	}{
		{"valid", secret, at(0), valid(at(0)), true},
		{"forged v0 prefix", secret, at(0), "v0=forged", false},
		{"signed with another secret", secret, at(0), "v0=" + sign("other", "v0:"+at(0)+":"+body), false},
		{"missing signature", secret, at(0), "", false},
		{"secret not configured", "", at(0), "v0=" + sign("", "v0:"+at(0)+":"+body), false},
		{"replayed", secret, at(-6 * time.Minute), valid(at(-6 * time.Minute)), false},
		{"far future", secret, at(6 * time.Minute), valid(at(6 * time.Minute)), false},
		{"malformed timestamp", secret, "abc", valid("abc"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := http.Header{}
			h.Set("X-Slack-Request-Timestamp", tt.ts)
			h.Set("X-Slack-Signature", tt.sig)
			if got := verifySlackSignature(h, []byte(body), tt.secret, now); got != tt.want {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGitHubWebhookSignature(t *testing.T) {
	const uninstall = `{"action":"deleted","installation":{"id":1}}`
	tests := []struct {
		name, secret, event, body, sig string
		want                           int
	}{
		{"secret not configured, unsigned", "", "installation", uninstall, "", 401},
		{"secret not configured, signed with empty key", "", "installation", uninstall, "sha256=" + sign("", uninstall), 401},
		{"forged", "s3cret", "installation", uninstall, "sha256=forged", 401},
		{"valid", "s3cret", "ping", "{}", "sha256=" + sign("s3cret", "{}"), 200},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("githubwebhooksecret", tt.secret)
			req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(tt.body))
			req.Header.Set("X-GitHub-Event", tt.event)
			req.Header.Set("X-Hub-Signature-256", tt.sig)
			rec := httptest.NewRecorder()
			// The handler has no service, so reaching the delete path would panic.
			if err := (&ConnectOrgHandler{}).HandleWebhook(echo.New().NewContext(req, rec)); err != nil {
				t.Fatal(err)
			}
			if rec.Code != tt.want {
				t.Fatalf("status %d, want %d", rec.Code, tt.want)
			}
		})
	}
}
