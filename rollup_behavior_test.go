package main

import (
	"context"
	"reflect"
	"testing"
	"time"
)

var prRollupHour = time.Date(2026, 9, 22, 14, 0, 0, 0, time.UTC)

// prAt is a time second seconds into prRollupHour.
func prAt(second int) time.Time { return prRollupHour.Add(time.Duration(second) * time.Second) }

// prEndRound is one round in which only the end target was pinged.
func prEndRound(second int, rttMs float64, lost bool) HopSample {
	return HopSample{Timestamp: prAt(second), Hops: map[string]HopResult{HopEndTarget: {RTTMs: rttMs, Lost: lost}}}
}

// prSlots expands slot→count into a HandoverSlotSeconds-long slice.
func prSlots(counts map[int]int) []int {
	slots := make([]int, HandoverSlotSeconds)
	for slot, count := range counts {
		slots[slot] = count
	}
	return slots
}

func TestSummariseHourBehavior(t *testing.T) {
	const router = "192.168.1.1"
	hundredRounds := make([]HopSample, 0, 100)
	for index := range 100 {
		hundredRounds = append(hundredRounds, HopSample{Timestamp: prAt(index), Hops: map[string]HopResult{router: {RTTMs: float64(index + 1)}}})
	}

	cases := []struct {
		name        string
		samples     []HopSample
		dish        []TelemetrySample
		wantSamples int
		wantHops    map[string]HopHourStats
		wantSent    map[int]int // nil: don't check
		wantLoss    map[int]int
		wantDish    map[int]int
		wantDrops   map[int]int
	}{
		{
			name:        "empty hour",
			wantSamples: 0,
			wantHops:    map[string]HopHourStats{},
			wantSent:    map[int]int{}, wantLoss: map[int]int{}, wantDish: map[int]int{}, wantDrops: map[int]int{},
		},
		{
			name:        "every echo lost gives zero percentiles",
			samples:     []HopSample{prEndRound(0, 0, true), prEndRound(1, 0, true), prEndRound(2, 0, true)},
			wantSamples: 3,
			wantHops:    map[string]HopHourStats{HopEndTarget: {Sent: 3, Lost: 3}},
			wantSent:    map[int]int{0: 1, 1: 1, 2: 1},
			wantLoss:    map[int]int{0: 1, 1: 1, 2: 1},
		},
		{
			name: "samples outside the hour are ignored, both edges",
			samples: []HopSample{
				prEndRound(-1, 5, false),    // previous hour
				prEndRound(0, 10, false),    // first instant of the hour: in
				prEndRound(3599, 20, false), // last second: in, slot 59%15 = 14
				prEndRound(3600, 30, false), // next hour's first instant: out
			},
			wantSamples: 2,
			wantHops:    map[string]HopHourStats{HopEndTarget: {Sent: 2, P50Ms: 20, P90Ms: 20, P99Ms: 20, MaxMs: 20, JitterP99Ms: 10}},
			wantSent:    map[int]int{0: 1, 14: 1},
			wantLoss:    map[int]int{},
		},
		{
			// summariseHour trusts the log to be chronological: the first
			// sample past the hour ends the scan.
			name:        "a sample past the hour stops the scan",
			samples:     []HopSample{prEndRound(0, 10, false), prEndRound(3600, 99, false), prEndRound(5, 10, false)},
			wantSamples: 1,
			wantHops:    map[string]HopHourStats{HopEndTarget: {Sent: 1, P50Ms: 10, P90Ms: 10, P99Ms: 10, MaxMs: 10}},
			wantSent:    map[int]int{0: 1},
		},
		{
			name:        "rounds without the end target leave the handover slots empty",
			samples:     []HopSample{{Timestamp: prAt(7), Hops: map[string]HopResult{router: {RTTMs: 3}}}},
			wantSamples: 1,
			wantHops:    map[string]HopHourStats{router: {Sent: 1, P50Ms: 3, P90Ms: 3, P99Ms: 3, MaxMs: 3}},
			wantSent:    map[int]int{},
			wantLoss:    map[int]int{},
		},
		{
			// Nearest rank as index floor(fraction*n): of 1..100, p50 is the 51st value.
			name:        "percentiles over a hundred rounds",
			samples:     hundredRounds,
			wantSamples: 100,
			wantHops:    map[string]HopHourStats{router: {Sent: 100, P50Ms: 51, P90Ms: 91, P99Ms: 100, MaxMs: 100, JitterP99Ms: 1}},
		},
		{
			name:        "RTTs are rounded to two decimals",
			samples:     []HopSample{prEndRound(0, 12.3456, false)},
			wantSamples: 1,
			wantHops:    map[string]HopHourStats{HopEndTarget: {Sent: 1, P50Ms: 12.35, P90Ms: 12.35, P99Ms: 12.35, MaxMs: 12.35}},
		},
		{
			name: "dish samples outside the hour or failed polls are not readings",
			dish: []TelemetrySample{
				{Timestamp: prAt(-1), DropRateFraction: 1},
				{Timestamp: prAt(14), DropRateFraction: 0.5},
				{Timestamp: prAt(29), DropRateFraction: 0},
				{Timestamp: prAt(44), DropRateFraction: 1, PollError: "unreachable"},
				{Timestamp: prAt(3600), DropRateFraction: 1},
			},
			wantSamples: 0,
			wantHops:    map[string]HopHourStats{},
			wantDish:    map[int]int{14: 2},
			wantDrops:   map[int]int{14: 1},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rollup := summariseHour(c.samples, c.dish, prRollupHour)
			if !rollup.HourStart.Equal(prRollupHour) {
				t.Errorf("HourStart = %v, want %v", rollup.HourStart, prRollupHour)
			}
			if rollup.Samples != c.wantSamples {
				t.Errorf("Samples = %d, want %d", rollup.Samples, c.wantSamples)
			}
			if c.wantHops != nil && !reflect.DeepEqual(rollup.Hops, c.wantHops) {
				t.Errorf("Hops = %+v, want %+v", rollup.Hops, c.wantHops)
			}
			for _, slots := range []struct {
				field string
				got   []int
				want  map[int]int
			}{
				{"HandoverSent", rollup.HandoverSent, c.wantSent},
				{"HandoverLoss", rollup.HandoverLoss, c.wantLoss},
				{"DishSlotSamples", rollup.DishSlotSamples, c.wantDish},
				{"DishDropSlots", rollup.DishDropSlots, c.wantDrops},
			} {
				if len(slots.got) != HandoverSlotSeconds {
					t.Errorf("%s has %d slots, want %d", slots.field, len(slots.got), HandoverSlotSeconds)
				}
				if slots.want != nil && !reflect.DeepEqual(slots.got, prSlots(slots.want)) {
					t.Errorf("%s = %v, want %v", slots.field, slots.got, prSlots(slots.want))
				}
			}
		})
	}
}

