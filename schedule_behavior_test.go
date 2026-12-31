package main

import (
	"context"
	"strings"
	"testing"
	"time"
)

var prSecond = time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)

func prMs(ms int) time.Duration { return time.Duration(ms) * time.Millisecond }

func TestSchedulerAnchor(t *testing.T) {
	cases := []struct {
		name       string
		now        time.Duration // after prSecond
		phases     []time.Duration
		wantSecond time.Duration
		wantTarget time.Duration
	}{
		{"phase still ahead in this second", prMs(100), []time.Duration{prMs(300)}, 0, prMs(300)},
		{"phase exactly now counts as ahead", prMs(300), []time.Duration{prMs(300)}, 0, prMs(300)},
		{"phase passed moves to the next second with a fresh phase", prMs(500), []time.Duration{prMs(300), prMs(700)}, time.Second, prMs(1700)},
		{"on the second with zero phase", 0, []time.Duration{0}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			scheduler := secondScheduler{phase: cyclingPhases(c.phases...)}
			second, target := scheduler.anchor(prSecond.Add(c.now))
			if !second.Equal(prSecond.Add(c.wantSecond)) || !target.Equal(prSecond.Add(c.wantTarget)) {
				t.Errorf("got second %v target %v, want %v %v", second.Sub(prSecond), target.Sub(prSecond), c.wantSecond, c.wantTarget)
			}
		})
	}
}

func TestSchedulerNext(t *testing.T) {
	cases := []struct {
		name        string
		now         time.Duration // after prSecond; the second just run is prSecond
		phase       time.Duration
		wantSecond  time.Duration
		wantTarget  time.Duration
		wantSkipped int
	}{
		{"next second at its phase", prMs(200), prMs(500), time.Second, prMs(1500), 0},
		{"phase already passed: squeezed into what is left", prMs(1600), prMs(500), time.Second, prMs(1800), 0},
		{"a whole second passed is skipped", prMs(2500), prMs(800), 2 * time.Second, prMs(2800), 1},
		{"two whole seconds skipped", prMs(3000), prMs(100), 3 * time.Second, prMs(3100), 2},
		{"past the resync limit re-anchors on now", prMs(3500), prMs(700), 3 * time.Second, prMs(3700), 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clock := &fakeClock{at: prSecond.Add(c.now)}
			scheduler := secondScheduler{now: clock.now, phase: cyclingPhases(c.phase)}
			second, target := scheduler.next(prSecond)
			if !second.Equal(prSecond.Add(c.wantSecond)) || !target.Equal(prSecond.Add(c.wantTarget)) {
				t.Errorf("got second %v target %v, want %v %v", second.Sub(prSecond), target.Sub(prSecond), c.wantSecond, c.wantTarget)
			}
			if scheduler.skips.skipped != c.wantSkipped {
				t.Errorf("skipped = %d, want %d", scheduler.skips.skipped, c.wantSkipped)
			}
		})
	}
}

func TestSchedulerRunEdges(t *testing.T) {
	t.Run("cancelled before start never calls fn", func(t *testing.T) {
		clock := &fakeClock{at: prSecond}
		scheduler := secondScheduler{now: clock.now, sleep: clock.sleep, phase: cyclingPhases(prMs(100))}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		calls := 0
		scheduler.run(ctx, func() { calls++ })
		if calls != 0 {
			t.Errorf("calls = %d, want 0", calls)
		}
	})

	t.Run("an early wake sleeps again rather than firing early", func(t *testing.T) {
		clock := &fakeClock{at: prSecond}
		scheduler := secondScheduler{now: clock.now, phase: cyclingPhases(prMs(600))}
		earlyOnce := false
		scheduler.sleep = func(ctx context.Context, wait time.Duration) bool {
			if !earlyOnce && wait > 0 {
				earlyOnce = true
				clock.advance(wait / 2)
				return true
			}
			return clock.sleep(ctx, wait)
		}
		ctx, cancel := context.WithCancel(context.Background())
		var calls []time.Time
		scheduler.run(ctx, func() {
			calls = append(calls, clock.now())
			cancel()
		})
		if len(calls) != 1 || !calls[0].Equal(prSecond.Add(prMs(600))) {
			t.Errorf("calls = %v, want one at +600ms", calls)
		}
	})

	t.Run("clock stepping back re-anchors on the new time", func(t *testing.T) {
		clock := &fakeClock{at: prSecond.Add(time.Hour)}
		phases := cyclingPhases(prMs(400))
		scheduler := secondScheduler{now: clock.now, sleep: clock.sleep, phase: phases}
		reads := 0
		scheduler.now = func() time.Time {
			reads++
			if reads == 2 {
				// NTP steps the clock back an hour after the first anchor.
				clock.advance(-time.Hour)
			}
			return clock.now()
		}
		ctx, cancel := context.WithCancel(context.Background())
		var calls []time.Time
		scheduler.run(ctx, func() {
			calls = append(calls, clock.now())
			cancel()
		})
		if len(calls) != 1 || !calls[0].Equal(prSecond.Add(prMs(400))) {
			t.Errorf("calls = %v, want one at %v", calls, prSecond.Add(prMs(400)))
		}
	})
}

func TestRunEverySecondRandomPhaseStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	done := make(chan struct{})
	go func() {
		runEverySecondRandomPhase(ctx, "test", func() { calls++ })
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("did not return after cancel")
	}
	if calls != 0 {
		t.Errorf("calls = %d, want 0", calls)
	}
}

func TestRandomPhaseStaysInsideTheSecond(t *testing.T) {
	for range 2000 {
		if phase := randomPhase(); phase < 0 || phase >= time.Second {
			t.Fatalf("phase %v outside [0, 1s)", phase)
		}
	}
}

func TestSleepContext(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cases := []struct {
		name string
		ctx  context.Context
		wait time.Duration
		want bool
	}{
		{"zero wait on a live context", context.Background(), 0, true},
		{"negative wait on a live context", context.Background(), -time.Second, true},
		{"zero wait on a cancelled context", cancelled, 0, false},
		{"negative wait on a cancelled context", cancelled, -time.Second, false},
		{"wait on a cancelled context", cancelled, time.Hour, false},
		{"short wait elapses", context.Background(), time.Millisecond, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sleepContext(c.ctx, c.wait); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}

	t.Run("cancel mid-wait returns promptly", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(5 * time.Millisecond)
			cancel()
		}()
		started := time.Now()
		if sleepContext(ctx, time.Hour) {
			t.Error("got true, want false")
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Errorf("took %v to notice the cancel", elapsed)
		}
	})

	t.Run("short wait actually waits", func(t *testing.T) {
		started := time.Now()
		sleepContext(context.Background(), 20*time.Millisecond)
		if elapsed := time.Since(started); elapsed < 20*time.Millisecond {
			t.Errorf("returned after %v, want at least 20ms", elapsed)
		}
	})
}

// prSkipAdd is one skipReport.add call, at prSecond plus at.
type prSkipAdd struct {
	at      time.Duration
	skipped int
}

func TestSkipReportLogging(t *testing.T) {
	cases := []struct {
		name    string
		adds    []prSkipAdd
		wantLog []string
	}{
		{
			name:    "skips over an hour are logged once with the window length",
			adds:    []prSkipAdd{{0, 2}, {30 * time.Minute, 1}, {time.Hour, 0}},
			wantLog: []string{"test: skipped 3 seconds in the last 1h0m0s"},
		},
		{
			name: "an hour without skips logs nothing",
			adds: []prSkipAdd{{0, 0}, {time.Hour, 0}},
		},
		{
			name: "under an hour logs nothing yet",
			adds: []prSkipAdd{{0, 5}, {59 * time.Minute, 5}},
		},
		{
			name: "the window restarts after each report",
			adds: []prSkipAdd{{0, 1}, {time.Hour, 1}, {90 * time.Minute, 4}, {2 * time.Hour, 0}, {150 * time.Minute, 2}},
			// The first report counts the skips added at its own tick (1+1);
			// the second window opens at 1h and closes at 2h with 4.
			wantLog: []string{"test: skipped 2 seconds in the last 1h0m0s", "test: skipped 4 seconds in the last 1h0m0s"},
		},
		{
			name:    "window length is rounded to the minute",
			adds:    []prSkipAdd{{0, 1}, {time.Hour + 95*time.Second, 0}},
			wantLog: []string{"test: skipped 1 seconds in the last 1h2m0s"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logged := prCaptureLog(t)
			report := skipReport{name: "test", unit: "seconds"}
			for _, add := range c.adds {
				report.add(prSecond.Add(add.at), add.skipped)
			}
			got := prLines(logged.String())
			if strings.Join(got, "\n") != strings.Join(c.wantLog, "\n") {
				t.Errorf("log = %q, want %q", got, c.wantLog)
			}
		})
	}
}
