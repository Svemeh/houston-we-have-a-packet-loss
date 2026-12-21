package main

import (
	"context"
	"math/rand"
	"testing"
	"time"
)

// svScriptedSource is a rand.Source that replays fixed Int63 values in order.
type svScriptedSource struct {
	t      *testing.T
	values []int64
}

func (source *svScriptedSource) Int63() int64 {
	if len(source.values) == 0 {
		source.t.Fatal("the fake drew more random numbers than scripted")
		return 0
	}
	value := source.values[0]
	source.values = source.values[1:]
	return value
}

func (source *svScriptedSource) Seed(int64) {}

// svRoll is the Int63 that makes rand.Float64 return roll exactly.
func svRoll(roll float64) int64 { return int64(roll * (1 << 63)) }

// svPick is the Int63 that makes rand.Intn(n) return pick mod n, for n < 2^31 and a small pick.
func svPick(pick int) int64 { return int64(pick) << 32 }

func TestFakeCollectorAdvanceCondition(t *testing.T) {
	now := svT0
	cases := []struct {
		name      string
		condition string
		until     time.Time
		script    []int64
		want      string
		wantFor   time.Duration // how long the new condition lasts; 0 when unchanged
	}{
		{"not due yet", fakeConditionDegraded, now.Add(time.Nanosecond), nil, fakeConditionDegraded, 0},
		{"not due yet, nominal", fakeConditionNominal, now.Add(time.Second), nil, fakeConditionNominal, 0},
		{"any spell ends in nominal, shortest", fakeConditionObstructed, now, []int64{svPick(0)}, fakeConditionNominal, 40 * time.Second},
		{"any spell ends in nominal, longest", fakeConditionUnreachable, now.Add(-time.Hour), []int64{svPick(120)}, fakeConditionNominal, 160 * time.Second},
		{"roll 0 degrades", fakeConditionNominal, now, []int64{svRoll(0), svPick(0)}, fakeConditionDegraded, 4 * time.Second},
		{"roll 0.39 degrades, longest", fakeConditionNominal, now, []int64{svRoll(0.39), svPick(11)}, fakeConditionDegraded, 15 * time.Second},
		{"roll 0.40 obstructs", fakeConditionNominal, now, []int64{svRoll(0.40), svPick(0)}, fakeConditionObstructed, 3 * time.Second},
		{"roll 0.69 obstructs, longest", fakeConditionNominal, now, []int64{svRoll(0.69), svPick(7)}, fakeConditionObstructed, 10 * time.Second},
		{"roll 0.70 loses signal", fakeConditionNominal, now, []int64{svRoll(0.70), svPick(0)}, fakeConditionNoSignal, 2 * time.Second},
		{"roll 0.87 loses signal, longest", fakeConditionNominal, now, []int64{svRoll(0.87), svPick(3)}, fakeConditionNoSignal, 5 * time.Second},
		{"roll 0.88 goes unreachable", fakeConditionNominal, now, []int64{svRoll(0.88), svPick(0)}, fakeConditionUnreachable, 3 * time.Second},
		{"roll 0.999 goes unreachable, longest", fakeConditionNominal, now, []int64{svRoll(0.999), svPick(5)}, fakeConditionUnreachable, 8 * time.Second},
		// Intn(n) of a pick equal to n wraps to 0, so these pin each range's width as well as its ends.
		{"nominal range is 121 values", fakeConditionNoSignal, now, []int64{svPick(121)}, fakeConditionNominal, 40 * time.Second},
		{"degraded range is 12 values", fakeConditionNominal, now, []int64{svRoll(0), svPick(12)}, fakeConditionDegraded, 4 * time.Second},
		{"obstructed range is 8 values", fakeConditionNominal, now, []int64{svRoll(0.5), svPick(8)}, fakeConditionObstructed, 3 * time.Second},
		{"no-signal range is 4 values", fakeConditionNominal, now, []int64{svRoll(0.8), svPick(4)}, fakeConditionNoSignal, 2 * time.Second},
		{"unreachable range is 6 values", fakeConditionNominal, now, []int64{svRoll(0.9), svPick(6)}, fakeConditionUnreachable, 3 * time.Second},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			source := &svScriptedSource{t: t, values: c.script}
			fake := &FakeCollector{randomSource: rand.New(source), condition: c.condition, conditionUntil: c.until}
			fake.advanceCondition(now)
			wantUntil := c.until
			if c.wantFor > 0 {
				wantUntil = now.Add(c.wantFor)
			}
			if fake.condition != c.want || !fake.conditionUntil.Equal(wantUntil) {
				t.Errorf("got %s until %v, want %s until %v", fake.condition, fake.conditionUntil, c.want, wantUntil)
			}
			if len(source.values) != 0 {
				t.Errorf("%d scripted numbers left over", len(source.values))
			}
		})
	}
}