func TestAddHandoverBurstsEdges(t *testing.T) {
	first, last := -100, -60
	cases := []struct {
		name  string
		burst HandoverSample
		want  HopRollup
	}{
		{
			name:  "send error counts apart and its losses are not added",
			burst: HandoverSample{Boundary: prAt(12), Lost: 4, Errors: 1, StepMs: 20, RTTMs: []float64{-1, -1, -1, -1}, FirstLostMs: &first, LastLostMs: &last},
			want:  HopRollup{HandoverBurstsSendError: 1},
		},
		{
			name:  "loss without first/last offsets is not a loss burst",
			burst: HandoverSample{Boundary: prAt(12), Lost: 2, StepMs: 20, RTTMs: []float64{-1, -1}},
			want:  HopRollup{HandoverBursts: 1, HandoverLostPings: 2},
		},
		{
			name:  "burst on the next hour's first instant is excluded",
			burst: HandoverSample{Boundary: prAt(3600), Lost: 1, StepMs: 20, RTTMs: []float64{-1}, FirstLostMs: &first, LastLostMs: &first},
			want:  HopRollup{},
		},
		{
			name:  "burst on the hour's first instant is included",
			burst: HandoverSample{Boundary: prAt(0), Lost: 2, StepMs: 20, RTTMs: []float64{5, -1, -1, 5}, FirstLostMs: &first, LastLostMs: &last},
			want:  HopRollup{HandoverBursts: 1, HandoverBurstsWithLoss: 1, HandoverLostPings: 2, HandoverLossMsP50: 40, HandoverLossMsP90: 40},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var rollup HopRollup
			addHandoverBursts(&rollup, []HandoverSample{c.burst}, prRollupHour)
			if !reflect.DeepEqual(rollup, c.want) {
				t.Errorf("got %+v, want %+v", rollup, c.want)
			}
		})
	}
}

