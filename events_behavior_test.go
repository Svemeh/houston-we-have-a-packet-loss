package main

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// svSecond is svT0 plus whole seconds.
func svSecond(second int) time.Time { return svT0.Add(time.Duration(second) * time.Second) }

// svRounds builds one round per second from svT0, every target answering in baselineMs,
// then applies the per-second overrides.
func svRounds(count int, baselineMs float64, overrides map[int]HopSample) []HopSample {
	rounds := make([]HopSample, count)
	for second := range rounds {
		if override, ok := overrides[second]; ok {
			override.Timestamp = svSecond(second)
			rounds[second] = override
			continue
		}
		rounds[second] = svHop(svSecond(second), baselineMs)
	}
	return rounds
}

func svLost(targets ...string) HopSample { return svHop(time.Time{}, 40, targets...) }
func svSlow(rttMs float64) HopSample     { return svHop(time.Time{}, rttMs) }

func svLoss(second int, durationS float64, scope string, lost int) Incident {
	return Incident{Start: svSecond(second), DurationS: durationS, Kind: IncidentLoss, SlotSecond: second % 15, Scope: scope, LostCount: lost}
}

func svLatency(second int, durationS, peak float64) Incident {
	return Incident{Start: svSecond(second), DurationS: durationS, Kind: IncidentLatency, SlotSecond: second % 15, PeakRTTMs: peak}
}

