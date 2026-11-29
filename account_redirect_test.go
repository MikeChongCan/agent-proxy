package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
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
