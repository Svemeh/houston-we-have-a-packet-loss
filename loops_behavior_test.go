package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// lpTick is the interval the loop tests run on: short enough that several
// ticks pass in a few milliseconds.
const lpTick = 2 * time.Millisecond

// lpStart runs loop in a goroutine and returns a stop func that cancels it and
// waits for it to return.
func lpStart(t *testing.T, loop func(ctx context.Context)) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		loop(ctx)
		close(done)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("loop did not return after cancel")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// lpWaitFor polls condition until it holds or deadline passes.
func lpWaitFor(t *testing.T, deadline time.Duration, what string, condition func() bool) {
	t.Helper()
	end := time.Now().Add(deadline)
	for !condition() {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestPollLoopTicksAppendFakeSamples(t *testing.T) {
	prCaptureLog(t)
	logPath := filepath.Join(t.TempDir(), "dish.jsonl")
	logFile := prOpenLog[TelemetrySample](t, logPath)
	hub := NewHub[TelemetrySample](100)
	mapper := LoadObstructionMapper(filepath.Join(t.TempDir(), "map.json"), func() float64 { return 25 })

	stop := lpStart(t, func(ctx context.Context) {
		pollLoop(ctx, lpTick, NewFakeCollector(), hub, logFile, NewSkyTracker(Observer{}, ""), mapper)
	})
	lpWaitFor(t, 2*time.Second, "three polls in the log", func() bool {
		return len(prReadLog[TelemetrySample](t, logPath)) >= 3
	})
	stop()

	logged := prReadLog[TelemetrySample](t, logPath)
	_, published, unsubscribe := hub.Subscribe()
	unsubscribe()
	if len(published) != len(logged) {
		t.Errorf("hub has %d samples, log has %d; want every poll in both", len(published), len(logged))
	}
	for _, sample := range logged {
		if sample.ObstructionSource != ObstructionSourceMap {
			t.Fatalf("sample %+v: obstruction source %q, want Houston's own map to replace the dish's", sample, sample.ObstructionSource)
		}
	}
}

func TestPollLoopLogsAFailedWriteAndKeepsPolling(t *testing.T) {
	logged := prCaptureLog(t)
	logFile, err := OpenLogFile[TelemetrySample](filepath.Join(t.TempDir(), "dish.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	logFile.Close() // every Append now fails
	hub := NewHub[TelemetrySample](100)

	lpStart(t, func(ctx context.Context) {
		pollLoop(ctx, lpTick, NewFakeCollector(), hub, logFile, NewSkyTracker(Observer{}, ""), nil)
	})
	lpWaitFor(t, 2*time.Second, "two failed writes", func() bool {
		return strings.Count(logged.String(), "log write failed") >= 2
	})
	if _, published, unsubscribe := hub.Subscribe(); len(published) < 2 {
		t.Errorf("hub has %d samples, want polls published though the log failed", len(published))
	} else {
		unsubscribe()
	}
}

// lpRecordingPrunable records every Prune call.
type lpRecordingPrunable struct {
	mutex   sync.Mutex
	cutoffs []time.Time
}

func (prunable *lpRecordingPrunable) Prune(cutoff time.Time) error {
	prunable.mutex.Lock()
	defer prunable.mutex.Unlock()
	prunable.cutoffs = append(prunable.cutoffs, cutoff)
	return nil
}

func (prunable *lpRecordingPrunable) calls() int {
	prunable.mutex.Lock()
	defer prunable.mutex.Unlock()
	return len(prunable.cutoffs)
}

func TestPruneLoopTicksRemoveLinesPastRetention(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "dish.jsonl")
	logFile := prOpenLog[TelemetrySample](t, logPath)
	// Listed after the log, so its first call means the log's first prune is done.
	recorder := &lpRecordingPrunable{}

	lpStart(t, func(ctx context.Context) { pruneLoop(ctx, lpTick, logFile, recorder) })
	lpWaitFor(t, 2*time.Second, "the first prune", func() bool { return recorder.calls() >= 1 })

	now := time.Now()
	old := TelemetrySample{Timestamp: now.Add(-LogRetention - time.Hour), LatencyMs: 1}
	fresh := TelemetrySample{Timestamp: now, LatencyMs: 2}
	for _, sample := range []TelemetrySample{old, fresh} {
		if err := logFile.Append(sample); err != nil {
			t.Fatal(err)
		}
	}
	lpWaitFor(t, 2*time.Second, "a later tick to prune the old line", func() bool {
		lines := prReadLog[TelemetrySample](t, logPath)
		return len(lines) == 1 && lines[0].LatencyMs == 2
	})
}

// lpOutageSource answers each CollectOutages call with the next scripted
// reply, repeating the last one.
type lpOutageSource struct {
	mutex   sync.Mutex
	replies []lpOutageReply
	calls   int
}

type lpOutageReply struct {
	outages []DishOutage
	err     error
}

func (source *lpOutageSource) CollectOutages(context.Context) ([]DishOutage, error) {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	reply := source.replies[min(source.calls, len(source.replies)-1)]
	source.calls++
	return append([]DishOutage(nil), reply.outages...), reply.err
}

func TestOutageLoopTicks(t *testing.T) {
	t.Run("an error is logged once, recovery once, and an outage past retention is forgotten", func(t *testing.T) {
		logged := prCaptureLog(t)
		start := time.Now().Add(-LogRetention - time.Hour).Truncate(time.Second)
		ancient := DishOutage{StartTimestampNs: 1, Start: start, End: start.Add(time.Second), Cause: "NO_SCHEDULE"}
		source := &lpOutageSource{replies: []lpOutageReply{
			{err: errors.New("dish busy")},
			{err: errors.New("dish busy")},
			{outages: []DishOutage{ancient}},
		}}
		logPath := filepath.Join(t.TempDir(), "outages.jsonl")
		logFile := prOpenLog[DishOutage](t, logPath)

		stop := lpStart(t, func(ctx context.Context) { outageLoop(ctx, lpTick, source, logFile, logPath) })
		// Already past the pruner's cutoff, so it is dropped from the dedupe
		// set at once and the dish's next repeat logs it again.
		lpWaitFor(t, 2*time.Second, "the old outage logged twice", func() bool {
			return len(prReadLog[DishOutage](t, logPath)) >= 2
		})
		stop()

		text := logged.String()
		if strings.Count(text, "dish outages: dish busy") != 1 {
			t.Errorf("log = %q, want the error once though it repeated", text)
		}
		if strings.Count(text, "dish outages: reading again") != 1 {
			t.Errorf("log = %q, want one recovery line", text)
		}
	})

	t.Run("a failed append is logged and retried on the next tick", func(t *testing.T) {
		logged := prCaptureLog(t)
		end := time.Now().Add(-time.Minute)
		source := &lpOutageSource{replies: []lpOutageReply{{outages: []DishOutage{{StartTimestampNs: 7, Start: end.Add(-time.Second), End: end}}}}}
		logPath := filepath.Join(t.TempDir(), "outages.jsonl")
		logFile, err := OpenLogFile[DishOutage](logPath)
		if err != nil {
			t.Fatal(err)
		}
		logFile.Close() // every Append now fails

		lpStart(t, func(ctx context.Context) { outageLoop(ctx, lpTick, source, logFile, logPath) })
		lpWaitFor(t, 2*time.Second, "two failed writes", func() bool {
			return strings.Count(logged.String(), "outage log write failed") >= 2
		})
	})

	t.Run("an unreadable log is a warning, not a stop", func(t *testing.T) {
		logged := prCaptureLog(t)
		dir := t.TempDir()
		source := &lpOutageSource{replies: []lpOutageReply{{}}}
		logFile := prOpenLog[DishOutage](t, filepath.Join(dir, "outages.jsonl"))

		lpStart(t, func(ctx context.Context) { outageLoop(ctx, lpTick, source, logFile, dir) })
		lpWaitFor(t, 2*time.Second, "a second poll", func() bool {
			source.mutex.Lock()
			defer source.mutex.Unlock()
			return source.calls >= 2
		})
		if !strings.Contains(logged.String(), "warning: could not load prior outages") {
			t.Errorf("log = %q, want the load warning", logged.String())
		}
	})
}

// lpReplaceFile writes body to path through a rename, so a reader never sees
// it missing or half written. Windows refuses the rename while the loop has
// the old file open, so it retries.
func lpReplaceFile(t *testing.T, path string, body []byte) {
	t.Helper()
	staged := path + ".staged"
	if err := os.WriteFile(staged, body, 0o644); err != nil {
		t.Fatal(err)
	}
	lpWaitFor(t, 2*time.Second, "the rename", func() bool { return os.Rename(staged, path) == nil })
}

func TestRollupLoopTickPicksUpAnHourItCouldNotReadBefore(t *testing.T) {
	logged := prCaptureLog(t)
	dir := t.TempDir()
	hourStart := time.Now().Truncate(time.Hour).Add(-time.Hour)

	// A line over the scanner's limit: the hop log cannot be read at first.
	hopsPath := filepath.Join(dir, "hops.jsonl")
	if err := os.WriteFile(hopsPath, []byte(strings.Repeat("x", scannerMaxLineBytes+1)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// The dish and handover logs stay unreadable: they are optional.
	dishPath, handoverPath := t.TempDir(), t.TempDir()
	rollupPath := filepath.Join(dir, "rollup.jsonl")
	rollupLog := prOpenLog[HopRollup](t, rollupPath)

	stop := lpStart(t, func(ctx context.Context) {
		rollupLoop(ctx, lpTick, hopsPath, dishPath, handoverPath, rollupLog, rollupPath)
	})
	lpWaitFor(t, 2*time.Second, "the read failure", func() bool {
		return strings.Contains(logged.String(), "rollup: could not read "+hopsPath)
	})
	if lines := prReadLog[HopRollup](t, rollupPath); len(lines) != 0 {
		t.Fatalf("rollup written from an unreadable log: %+v", lines)
	}

	good := filepath.Join(t.TempDir(), "hops.jsonl")
	prWriteLog(t, filepath.Dir(good), "hops.jsonl",
		HopSample{Timestamp: hourStart.Add(10 * time.Minute), Hops: map[string]HopResult{HopEndTarget: {RTTMs: 20}}})
	body, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	lpReplaceFile(t, hopsPath, body)

	lpWaitFor(t, 2*time.Second, "a tick to write the hour", func() bool {
		return len(prReadLog[HopRollup](t, rollupPath)) >= 1
	})
	time.Sleep(10 * lpTick) // more ticks: the hour must not be written twice
	stop()

	lines := prReadLog[HopRollup](t, rollupPath)
	if time.Now().Truncate(time.Hour).Add(-time.Hour) != hourStart {
		t.Skip("the hour turned over mid-test")
	}
	if len(lines) != 1 || !lines[0].HourStart.Equal(hourStart) || lines[0].Samples != 1 {
		t.Fatalf("rollup lines = %+v, want one line for %v with one sample", lines, hourStart)
	}
	for _, path := range []string{dishPath, handoverPath} {
		if !strings.Contains(logged.String(), "rollup: could not read "+path) {
			t.Errorf("log = %q, want the optional %s read failure logged", logged.String(), path)
		}
	}
}

func TestRollupLoopReportsAWriteFailureAndAnUnreadableRollupLog(t *testing.T) {
	logged := prCaptureLog(t)
	dir := t.TempDir()
	hourStart := time.Now().Truncate(time.Hour).Add(-time.Hour)
	hopsPath := prWriteLog(t, dir, "hops.jsonl",
		HopSample{Timestamp: hourStart.Add(time.Minute), Hops: map[string]HopResult{HopEndTarget: {RTTMs: 20}}})
	rollupLog, err := OpenLogFile[HopRollup](filepath.Join(dir, "rollup.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	rollupLog.Close() // every Append now fails

	// The rollup log path is a directory, so prior rollups cannot be loaded.
	lpStart(t, func(ctx context.Context) {
		rollupLoop(ctx, lpTick, hopsPath, filepath.Join(dir, "none"), filepath.Join(dir, "none"), rollupLog, dir)
	})
	lpWaitFor(t, 2*time.Second, "the write failure on a later tick", func() bool {
		return strings.Count(logged.String(), "rollup log write failed") >= 2
	})
	if !strings.Contains(logged.String(), "warning: could not load prior rollups") {
		t.Errorf("log = %q, want the load warning", logged.String())
	}
}

func TestSkyTrackerRunBroadcastsToASubscriber(t *testing.T) {
	prCaptureLog(t)
	t.Chdir(t.TempDir()) // ElementCachePath is relative
	tracker := NewSkyTracker(Observer{}, "")
	tracker.tickInterval = lpTick
	var fetches sync.WaitGroup
	fetches.Add(1)
	var once sync.Once
	tracker.httpClient = &http.Client{Transport: skRoundTrip(func(*http.Request) (*http.Response, error) {
		once.Do(fetches.Done)
		return nil, errors.New("offline")
	})}

	lpStart(t, tracker.Run)
	fetches.Wait()         // the refresh loop has started
	time.Sleep(5 * lpTick) // a few ticks with no subscriber: nothing to send
	stream, unsubscribe := tracker.Subscribe()
	defer unsubscribe()
	select {
	case snapshot := <-stream:
		if snapshot.LocationSet || time.Since(snapshot.Timestamp) > time.Second {
			t.Errorf("snapshot = %+v, want a current one with no location", snapshot)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no snapshot within 2s")
	}
}

func TestObstructionMapperRunSavesOnItsTick(t *testing.T) {
	cases := []struct {
		name     string
		path     func(dir string) string
		wantSave bool
	}{
		{"a dirty map is saved", func(dir string) string { return filepath.Join(dir, "map.json") }, true},
		{"a failed save is logged", func(dir string) string {
			blocker := filepath.Join(dir, "not-a-dir")
			if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
			return filepath.Join(blocker, "map.json")
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logged := prCaptureLog(t)
			path := c.path(t.TempDir())
			floor := func() float64 { return 25 }
			mapper := LoadObstructionMapper(path, floor)
			mapper.saveInterval = lpTick
			mapper.MergeSlot(smallMap(map[int]float32{12: 1}), time.Now())

			lpStart(t, mapper.Run)
			if c.wantSave {
				lpWaitFor(t, 2*time.Second, "the saved map", func() bool { return LoadObstructionMapper(path, floor).rows == 5 })
				return
			}
			lpWaitFor(t, 2*time.Second, "the save failure", func() bool {
				return strings.Contains(logged.String(), "obstruction map save failed")
			})
		})
	}
}

func TestFastProbeRunSendsOnItsInterval(t *testing.T) {
	var mutex sync.Mutex
	sent := 0
	fast := NewFastProbe("x", func(context.Context, time.Duration) PingSample {
		mutex.Lock()
		defer mutex.Unlock()
		sent++
		return PingSample{RTTMs: 1}
	})
	fast.interval = lpTick
	stop := lpStart(t, fast.Run)
	// Five probes take 250 ms at the production 50 ms interval.
	lpWaitFor(t, 200*time.Millisecond, "five probes", func() bool {
		mutex.Lock()
		defer mutex.Unlock()
		return sent >= 5
	})
	stop()
	prWaitSettled(t, fast)
}

// lpScriptedProbe always answers with sample.
type lpScriptedProbe struct {
	sample PingSample
}

func (probe *lpScriptedProbe) PingOnce(context.Context) PingSample { return probe.sample }

func TestHopPingerRunPublishesLogsAndReportsAnError(t *testing.T) {
	logged := prCaptureLog(t)
	logPath := filepath.Join(t.TempDir(), "hops.jsonl")
	hub := NewHub[HopSample](10)
	failing := &lpScriptedProbe{sample: PingSample{Target: "8.8.8.8", Lost: true, Error: "no route"}}
	hopPinger := &HopPinger{pingers: []hopProbe{failing}, hub: hub, logFile: prOpenLog[HopSample](t, logPath)}

	stream, _, unsubscribe := hub.Subscribe()
	defer unsubscribe()
	lpStart(t, hopPinger.Run)
	// The scheduler is wall-clock seconds at a random phase: a round lands within 2 s.
	select {
	case round := <-stream:
		if result := round.Hops["8.8.8.8"]; result.Error != "no route" {
			t.Errorf("published round = %+v, want the failing hop", round)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no round within 3s")
	}
	lpWaitFor(t, time.Second, "the round in the log", func() bool { return len(prReadLog[HopSample](t, logPath)) == 1 })
	if !strings.Contains(logged.String(), "hop 8.8.8.8: no route") {
		t.Errorf("log = %q, want the hop error", logged.String())
	}
}

func TestNewHopPingerPicksAProbePerTarget(t *testing.T) {
	const router = "192.168.1.1"
	targets := []string{router, DishHopTarget, HopEndTarget, HopControlTarget}
	previous := HopLocalTargets
	HopLocalTargets = []string{router, DishHopTarget}
	t.Cleanup(func() { HopLocalTargets = previous })

	t.Run("local hops get the fast probe, far ones the PoP pair", func(t *testing.T) {
		pingers := NewHopPinger(targets, nil, nil, &PopProber{}).pingers
		if len(pingers) != len(targets) {
			t.Fatalf("got %d probes for %d targets", len(pingers), len(targets))
		}
		for index, target := range targets[:2] {
			if fast, ok := pingers[index].(*FastProbe); !ok || fast.target != target || fast.interval != FastProbeInterval {
				t.Errorf("%s: probe %#v, want a FastProbe on the production interval", target, pingers[index])
			}
		}
		end, endOK := pingers[2].(*PairedPinger)
		control, controlOK := pingers[3].(*PairedPinger)
		if !endOK || !controlOK || end.delay != 0 || control.delay != PairStagger {
			t.Errorf("far probes %#v and %#v, want paired, the control one staggered by %v", pingers[2], pingers[3], PairStagger)
		}
	})

	t.Run("without a PoP prober far hops get a plain pinger", func(t *testing.T) {
		pingers := NewHopPinger(targets, nil, nil, nil).pingers
		for index, target := range targets[2:] {
			if plain, ok := pingers[index+2].(*Pinger); !ok || plain.target != target {
				t.Errorf("%s: probe %#v, want a plain Pinger", target, pingers[index+2])
			}
		}
	})
}
