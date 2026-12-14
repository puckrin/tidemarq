package api_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestSchedulePreview(t *testing.T) {
	ts, token := newTestServer(t)

	get := func(schedule string) (*http.Response, map[string]any) {
		t.Helper()
		resp := doRequest(t, ts, http.MethodGet, "/api/v1/jobs/schedule-preview?schedule="+url.QueryEscape(schedule), &token, nil)
		defer resp.Body.Close()
		var body map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp, body
	}

	resp, body := get(" 0 2 * * * ")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid schedule: status %d, body %v", resp.StatusCode, body)
	}
	if body["schedule"] != "0 2 * * *" {
		t.Errorf("schedule = %v, want trimmed", body["schedule"])
	}
	if tz, _ := body["timezone"].(string); tz == "" {
		t.Error("timezone missing")
	}
	runs, _ := body["next_runs"].([]any)
	if len(runs) != 3 {
		t.Fatalf("next_runs = %v, want 3", body["next_runs"])
	}
	first, err := time.Parse(time.RFC3339, runs[0].(string))
	if err != nil || first.Local().Hour() != 2 || first.Minute() != 0 {
		t.Errorf("first run = %v (%v), want 02:00 server time", runs[0], err)
	}

	resp, body = get("")
	if resp.StatusCode != http.StatusOK || body["schedule"] != "" {
		t.Errorf("blank schedule: status %d, body %v", resp.StatusCode, body)
	}
	if runs, ok := body["next_runs"].([]any); !ok || len(runs) != 0 {
		t.Errorf("blank schedule: next_runs = %v, want []", body["next_runs"])
	}

	resp, body = get("0 25 * * *")
	if resp.StatusCode != http.StatusBadRequest || body["code"] != "invalid_schedule" {
		t.Fatalf("invalid schedule: status %d, body %v", resp.StatusCode, body)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "hour") {
		t.Errorf("error = %q, want it to name the hour field", msg)
	}

	if resp := doRequest(t, ts, http.MethodGet, "/api/v1/jobs/schedule-preview?schedule=x", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated: status %d, want 401", resp.StatusCode)
	}
}
