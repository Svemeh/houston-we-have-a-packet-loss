package main

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"
)

// GamePingSecond is about a second of the pings sent while a game runs (gamePings.jsonl).
// rtt_ms is -1 when lost, like in handovers.jsonl.
type GamePingSecond struct {
	Timestamp time.Time `json:"timestamp"`
	OffsetsMs []int     `json:"offsets_ms"` // each ping's send time after timestamp
	RTTMs     []float64 `json:"rtt_ms"`
}

func (second GamePingSecond) SampleTime() time.Time { return second.Timestamp }

type gamePing struct {
	sent  time.Time
	rttMs float64
	lost  bool
}

// GamePinger pings HopEndTarget every GamePingInterval while playing says a game runs.
type GamePinger struct {
	playing func() bool
	ping    func(ctx context.Context, timeout time.Duration) PingSample
	emit    func([]gamePing) // one batch at a time, in the order they were sent
}

type gamePingBatch struct {
	pings    []gamePing
	sent     int
	inFlight sync.WaitGroup
}

// Run pings until ctx ends. The batch still in flight then is dropped.
func (pinger *GamePinger) Run(ctx context.Context) {
	batches := make(chan *gamePingBatch, 8)
	var emitter sync.WaitGroup
	emitter.Go(func() {
		for batch := range batches {
			batch.inFlight.Wait()
			if ctx.Err() == nil {
				pinger.emit(batch.pings[:batch.sent])
			}
		}
	})
	defer emitter.Wait()
	defer close(batches)

	ticker := time.NewTicker(GamePingInterval)
	defer ticker.Stop()
	var batch *gamePingBatch
	for {
		select {
		case <-ctx.Done():
			if batch != nil {
				batch.inFlight.Wait()
			}
			return
		case <-ticker.C:
		}
		if pinger.playing() {
			if batch == nil {
				batch = &gamePingBatch{pings: make([]gamePing, GamePingBatch)}
			}
			result := &batch.pings[batch.sent]
			batch.sent++
			batch.inFlight.Go(func() {
				echo := pinger.ping(ctx, GamePingTimeout)
				*result = gamePing{sent: echo.Timestamp, rttMs: echo.RTTMs, lost: echo.Lost}
			})
		}
		if batch != nil && (batch.sent == GamePingBatch || !pinger.playing()) {
			batches <- batch
			batch = nil
		}
	}
}

func newGamePingSecond(pings []gamePing) GamePingSecond {
	second := GamePingSecond{
		Timestamp: pings[0].sent,
		OffsetsMs: make([]int, len(pings)),
		RTTMs:     make([]float64, len(pings)),
	}
	for i, ping := range pings {
		second.OffsetsMs[i] = int(ping.sent.Sub(second.Timestamp).Milliseconds())
		second.RTTMs[i] = math.Round(ping.rttMs*10) / 10
		if ping.lost {
			second.RTTMs[i] = -1
		}
	}
	return second
}

// GameSpike is a stretch where answers took at least GameSpikeFactor times as long as normal, or didn't come.
type GameSpike struct {
	Start      time.Time `json:"start"`
	DurationMs int       `json:"duration_ms"`
	DelayMs    int       `json:"delay_ms"` // the longest wait for an answer
	Lost       int       `json:"lost,omitempty"`
	Handover   bool      `json:"handover,omitempty"` // began at a satellite handover
	Local      bool      `json:"local,omitempty"`    // the router or dish was slow too, so it's this side of Starlink
}

func (spike GameSpike) end() time.Time {
	return spike.Start.Add(time.Duration(spike.DurationMs) * time.Millisecond)
}

// localTrouble is a hop round where the router or the dish was slow or dropped pings.
type localTrouble struct {
	at time.Time
	ms float64 // +Inf when pings were lost
}

// localTroubleIn looks for trouble this side of the dish in one hop round.
func localTroubleIn(round HopSample) (localTrouble, bool) {
	worst := 0.0
	for _, target := range HopLocalTargets {
		result, measured := round.Hops[target]
		switch {
		case !measured:
		case result.Lost || result.Dropped >= GameSpikeMinPings:
			worst = math.Inf(1)
		default:
			worst = max(worst, result.RTTMs, result.PeakMs)
		}
	}
	return localTrouble{at: round.Timestamp, ms: worst}, worst >= GameLocalSlowMs
}