func TestFakeCollectorCollectPerCondition(t *testing.T) {
	cases := []struct {
		condition      string
		wantState      string
		wantObstructed bool
		dropMin        float64
		dropMax        float64 // exclusive, unless equal to dropMin
		fractionMin    float64
		fractionMax    float64
		zeroThroughput bool
	}{
		{fakeConditionNominal, LinkStateOnline, false, 0, 0, 0.004, 0.006, false},
		{fakeConditionDegraded, LinkStateDegraded, false, 0.03, 0.18, 0.004, 0.006, false},
		{fakeConditionObstructed, LinkStateObstructed, true, 0, 0.4, 0.054, 0.056, false},
		{fakeConditionNoSignal, LinkStateNoSignal, false, 1, 1, 0.004, 0.006, true},
	}
	for _, c := range cases {
		t.Run(c.condition, func(t *testing.T) {
			startedAt := time.Now().Add(-fakeAssumedUptime)
			for seed := int64(1); seed <= 50; seed++ {
				fake := &FakeCollector{
					startedAt:      startedAt,
					randomSource:   rand.New(rand.NewSource(seed)),
					condition:      c.condition,
					conditionUntil: time.Now().Add(time.Hour),
				}
				before := time.Now()
				sample, err := fake.Collect(context.Background())
				after := time.Now()
				if err != nil {
					t.Fatalf("seed %d: %v", seed, err)
				}
				if sample.Timestamp.Before(before) || sample.Timestamp.After(after) {
					t.Errorf("seed %d: timestamp %v, want now", seed, sample.Timestamp)
				}
				if sample.LinkState != c.wantState || sample.Obstructed != c.wantObstructed {
					t.Errorf("seed %d: %s obstructed=%v, want %s obstructed=%v", seed, sample.LinkState, sample.Obstructed, c.wantState, c.wantObstructed)
				}
				drop := sample.DropRateFraction
				if c.dropMin == c.dropMax && drop != c.dropMin || c.dropMin != c.dropMax && (drop < c.dropMin || drop >= c.dropMax) {
					t.Errorf("seed %d: drop %v, want [%v, %v)", seed, drop, c.dropMin, c.dropMax)
				}
				if sample.ObstructionFraction == nil || *sample.ObstructionFraction < c.fractionMin || *sample.ObstructionFraction >= c.fractionMax {
					t.Errorf("seed %d: obstruction fraction %v, want [%v, %v)", seed, sample.ObstructionFraction, c.fractionMin, c.fractionMax)
				}
				if c.zeroThroughput && (sample.LatencyMs != 0 || sample.DownloadMbps != 0 || sample.UploadMbps != 0) {
					t.Errorf("seed %d: no signal still reports %v ms, %v/%v Mbps", seed, sample.LatencyMs, sample.DownloadMbps, sample.UploadMbps)
				}
				if !c.zeroThroughput && sample.LatencyMs <= 0 {
					t.Errorf("seed %d: latency %v, want positive", seed, sample.LatencyMs)
				}
				if sample.LatencyMs < 0 || sample.DownloadMbps < 0 || sample.UploadMbps < 0 || sample.PowerWatts < 0 {
					t.Errorf("seed %d: negative reading %+v", seed, sample)
				}
				wantUptime := uint64(fakeAssumedUptime / time.Second)
				if sample.UptimeSeconds < wantUptime || sample.UptimeSeconds > wantUptime+2 {
					t.Errorf("seed %d: uptime %d, want about %d", seed, sample.UptimeSeconds, wantUptime)
				}
				if sample.HardwareVersion != "rev3_proto2 (fake)" || sample.SoftwareVersion != "2025.02.14.mr30330 (fake)" || sample.PollError != "" {
					t.Errorf("seed %d: %q %q %q", seed, sample.HardwareVersion, sample.SoftwareVersion, sample.PollError)
				}
			}
		})
	}
}

func TestFakeCollectorUnreachableFails(t *testing.T) {
	fake := &FakeCollector{randomSource: rand.New(rand.NewSource(1)), condition: fakeConditionUnreachable, conditionUntil: time.Now().Add(time.Hour)}
	sample, err := fake.Collect(context.Background())
	if err == nil || err.Error() != "fake dish unreachable (simulated)" {
		t.Errorf("err %v, want the simulated outage", err)
	}
	if sample != (TelemetrySample{}) {
		t.Errorf("sample %+v, want zero", sample)
	}
}

func TestNewFakeCollectorStartsNominal(t *testing.T) {
	fake := NewFakeCollector()
	if err := fake.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	for range 3 {
		sample, err := fake.Collect(context.Background())
		if err != nil || sample.LinkState != LinkStateOnline || sample.DropRateFraction != 0 {
			t.Fatalf("a fresh fake should run nominal for its first 30 s: %+v, %v", sample, err)
		}
		wantUptime := uint64(fakeAssumedUptime / time.Second)
		if sample.UptimeSeconds < wantUptime || sample.UptimeSeconds > wantUptime+2 {
			t.Errorf("uptime %d, want about %d", sample.UptimeSeconds, wantUptime)
		}
	}
}