func TestLongestLossRunMs(t *testing.T) {
	cases := []struct {
		name   string
		rtts   []float64
		stepMs int
		want   int
	}{
		{"no echoes", nil, 20, 0},
		{"all answered, including a 0 ms reply", []float64{0, 5, 0}, 20, 0},
		{"one lost", []float64{5, -1, 5}, 20, 20},
		{"longest of several runs", []float64{-1, 5, -1, -1, -1, 5, -1, -1}, 50, 150},
		{"run reaching the end", []float64{5, -1, -1, -1, -1}, 20, 80},
		{"everything lost", []float64{-1, -1, -1}, 10, 30},
		{"zero step", []float64{-1, -1}, 0, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := longestLossRunMs(HandoverSample{RTTMs: c.rtts, StepMs: c.stepMs}); got != c.want {
				t.Errorf("got %d, want %d", got, c.want)
			}
		})
	}
}

func TestSamplingModeEdges(t *testing.T) {
	afterwards := prRollupHour.Add(2 * time.Hour) // the process started after the hour
	cases := []struct {
		name     string
		boundary time.Time
		hasBurst bool
		started  time.Time
		want     string
	}{
		{"hour begins a nanosecond after start", time.Time{}, false, prRollupHour.Add(-time.Nanosecond), SamplingRandomPhase},
		{"hour begins as the process starts", time.Time{}, false, prRollupHour, SamplingRandomPhase},
		{"hour begins a nanosecond before start", time.Time{}, false, prRollupHour.Add(time.Nanosecond), SamplingUnknown},
		{"burst on the hour's first instant", prRollupHour, true, afterwards, SamplingRandomPhase},
		{"burst just inside the first slot", prRollupHour.Add(15*time.Second - time.Nanosecond), true, afterwards, SamplingRandomPhase},
		{"burst on the second slot's start", prRollupHour.Add(15 * time.Second), true, afterwards, SamplingUnknown},
		{"burst in the previous hour", prRollupHour.Add(-time.Second), true, afterwards, SamplingUnknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var handovers []HandoverSample
			if c.hasBurst {
				handovers = []HandoverSample{{Boundary: c.boundary}}
			}
			if got := samplingMode(prRollupHour, c.started, handovers); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

func TestPercentileEdges(t *testing.T) {
	cases := []struct {
		name     string
		values   []float64
		fraction float64
		want     float64
	}{
		{"empty", []float64{}, 0.99, 0},
		{"nil", nil, 0, 0},
		{"single value at p0", []float64{7}, 0, 7},
		{"single value at p100", []float64{7}, 1, 7},
		{"fraction above one clamps to the max", []float64{1, 2, 3}, 2, 3},
		{"two values p50 takes the upper", []float64{1, 2}, 0.5, 2},
		{"p99 of 200 values is the 199th", prRange(200), 0.99, 198},
		{"rounds half away from zero", []float64{0.125}, 0.5, 0.13},
		{"negative values round too", []float64{-1.006}, 0.5, -1.01},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := percentile(c.values, c.fraction); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// prRange is 0, 1, ..., n-1.
func prRange(n int) []float64 {
	values := make([]float64, n)
	for index := range values {
		values[index] = float64(index)
	}
	return values
}

func TestHopRollupSampleTimeIsTheHour(t *testing.T) {
	if got := (HopRollup{HourStart: prRollupHour}).SampleTime(); !got.Equal(prRollupHour) {
		t.Errorf("got %v, want %v", got, prRollupHour)
	}
}

// TestRollupLoopWritesCompleteHours drives one pass of rollupLoop (a cancelled
// context still runs the immediate pass) against temp logs around the real clock.
func TestRollupLoopWritesCompleteHours(t *testing.T) {
	before := time.Now()
	thisHour := before.Truncate(time.Hour)
	threeAgo, oneAgo := thisHour.Add(-3*time.Hour), thisHour.Add(-time.Hour)
	round := func(at time.Time, rttMs float64, lost bool) HopSample {
		return HopSample{Timestamp: at, Hops: map[string]HopResult{HopEndTarget: {RTTMs: rttMs, Lost: lost}}}
	}

	cases := []struct {
		name       string
		prior      []HopRollup
		noHopsLog  bool
		wantHours  []time.Time // HourStart of every line in the rollup log, in order
		checkFirst bool
	}{
		{name: "summarises every complete hour with samples", wantHours: []time.Time{threeAgo, oneAgo}, checkFirst: true},
		{name: "hours already in the rollup log are not repeated", prior: []HopRollup{{HourStart: oneAgo, Samples: 1}}, wantHours: []time.Time{oneAgo, threeAgo}},
		{name: "missing hop log writes nothing", noHopsLog: true, wantHours: nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			hopsPath := dir + "/hops.jsonl"
			if !c.noHopsLog {
				hopsPath = prWriteLog(t, dir, "hops.jsonl",
					round(threeAgo.Add(-LogRetention), 1, false), // older than retention
					round(threeAgo, 10, false),
					round(threeAgo.Add(time.Second), 0, true),
					round(threeAgo.Add(2*time.Second), 30, false),
					// two hours ago: no samples, so the app was down and nothing is written
					round(oneAgo.Add(10*time.Minute), 50, false),
					round(thisHour.Add(time.Second), 70, false), // current hour: not complete yet
				)
			}
			dishPath := prWriteLog(t, dir, "dish.jsonl",
				TelemetrySample{Timestamp: threeAgo.Add(14 * time.Second), DropRateFraction: 0.5})
			handoverPath := prWriteLog(t, dir, "handovers.jsonl",
				HandoverSample{Boundary: threeAgo.Add(12 * time.Second), StepMs: 20, RTTMs: []float64{5, 5}})
			rollupPath := prWriteLog(t, dir, "rollup.jsonl", c.prior...)
			rollupLog := prOpenLog[HopRollup](t, rollupPath)

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			rollupLoop(ctx, RollupInterval, hopsPath, dishPath, handoverPath, rollupLog, rollupPath)

			if time.Now().Truncate(time.Hour) != thisHour {
				t.Skip("the hour turned over mid-test")
			}
			lines := prReadLog[HopRollup](t, rollupPath)
			var gotHours []time.Time
			for _, line := range lines {
				gotHours = append(gotHours, line.HourStart)
			}
			if len(gotHours) != len(c.wantHours) {
				t.Fatalf("rollup hours = %v, want %v", gotHours, c.wantHours)
			}
			for index := range gotHours {
				if !gotHours[index].Equal(c.wantHours[index]) {
					t.Fatalf("rollup hours = %v, want %v", gotHours, c.wantHours)
				}
			}
			if !c.checkFirst {
				return
			}

			first := lines[0]
			if first.Samples != 3 {
				t.Errorf("Samples = %d, want 3", first.Samples)
			}
			end := first.Hops[HopEndTarget]
			if end.Sent != 3 || end.Lost != 1 || end.P50Ms != 30 || end.MaxMs != 30 {
				t.Errorf("end target = %+v, want 3 sent, 1 lost, p50 and max 30", end)
			}
			if first.DishSlotSamples[14] != 1 || first.DishDropSlots[14] != 1 {
				t.Errorf("dish slot 14 = %d/%d, want 1/1", first.DishDropSlots[14], first.DishSlotSamples[14])
			}
			if first.HandoverBursts != 1 {
				t.Errorf("HandoverBursts = %d, want 1", first.HandoverBursts)
			}
			// The hour predates this test process, but a burst fired at its
			// first handover, which proves random-phase sampling.
			if first.Sampling != SamplingRandomPhase {
				t.Errorf("Sampling = %q, want %q", first.Sampling, SamplingRandomPhase)
			}
			if second := lines[1]; second.Sampling != SamplingUnknown {
				t.Errorf("hour without bursts: Sampling = %q, want %q", second.Sampling, SamplingUnknown)
			}
		})
	}
}