// normalPing is the median of the answered pings, 0 without any.
func normalPing(pings []gamePing) float64 {
	answered := make([]float64, 0, len(pings))
	for _, ping := range pings {
		if !ping.lost {
			answered = append(answered, ping.rttMs)
		}
	}
	if len(answered) == 0 {
		return 0
	}
	slices.Sort(answered)
	return answered[len(answered)/2]
}

// detectGameSpikes finds the spikes in pings, oldest first. A single slow or lost ping is not a spike.
func detectGameSpikes(pings []gamePing, normalMs float64, local []localTrouble) []GameSpike {
	threshold := max(normalMs*GameSpikeFactor, GameSpikeFloorMs)
	delays := pingDelays(pings)

	var spikes []GameSpike
	var spike GameSpike
	var lastSlow time.Time
	run, longestRun := 0, 0
	flush := func() {
		if longestRun >= GameSpikeMinPings {
			spike.DurationMs = int((lastSlow.Sub(spike.Start) + GamePingInterval).Milliseconds())
			spike.Handover = atHandover(spike.Start)
			spike.Local = spike.seenLocally(local)
			spikes = append(spikes, spike)
		}
		spike, run, longestRun = GameSpike{}, 0, 0
	}
	for i, ping := range pings {
		if longestRun > 0 && ping.sent.Sub(lastSlow) > GameSpikeMerge {
			flush()
		}
		if delays[i] < threshold {
			run = 0
			continue
		}
		if longestRun == 0 {
			spike.Start = ping.sent
		}
		run++
		longestRun = max(longestRun, run)
		lastSlow = ping.sent
		spike.DelayMs = max(spike.DelayMs, int(math.Round(delays[i])))
		if ping.lost {
			spike.Lost++
		}
	}
	flush()
	return spikes
}

// pingDelays is how long each ping waited for an answer. A lost one waited until a later ping was answered,
// or until the pings stopped.
func pingDelays(pings []gamePing) []float64 {
	delays := make([]float64, len(pings))
	var nextAnswer time.Time
	answered := false
	for i := len(pings) - 1; i >= 0; i-- {
		ping := pings[i]
		if i == len(pings)-1 || pings[i+1].sent.Sub(ping.sent) > GameSpikeMerge {
			nextAnswer, answered = ping.sent.Add(GamePingInterval), false
		}
		if ping.lost {
			delays[i] = float64(nextAnswer.Sub(ping.sent)) / float64(time.Millisecond)
			continue
		}
		delays[i] = ping.rttMs
		answer := ping.sent.Add(time.Duration(ping.rttMs * float64(time.Millisecond)))
		if !answered || answer.Before(nextAnswer) {
			nextAnswer, answered = answer, true
		}
	}
	return delays
}

func atHandover(t time.Time) bool {
	boundary := nextHandoverBoundary(t.Add(-GameHandoverMargin))
	return !boundary.After(t.Add(GameHandoverMargin))
}

// seenLocally tells whether the router or the dish had trouble at least half as bad at the same time.
// A hop round covers about the second that ends 0.4 s after its timestamp.
func (spike GameSpike) seenLocally(local []localTrouble) bool {
	from, to := spike.Start.Add(-500*time.Millisecond), spike.end().Add(700*time.Millisecond)
	for _, trouble := range local {
		if trouble.at.After(from) && trouble.at.Before(to) && trouble.ms >= float64(spike.DelayMs)/2 {
			return true
		}
	}
	return false
}

// worstSpike finds the longest wait among the spikes going on in the lookback before at.
func worstSpike(spikes []GameSpike, at time.Time, lookback time.Duration) int {
	worst := -1
	for i, spike := range spikes {
		if spike.Start.After(at) || spike.end().Before(at.Add(-lookback)) {
			continue
		}
		if worst < 0 || spike.DelayMs >= spikes[worst].DelayMs {
			worst = i
		}
	}
	return worst
}
