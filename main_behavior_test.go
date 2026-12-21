package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// prCollector is a TelemetryCollector that returns one fixed answer.
type prCollector struct {
	sample TelemetrySample
	err    error
	ctxs   []context.Context
}

func (collector *prCollector) Collect(ctx context.Context) (TelemetrySample, error) {
	collector.ctxs = append(collector.ctxs, ctx)
	return collector.sample, collector.err
}

func (collector *prCollector) Close() error { return nil }

func TestPollLoopImmediatePoll(t *testing.T) {
	polledAt := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name          string
		collector     *prCollector
		wantState     string
		wantError     string
		wantBoresight bool
	}{
		{
			name:      "a failed poll is logged as an offline sample",
			collector: &prCollector{err: errors.New("dish unreachable")},
			wantState: LinkStateOffline, wantError: "dish unreachable",
		},
		{
			name:      "a good poll without boresight leaves the cone assumed",
			collector: &prCollector{sample: TelemetrySample{Timestamp: polledAt, LinkState: LinkStateOnline, LatencyMs: 30}},
			wantState: LinkStateOnline,
		},
		{
			name: "a good poll with boresight aims the sky cone",
			collector: &prCollector{sample: TelemetrySample{
				Timestamp: polledAt, LinkState: LinkStateOnline,
				BoresightValid: true, BoresightAzimuthDeg: 12.5, BoresightElevationDeg: 65,
			}},
			wantState: LinkStateOnline, wantBoresight: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logged := prCaptureLog(t)
			logPath := filepath.Join(t.TempDir(), "dish.jsonl")
			logFile := prOpenLog[TelemetrySample](t, logPath)
			hub := NewHub[TelemetrySample](10)
			tracker := NewSkyTracker(Observer{}, "")

			ctx, cancel := context.WithCancel(context.Background())
			cancel() // the immediate poll still runs
			before := time.Now()
			pollLoop(ctx, DefaultPollInterval, c.collector, hub, logFile, tracker, nil)

			lines := prReadLog[TelemetrySample](t, logPath)
			if len(lines) != 1 {
				t.Fatalf("logged %d samples, want 1", len(lines))
			}
			got := lines[0]
			if got.LinkState != c.wantState || got.PollError != c.wantError {
				t.Errorf("logged %q / %q, want %q / %q", got.LinkState, got.PollError, c.wantState, c.wantError)
			}
			if c.collector.err != nil && got.Timestamp.Before(before.Truncate(time.Millisecond)) {
				t.Errorf("offline sample stamped %v, before the poll at %v", got.Timestamp, before)
			}
			if c.collector.err == nil && !got.Timestamp.Equal(polledAt) {
				t.Errorf("logged timestamp %v, want the collector's %v", got.Timestamp, polledAt)
			}

			_, backfill, unsubscribe := hub.Subscribe()
			unsubscribe()
			if len(backfill) != 1 || backfill[0].LinkState != c.wantState {
				t.Errorf("hub holds %+v, want the one polled sample", backfill)
			}

			snapshot := tracker.Snapshot(polledAt)
			if snapshot.ConeIsAssumed == c.wantBoresight {
				t.Errorf("ConeIsAssumed = %v, want %v", snapshot.ConeIsAssumed, !c.wantBoresight)
			}
			if c.wantBoresight && (snapshot.ConeAzimuthDeg != 12.5 || snapshot.ConeElevationDeg != 65) {
				t.Errorf("cone = %v/%v, want 12.5/65", snapshot.ConeAzimuthDeg, snapshot.ConeElevationDeg)
			}
			if mentions := strings.Contains(logged.String(), "boresight"); mentions != c.wantBoresight {
				t.Errorf("boresight logged = %v, want %v", mentions, c.wantBoresight)
			}

			if len(c.collector.ctxs) != 1 {
				t.Fatalf("Collect called %d times, want 1", len(c.collector.ctxs))
			}
			if _, hasDeadline := c.collector.ctxs[0].Deadline(); !hasDeadline {
				t.Error("Collect got no deadline, want DefaultRequestTimeout")
			}
		})
	}
}

// prPrunable records every prune and can fail.
type prPrunable struct {
	mutex   sync.Mutex
	cutoffs []time.Time
	err     error
}

func (prunable *prPrunable) Prune(cutoff time.Time) error {
	prunable.mutex.Lock()
	defer prunable.mutex.Unlock()
	prunable.cutoffs = append(prunable.cutoffs, cutoff)
	return prunable.err
}

