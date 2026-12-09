package api

import (
	"net/url"
	"strings"
	"testing"
)

// TestRedactURL_StripsSensitiveQuery verifies that redactURL hides the
// WebSocket token so the access log never shows the live credential.
func TestRedactURL_StripsSensitiveQuery(t *testing.T) {
	u, err := url.Parse("/ws?token=abcdef&extra=keep")
	if err != nil {
		t.Fatal(err)
	}
	got := redactURL(u)
	if strings.Contains(got, "abcdef") {
		t.Errorf("redactURL leaked token: %q", got)
	}
	if !strings.Contains(got, "extra=keep") {
		t.Errorf("redactURL stripped unrelated query: %q", got)
	}
	if !strings.Contains(got, "token=REDACTED") {
		t.Errorf("redactURL did not replace token: %q", got)
	}
}

// TestRedactURL_NoQuery returns the plain path when no query is present.
func TestRedactURL_NoQuery(t *testing.T) {
	u, _ := url.Parse("/api/v1/jobs")
	if got := redactURL(u); got != "/api/v1/jobs" {
		t.Errorf("want /api/v1/jobs, got %q", got)
	}
}

// TestRedactURL_NonSensitiveQuery leaves unrelated query params as-is.
func TestRedactURL_NonSensitiveQuery(t *testing.T) {
	u, _ := url.Parse("/api/v1/audit?job_id=42&limit=50")
	got := redactURL(u)
	if !strings.Contains(got, "job_id=42") || !strings.Contains(got, "limit=50") {
		t.Errorf("redactURL mangled benign query: %q", got)
	}
	if strings.Contains(got, "REDACTED") {
		t.Errorf("redactURL redacted a non-sensitive key: %q", got)
	}
}
