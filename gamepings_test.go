package main

import (
	"context"
	"math"
	"reflect"
	"sync/atomic"
	"testing"
	"time"
)

// gmPings is one answered ping every GamePingInterval.
func gmPings(from time.Time, length time.Duration, rttMs float64) []gamePing {
	pings := make([]gamePing, length/GamePingInterval)
	for i := range pings {
		pings[i] = gamePing{sent: from.Add(time.Duration(i) * GamePingInterval), rttMs: rttMs}
	}
	return pings
}

func gmChange(pings []gamePing, from time.Time, length time.Duration, change func(*gamePing)) {
	for i := range pings {
		if !pings[i].sent.Before(from) && pings[i].sent.Before(from.Add(length)) {
			change(&pings[i])
		}
	}
}

func gmSlow(pings []gamePing, from time.Time, length time.Duration, rttMs float64) {
	gmChange(pings, from, length, func(ping *gamePing) { ping.rttMs = rttMs })
}

func gmLose(pings []gamePing, from time.Time, length time.Duration) {
	gmChange(pings, from, length, func(ping *gamePing) { ping.rttMs, ping.lost = 0, true })
}

func TestDetectGameSpikes(t *testing.T) {
	boundary := nextHandoverBoundary(svT0)
	start := boundary.Add(-5 * time.Second)
	at := func(ms int) time.Time { return start.Add(time.Duration(ms) * time.Millisecond) }
	const ms = time.Millisecond

	cases := []struct {
		name   string
		normal float64
		change func(pings []gamePing)
		local  []localTrouble
		want   []GameSpike
	}{
		{"steady", 40, func([]gamePing) {}, nil, nil},
		{"one slow ping", 40, func(p []gamePing) { gmSlow(p, at(1000), 50*ms, 300) }, nil, nil},
		{"one lost ping", 40, func(p []gamePing) { gmLose(p, at(1000), 50*ms) }, nil, nil},
		{"just under double", 40, func(p []gamePing) { gmSlow(p, at(1000), 500*ms, 79) }, nil, nil},
		{"double", 40, func(p []gamePing) { gmSlow(p, at(1000), 500*ms, 80) }, nil,
			[]GameSpike{{Start: at(1000), DurationMs: 500, DelayMs: 80}}},
		{"double a fast line is still fine", 10, func(p []gamePing) { gmSlow(p, at(1000), 500*ms, 30) }, nil, nil},
		{"a good ping in between doesn't split it", 40, func(p []gamePing) {
			gmSlow(p, at(1000), 200*ms, 150)
			gmSlow(p, at(1400), 200*ms, 250)
		}, nil, []GameSpike{{Start: at(1000), DurationMs: 600, DelayMs: 250}}},
		{"far apart are two", 40, func(p []gamePing) {
			gmSlow(p, at(1000), 200*ms, 150)
			gmSlow(p, at(2000), 200*ms, 250)
		}, nil, []GameSpike{{Start: at(1000), DurationMs: 200, DelayMs: 150}, {Start: at(2000), DurationMs: 200, DelayMs: 250}}},
		{"no answers for a second and a half", 40, func(p []gamePing) { gmLose(p, at(1000), 1500*ms) }, nil,
			[]GameSpike{{Start: at(1000), DurationMs: 1500, DelayMs: 1540, Lost: 30}}},
		{"still down at the end", 40, func(p []gamePing) { gmLose(p, at(9000), time.Minute) }, nil,
			[]GameSpike{{Start: at(9000), DurationMs: 950, DelayMs: 1000, Lost: 19}}},
		{"at a handover", 40, func(p []gamePing) { // the link pauses for 120 ms and then answers everything at once
			gmChange(p, boundary.Add(-100*ms), 120*ms, func(ping *gamePing) {
				ping.rttMs = 40 + float64(boundary.Add(20*ms).Sub(ping.sent).Milliseconds())
			})
		}, nil, []GameSpike{{Start: boundary.Add(-100 * ms), DurationMs: 100, DelayMs: 160, Handover: true}}},
		{"router slow too", 40, func(p []gamePing) { gmSlow(p, at(1000), 300*ms, 200) }, []localTrouble{{at(1200), 150}},
			[]GameSpike{{Start: at(1000), DurationMs: 300, DelayMs: 200, Local: true}}},
		{"router only a bit slow", 40, func(p []gamePing) { gmSlow(p, at(1000), 300*ms, 200) }, []localTrouble{{at(1200), 30}},
			[]GameSpike{{Start: at(1000), DurationMs: 300, DelayMs: 200}}},
		{"router slow at another time", 40, func(p []gamePing) { gmSlow(p, at(1000), 300*ms, 200) }, []localTrouble{{at(4000), math.Inf(1)}},
			[]GameSpike{{Start: at(1000), DurationMs: 300, DelayMs: 200}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pings := gmPings(start, 10*time.Second, c.normal)
			c.change(pings)
			if normal := normalPing(pings); normal != c.normal {
				t.Errorf("normal ping %v, want %v", normal, c.normal)
			}
			if got := detectGameSpikes(pings, c.normal, c.local); !reflect.DeepEqual(got, c.want) {
				t.Errorf("spikes %+v\nwant   %+v", got, c.want)
			}
		})
	}
}