func TestPruneLoopPrunesEveryLogOnStart(t *testing.T) {
	logged := prCaptureLog(t)
	failing := &prPrunable{err: errors.New("disk full")}
	healthy := &prPrunable{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	before := time.Now()
	pruneLoop(ctx, LogPruneInterval, failing, healthy)
	after := time.Now()

	for name, prunable := range map[string]*prPrunable{"failing": failing, "healthy": healthy} {
		if len(prunable.cutoffs) != 1 {
			t.Fatalf("%s log pruned %d times, want 1 (a failure must not stop the others)", name, len(prunable.cutoffs))
		}
		cutoff := prunable.cutoffs[0]
		if cutoff.Before(before.Add(-LogRetention)) || cutoff.After(after.Add(-LogRetention)) {
			t.Errorf("%s cutoff %v, want now minus %v", name, cutoff, LogRetention)
		}
	}
	if !strings.Contains(logged.String(), "log prune failed: disk full") {
		t.Errorf("log = %q, want the prune failure", logged.String())
	}
}

func TestRunConnectivityCheckOutput(t *testing.T) {
	obstruction := 0.015
	cases := []struct {
		name   string
		sample TelemetrySample
		want   []string
	}{
		{
			name: "every field reported",
			sample: TelemetrySample{
				LinkState: LinkStateOnline, LatencyMs: 37.25, DropRateFraction: 0.123, ObstructionFraction: &obstruction,
				HardwareVersion: "rev4", SoftwareVersion: "2026.09", BoresightValid: true,
				BoresightAzimuthDeg: 12.5, BoresightElevationDeg: 65, UptimeSeconds: 3661,
			},
			want: []string{
				"✓ Connected to Starlink dish (received live telemetry)",
				"  link:      ONLINE",
				"  latency:   37.2 ms",
				"  drop rate: 12.3%",
				"  obstruction: 1.50% of sky",
				"  hardware:  rev4",
				"  software:  2026.09",
				"  boresight: az 12.50° el 65.00°",
				"  uptime:    1h1m1s",
			},
		},
		{
			name:   "old firmware: no obstruction, no boresight",
			sample: TelemetrySample{LinkState: LinkStateDegraded, LatencyMs: 50, DropRateFraction: 0.05},
			want: []string{
				"✓ Connected to Starlink dish (received live telemetry)",
				"  link:      DEGRADED",
				"  latency:   50.0 ms",
				"  drop rate: 5.0%",
				"  hardware:  ",
				"  software:  ",
				"  boresight: not reported by this firmware",
				"  uptime:    0s",
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var err error
			output := prCaptureFile(t, &os.Stdout, func() {
				err = runConnectivityCheck(os.Stdout, &prCollector{sample: c.sample}, time.Second)
			})
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Split(strings.TrimSuffix(strings.ReplaceAll(output, "\r\n", "\n"), "\n"), "\n")
			if strings.Join(got, "\n") != strings.Join(c.want, "\n") {
				t.Errorf("output:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(c.want, "\n"))
			}
		})
	}

	t.Run("a failed poll returns the error and prints nothing", func(t *testing.T) {
		unreachable := errors.New("unreachable")
		var err error
		output := prCaptureFile(t, &os.Stdout, func() {
			err = runConnectivityCheck(os.Stdout, &prCollector{err: unreachable}, time.Second)
		})
		if !errors.Is(err, unreachable) || output != "" {
			t.Errorf("got %v and %q, want the error and no output", err, output)
		}
	})

	t.Run("the poll gets the timeout as its deadline", func(t *testing.T) {
		collector := &prCollector{}
		prCaptureFile(t, &os.Stdout, func() { _ = runConnectivityCheck(os.Stdout, collector, 3*time.Second) })
		deadline, ok := collector.ctxs[0].Deadline()
		if until := time.Until(deadline); !ok || until > 3*time.Second || until < 2*time.Second {
			t.Errorf("deadline in %v (set %v), want about 3s", until, ok)
		}
	})
}

func TestRunPingCheckReportsAnUnpingableTarget(t *testing.T) {
	// An empty address fails before any socket is opened.
	var reached bool
	output := prCaptureFile(t, &os.Stderr, func() { reached = runPingCheck(os.Stdout, os.Stderr, "") })
	if reached {
		t.Error("runPingCheck(\"\") = true, want false")
	}
	if !strings.HasPrefix(output, "✗ could not ping  from this machine: ") {
		t.Errorf("stderr = %q, want the could-not-ping line", output)
	}
}

func TestResolveRouterFromFlag(t *testing.T) {
	cases := []struct {
		flag string
		want string
		log  string
	}{
		{RouterNone, "", "router hop disabled"},
		{"", "", "router hop disabled"},
		{"192.168.1.1", "192.168.1.1", "router 192.168.1.1 (from -router)"},
		{"10.0.0.1", "10.0.0.1", "(from -router)"},
		{"router.lan", "", "is not an IP address"},
		{"192.168.001.001", "", "is not an IP address"},
		{" 192.168.1.1", "", "is not an IP address"},
		// The flag path takes any address as given; only auto-detection
		// insists on a private IPv4 router.
		{"8.8.8.8", "8.8.8.8", "(from -router)"},
		{"fe80::1", "fe80::1", "(from -router)"},
		{"::ffff:192.168.1.1", "::ffff:192.168.1.1", "(from -router)"},
	}
	for _, c := range cases {
		t.Run(c.flag, func(t *testing.T) {
			logged := prCaptureLog(t)
			if got := resolveRouter(c.flag); got != c.want {
				t.Errorf("resolveRouter(%q) = %q, want %q", c.flag, got, c.want)
			}
			if !strings.Contains(logged.String(), c.log) {
				t.Errorf("log = %q, want it to mention %q", logged.String(), c.log)
			}
		})
	}
}
