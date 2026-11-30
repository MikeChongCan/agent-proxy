package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// S12: the Bearer token must not follow a redirect, and a 3xx is a failed probe.
func TestUsageProbeDoesNotFollowRedirects(t *testing.T) {
	var leaked atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Add(1)
		}
		w.Write([]byte(`{"five_hour":{"utilization":10}}`))
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/usage", http.StatusFound)
	}))
	defer redir.Close()
	old := usageURL
	usageURL = redir.URL + "/api/oauth/usage"
	defer func() { usageURL = old }()

	_, err := fetchUsage(context.Background(), "tok-secret")
	if err == nil || !strings.Contains(err.Error(), "request failed") {
		t.Errorf("a redirect must be a failed probe: %v", err)
	}
	if leaked.Load() != 0 {
		t.Error("the Authorization header was sent to the redirect target")
	}
	if err != nil && strings.Contains(err.Error(), "tok-secret") {
		t.Error("token in the error")
	}
}

// S13, G4: missing or null numbers are "unknown", never 0% used or 100% left.
func TestRemainingQuotaUnknownForMissingData(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	reset := now.Add(24 * time.Hour).Format(time.RFC3339)
	for name, u := range map[string]usageResp{
		"weekly only, no resets_at":       {SevenDay: &usageWindow{Utilization: f64(5)}},
		"weekly only, bad resets_at":      {SevenDay: &usageWindow{Utilization: f64(5), ResetsAt: "soon"}},
		"five_hour with null utilization": {FiveHour: &usageWindow{}},
		"seven_day with null utilization": {FiveHour: &usageWindow{Utilization: f64(5)}, SevenDay: &usageWindow{ResetsAt: reset}},
		"weekly only, null utilization":   {SevenDay: &usageWindow{ResetsAt: reset}},
		"both windows empty":              {FiveHour: &usageWindow{}, SevenDay: &usageWindow{}},
	} {
		rem, ok, note := remainingQuota(u, now)
		if ok || rem != 0 || !strings.HasPrefix(note, "unknown: ") {
			t.Errorf("%s: rem=%v usable=%v note=%q", name, rem, ok, note)
		}
	}
	// a window that is fine stays usable
	if rem, ok, _ := remainingQuota(usageResp{FiveHour: &usageWindow{Utilization: f64(0)}, SevenDay: &usageWindow{Utilization: f64(0), ResetsAt: reset}}, now); !ok || rem != 100 {
		t.Errorf("0%% used is a real number: rem=%v ok=%v", rem, ok)
	}
}

func TestAccountPickSkipsUnknownUsage(t *testing.T) {
	accountFixture(t, map[string]string{
		"tokMAIN":  `{"seven_day":{"utilization":5}}`,
		"tokTWO":   `{"five_hour":{"utilization":null}}`,
		"tokTHREE": `{"five_hour":{"utilization":50},"seven_day":{"utilization":null}}`,
	})
	out, _ := capture(t)
	if err := cmdAccount([]string{"pick"}); err == nil {
		t.Errorf("pick chose %q from accounts with unknown usage", out.String())
	}
	out.b.Reset()
	if err := cmdAccount([]string{"ls"}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(out.String(), "skipped: unknown: ") != 3 {
		t.Errorf("ls must say why:\n%s", out.String())
	}
}
