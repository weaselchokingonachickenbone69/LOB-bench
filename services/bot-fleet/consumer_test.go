package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/trade-eval/bot-fleet/metrics"
)

func hostPortFromURL(t *testing.T, rawURL string) (string, int) {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url %q: %v", rawURL, err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("parse port %q: %v", u.Port(), err)
	}
	return u.Hostname(), port
}

func newStubOrderBook(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"order_id":"x","status":"PENDING","filled_price":0,"filled_quantity":0}`))
	}))
}

func TestConsumerDispatchStopAndCrash(t *testing.T) {
	srv := newStubOrderBook(t)
	defer srv.Close()
	host, port := hostPortFromURL(t, srv.URL)

	m := metrics.New()
	c := &Consumer{
		cfg:     loadConfig(),
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		metrics: m,
		timeout: time.Second,
		runners: make(map[string]*TestRunner),
	}
	defer c.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Legacy START_TEST should be ignored now that test-commands uses DISPATCH_TEST.
	legacy, _ := json.Marshal(DispatchTestEvent{
		Event: "START_TEST", TestID: "t-old", ContestantID: "c1", TargetIP: host, TargetPort: port,
	})
	c.dispatch(ctx, legacy)
	if got := c.ActiveTests(); got != 0 {
		t.Fatalf("expected 0 active tests for legacy START_TEST, got %d", got)
	}

	dispatchBytes, _ := json.Marshal(DispatchTestEvent{
		Event:           "DISPATCH_TEST",
		TestID:          "t-1",
		ContestantID:    "c1",
		TargetIP:        host,
		TargetPort:      port,
		DurationSeconds: 30,
		BotCount:        2,
		BotPersonas:     []string{"market_maker"},
	})
	c.dispatch(ctx, dispatchBytes)
	if got := c.ActiveTests(); got != 1 {
		t.Fatalf("expected 1 active test after DISPATCH_TEST, got %d", got)
	}
	if got := testutil.ToFloat64(m.ActiveTests); got != 1 {
		t.Fatalf("expected bot_fleet_active_tests=1, got %v", got)
	}

	// Duplicate DISPATCH_TEST should be ignored cleanly.
	c.dispatch(ctx, dispatchBytes)
	if got := c.ActiveTests(); got != 1 {
		t.Fatalf("expected duplicate DISPATCH_TEST not to spawn a second runner, got %d", got)
	}

	stopBytes, _ := json.Marshal(StopTestEvent{Event: "STOP_TEST", TestID: "t-1", Reason: "done"})
	c.dispatch(ctx, stopBytes)
	if got := c.ActiveTests(); got != 0 {
		t.Fatalf("expected 0 active tests after STOP_TEST, got %d", got)
	}
	if got := testutil.ToFloat64(m.ActiveTests); got != 0 {
		t.Fatalf("expected bot_fleet_active_tests=0 after STOP_TEST, got %v", got)
	}

	// Start another test and verify CONTAINER_CRASHED stops it by contestant_id.
	dispatchBytes2, _ := json.Marshal(DispatchTestEvent{
		Event:           "DISPATCH_TEST",
		TestID:          "t-2",
		ContestantID:    "c2",
		TargetIP:        host,
		TargetPort:      port,
		DurationSeconds: 30,
		BotCount:        2,
	})
	c.dispatch(ctx, dispatchBytes2)
	if got := c.ActiveTests(); got != 1 {
		t.Fatalf("expected 1 active test before crash, got %d", got)
	}
	crashBytes, _ := json.Marshal(ContainerCrashedEvent{
		Event: "CONTAINER_CRASHED", SubmissionID: "sub-2", ContestantID: "c2", Reason: "oom",
	})
	c.dispatch(ctx, crashBytes)
	if got := c.ActiveTests(); got != 0 {
		t.Fatalf("expected 0 active tests after CONTAINER_CRASHED, got %d", got)
	}
	if got := testutil.ToFloat64(m.ActiveTests); got != 0 {
		t.Fatalf("expected bot_fleet_active_tests=0 after CONTAINER_CRASHED, got %v", got)
	}
}