func TestDetectIncidents(t *testing.T) {
	endOnlyDish := HopSample{Hops: map[string]HopResult{DishHopTarget: {Lost: true}}}
	cases := []struct {
		name    string
		samples []HopSample
		outages []DishOutage
		limit   int
		want    []Incident
	}{
		{name: "nothing", want: nil},
		{name: "a quiet link", samples: svRounds(20, 40, nil), want: nil},
		{name: "one lost second on the end target", samples: svRounds(5, 40, map[int]HopSample{3: svLost(HopEndTarget)}),
			want: []Incident{svLoss(3, 1, ScopeCloudflare, 1)}},
		{name: "the dish lost it too", samples: svRounds(5, 40, map[int]HopSample{3: svLost(HopEndTarget, DishHopTarget)}),
			want: []Incident{svLoss(3, 1, ScopeLocal, 1)}},
		{name: "the control target lost it too", samples: svRounds(5, 40, map[int]HopSample{3: svLost(HopEndTarget, HopControlTarget)}),
			want: []Incident{svLoss(3, 1, ScopeUpstream, 1)}},
		{name: "local beats upstream in one second", samples: svRounds(5, 40, map[int]HopSample{3: svLost(HopEndTarget, HopControlTarget, DishHopTarget)}),
			want: []Incident{svLoss(3, 1, ScopeLocal, 1)}},
		{name: "loss elsewhere with the end target answering is no incident", samples: svRounds(5, 40, map[int]HopSample{2: svLost(DishHopTarget, HopControlTarget)}),
			want: nil},
		{name: "a round without the end target is no incident", samples: svRounds(5, 40, map[int]HopSample{2: endOnlyDish}),
			want: nil},
		{name: "two answered seconds stay inside one burst", samples: svRounds(6, 40, map[int]HopSample{0: svLost(HopEndTarget), 3: svLost(HopEndTarget)}),
			want: []Incident{svLoss(0, 4, ScopeCloudflare, 2)}},
		{name: "three answered seconds split the burst", samples: svRounds(6, 40, map[int]HopSample{0: svLost(HopEndTarget), 4: svLost(HopEndTarget)}),
			want: []Incident{svLoss(4, 1, ScopeCloudflare, 1), svLoss(0, 1, ScopeCloudflare, 1)}},
		{name: "an unmeasured round counts as answered for the gap", samples: svRounds(6, 40, map[int]HopSample{0: svLost(HopEndTarget), 1: endOnlyDish, 2: endOnlyDish, 3: endOnlyDish, 4: svLost(HopEndTarget)}),
			want: []Incident{svLoss(4, 1, ScopeCloudflare, 1), svLoss(0, 1, ScopeCloudflare, 1)}},
		{name: "majority scope wins", samples: svRounds(5, 40, map[int]HopSample{
			0: svLost(HopEndTarget, DishHopTarget), 1: svLost(HopEndTarget, HopControlTarget), 2: svLost(HopEndTarget, HopControlTarget)}),
			want: []Incident{svLoss(0, 3, ScopeUpstream, 3)}},
		{name: "a local/upstream tie goes local", samples: svRounds(4, 40, map[int]HopSample{
			0: svLost(HopEndTarget, HopControlTarget), 1: svLost(HopEndTarget, DishHopTarget)}),
			want: []Incident{svLoss(0, 2, ScopeLocal, 2)}},
		{name: "an upstream/cloudflare tie goes upstream", samples: svRounds(4, 40, map[int]HopSample{
			0: svLost(HopEndTarget), 1: svLost(HopEndTarget, HopControlTarget)}),
			want: []Incident{svLoss(0, 2, ScopeUpstream, 2)}},
		{name: "a burst running to the end of the window", samples: svRounds(4, 40, map[int]HopSample{2: svLost(HopEndTarget), 3: svLost(HopEndTarget)}),
			want: []Incident{svLoss(2, 2, ScopeCloudflare, 2)}},
		{name: "consecutive slow seconds are one spike", samples: svRounds(14, 40, map[int]HopSample{10: svSlow(150), 11: svSlow(200)}),
			want: []Incident{svLatency(10, 2, 200)}},
		{name: "a spike running to the end of the window", samples: svRounds(12, 40, map[int]HopSample{11: svSlow(300)}),
			want: []Incident{svLatency(11, 1, 300)}},
		// Median 50 ms: threshold 150 ms, and the threshold itself isn't a spike.
		{name: "three times the median", samples: svRounds(12, 50, map[int]HopSample{3: svSlow(150), 6: svSlow(151)}),
			want: []Incident{svLatency(6, 1, 151)}},
		// Median 80 ms: threshold 240 ms.
		{name: "a slow baseline raises the threshold", samples: svRounds(12, 80, map[int]HopSample{3: svSlow(200), 6: svSlow(241)}),
			want: []Incident{svLatency(6, 1, 241)}},
		{name: "the median, not the fastest reply, sets the threshold", samples: svRounds(12, 80, map[int]HopSample{0: svSlow(20), 1: svSlow(20), 6: svSlow(200), 9: svSlow(241)}),
			want: []Incident{svLatency(9, 1, 241)}},
		// Median 10 ms: 30 ms is under the floor, so the threshold is 100 ms.
		{name: "the floor", samples: svRounds(12, 10, map[int]HopSample{2: svSlow(99), 4: svSlow(100), 6: svSlow(101)}),
			want: []Incident{svLatency(6, 1, 101)}},
		{name: "a lost second breaks a spike in two", samples: svRounds(12, 40, map[int]HopSample{4: svSlow(150), 5: svLost(HopEndTarget), 6: svSlow(160)}),
			want: []Incident{svLatency(6, 1, 160), svLoss(5, 1, ScopeCloudflare, 1), svLatency(4, 1, 150)}},
		{name: "lost seconds don't count toward the median", samples: svRounds(9, 60, map[int]HopSample{0: svLost(HopEndTarget), 1: svLost(HopEndTarget), 2: svLost(HopEndTarget), 3: svLost(HopEndTarget), 7: svSlow(170)}),
			// Answered: 60 x4 and 170, so the median is 60 and the threshold 180.
			want: []Incident{svLoss(0, 4, ScopeCloudflare, 4)}},
		{name: "everything lost", samples: svRounds(3, 40, map[int]HopSample{0: svLost(HopEndTarget), 1: svLost(HopEndTarget), 2: svLost(HopEndTarget)}),
			want: []Incident{svLoss(0, 3, ScopeCloudflare, 3)}},
		{name: "outages are listed with their cause", samples: nil,
			outages: []DishOutage{{Start: svSecond(47), DurationS: 2.5, Cause: "OBSTRUCTED"}, {Start: svSecond(100), DurationS: 9, Cause: "NO_SCHEDULE", DidSwitch: true}},
			want: []Incident{
				{Start: svSecond(100), DurationS: 9, Kind: IncidentOutage, SlotSecond: 10, Cause: "NO_SCHEDULE"},
				{Start: svSecond(47), DurationS: 2.5, Kind: IncidentOutage, SlotSecond: 2, Cause: "OBSTRUCTED"},
			}},
		{name: "newest first across kinds, capped", limit: 2,
			samples: svRounds(30, 40, map[int]HopSample{5: svLost(HopEndTarget), 20: svSlow(400)}),
			outages: []DishOutage{{Start: svSecond(12), DurationS: 1, Cause: "BOOT"}},
			want:    []Incident{svLatency(20, 1, 400), {Start: svSecond(12), DurationS: 1, Kind: IncidentOutage, SlotSecond: 12, Cause: "BOOT"}}},
		{name: "limit 0 keeps everything",
			samples: svRounds(30, 40, map[int]HopSample{5: svLost(HopEndTarget), 20: svSlow(400)}),
			outages: []DishOutage{{Start: svSecond(12), DurationS: 1, Cause: "BOOT"}},
			want:    []Incident{svLatency(20, 1, 400), {Start: svSecond(12), DurationS: 1, Kind: IncidentOutage, SlotSecond: 12, Cause: "BOOT"}, svLoss(5, 1, ScopeCloudflare, 1)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := DetectIncidents(c.samples, c.outages, c.limit)
			if len(got) == 0 && len(c.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got\n %+v\nwant\n %+v", got, c.want)
			}
		})
	}
}

func TestIncidentWireShape(t *testing.T) {
	cases := []struct {
		incident Incident
		want     string
	}{
		{svLoss(3, 1, ScopeLocal, 1), `{"start":"2026-10-31T11:00:03Z","duration_s":1,"kind":"loss","slot_second":3,"scope":"local","lost_count":1}`},
		{svLatency(16, 2.5, 180.25), `{"start":"2026-10-31T11:00:16Z","duration_s":2.5,"kind":"latency","slot_second":1,"peak_rtt_ms":180.25}`},
		{Incident{Start: svSecond(0), DurationS: 4, Kind: IncidentOutage, Cause: "OBSTRUCTED"}, `{"start":"2026-10-31T11:00:00Z","duration_s":4,"kind":"outage","slot_second":0,"cause":"OBSTRUCTED"}`},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.incident)
		if err != nil || string(raw) != c.want {
			t.Errorf("got %s (%v), want %s", raw, err, c.want)
		}
		if !c.incident.SampleTime().Equal(c.incident.Start) {
			t.Errorf("SampleTime %v, want Start %v", c.incident.SampleTime(), c.incident.Start)
		}
	}
}