func TestGameSpikesIgnoreGapsInTheMeasurement(t *testing.T) {
	pings := append(gmPings(svT0, 2*time.Second, 40), gmPings(svT0.Add(time.Minute), 2*time.Second, 40)...)
	gmLose(pings, svT0.Add(1950*time.Millisecond), 50*time.Millisecond)
	gmLose(pings, svT0.Add(time.Minute), 50*time.Millisecond)
	if got := detectGameSpikes(pings, 40, nil); got != nil {
		t.Errorf("spikes %+v, want none across the gap", got)
	}
	if got := normalPing(nil); got != 0 {
		t.Errorf("normal ping of nothing: %v", got)
	}
}

func TestLocalTroubleIn(t *testing.T) {
	for _, c := range []struct {
		name  string
		dish  HopResult
		want  float64
		found bool
	}{
		{"fine", HopResult{RTTMs: 1, PeakMs: 9, Sent: 20}, 9, false},
		{"one dropped", HopResult{RTTMs: 1, PeakMs: 2, Sent: 20, Dropped: 1}, 2, false},
		{"slow peak", HopResult{RTTMs: 1, PeakMs: 120, Sent: 20}, 120, true},
		{"two dropped", HopResult{RTTMs: 1, PeakMs: 2, Sent: 20, Dropped: 2}, math.Inf(1), true},
		{"lost", HopResult{Lost: true}, math.Inf(1), true},
	} {
		got, found := localTroubleIn(HopSample{Timestamp: svT0, Hops: map[string]HopResult{DishHopTarget: c.dish, HopEndTarget: {Lost: true}}})
		if found != c.found || got.ms != c.want || !got.at.Equal(svT0) {
			t.Errorf("%s: %+v %v, want %v %v", c.name, got, found, c.want, c.found)
		}
	}
}

func TestNewGamePingSecond(t *testing.T) {
	got := newGamePingSecond([]gamePing{{sent: svT0, rttMs: 38.26}, {sent: svT0.Add(51 * time.Millisecond), lost: true}})
	want := GamePingSecond{Timestamp: svT0, OffsetsMs: []int{0, 51}, RTTMs: []float64{38.3, -1}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestGamePingerPingsOnlyWhilePlayingAndInOrder(t *testing.T) {
	var playing atomic.Bool
	var sent, emitted atomic.Int64
	batches := make(chan []gamePing, 100)
	pinger := &GamePinger{
		playing: playing.Load,
		ping: func(ctx context.Context, _ time.Duration) PingSample {
			sample := PingSample{Timestamp: time.Now(), RTTMs: 1}
			if sent.Add(1) == 3 { // a slow one must not let the next batch overtake
				sleepContext(ctx, 1500*time.Millisecond)
				sample.Lost = true
			}
			return sample
		},
		emit: func(pings []gamePing) { emitted.Add(int64(len(pings))); batches <- pings },
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); pinger.Run(ctx) }()

	time.Sleep(4 * GamePingInterval)
	if got := sent.Load(); got != 0 {
		t.Errorf("%d pings before the game started", got)
	}
	playing.Store(true)
	prEventually(t, "more than one batch", func() bool { return sent.Load() > GamePingBatch+5 })
	playing.Store(false)
	prEventually(t, "every ping to come out", func() bool { return emitted.Load() > GamePingBatch && emitted.Load() == sent.Load() })
	cancel()
	<-done
	close(batches)

	var last time.Time
	lost := 0
	for batch := range batches {
		for _, ping := range batch {
			if ping.sent.Before(last.Add(-GamePingInterval / 2)) {
				t.Errorf("ping at %v came out after one at %v", ping.sent, last)
			}
			last = ping.sent
			if ping.lost {
				lost++
			}
		}
	}
	if lost != 1 {
		t.Errorf("%d lost, want 1", lost)
	}
}
