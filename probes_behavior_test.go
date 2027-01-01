package main

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

func TestPingSampleFrom(t *testing.T) {
	at := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	up := true
	round := HopSample{Timestamp: at, Hops: map[string]HopResult{
		"answered": {RTTMs: 31.5},
		"lost":     {Lost: true, Error: "timeout"},
		"fast":     {RTTMs: 4, Sent: 20, Dropped: 3, PoPUp: &up},
	}}
	cases := []struct {
		target       string
		want         PingSample
		wantMeasured bool
	}{
		{"answered", PingSample{Timestamp: at, Target: "answered", RTTMs: 31.5}, true},
		{"lost", PingSample{Timestamp: at, Target: "lost", Lost: true, Error: "timeout"}, true},
		// Fast-probe counts and the paired PoP answer stay in the hop log;
		// the ping view only carries the echo itself.
		{"fast", PingSample{Timestamp: at, Target: "fast", RTTMs: 4}, true},
		{"absent", PingSample{}, false},
	}
	for _, c := range cases {
		t.Run(c.target, func(t *testing.T) {
			got, measured := pingSampleFrom(round, c.target)
			if measured != c.wantMeasured || !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v %v, want %+v %v", got, measured, c.want, c.wantMeasured)
			}
		})
	}
}

func TestPingSamplesFromEmpty(t *testing.T) {
	got := pingSamplesFrom(nil, HopEndTarget)
	if got == nil || len(got) != 0 {
		t.Errorf("got %#v, want an empty non-nil slice (it is served as JSON [])", got)
	}
}

func TestDownsamplePingEdges(t *testing.T) {
	start := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	at := func(second int) time.Time { return start.Add(time.Duration(second) * time.Second) }
	four := []PingSample{{Timestamp: at(0), RTTMs: 10}, {Timestamp: at(1), Lost: true}, {Timestamp: at(2), RTTMs: 30}, {Timestamp: at(3), RTTMs: 20}}

	cases := []struct {
		name        string
		samples     []PingSample
		windowEnd   time.Time
		maxPoints   int
		wantBuckets []PingBucket
		wantWidth   time.Duration
	}{
		{"no samples", nil, at(4), 2, []PingBucket{}, PingInterval},
		{
			"no limit keeps one bucket per sample", four, at(4), 0,
			[]PingBucket{{at(0), 10, 1, 0}, {at(1), 0, 1, 1}, {at(2), 30, 1, 0}, {at(3), 20, 1, 0}}, PingInterval,
		},
		{
			"exactly maxPoints samples are not merged", four, at(4), 4,
			[]PingBucket{{at(0), 10, 1, 0}, {at(1), 0, 1, 1}, {at(2), 30, 1, 0}, {at(3), 20, 1, 0}}, PingInterval,
		},
		{
			"an empty window cannot be divided", four, start, 2,
			[]PingBucket{{at(0), 10, 1, 0}, {at(1), 0, 1, 1}, {at(2), 30, 1, 0}, {at(3), 20, 1, 0}}, PingInterval,
		},
		{
			"two buckets keep the peak and count loss", four, at(4), 2,
			[]PingBucket{{at(0), 10, 2, 1}, {at(2), 30, 2, 0}}, 2 * time.Second,
		},
		{
			"an all-lost bucket has no RTT", []PingSample{{Timestamp: at(0), Lost: true}, {Timestamp: at(1), Lost: true}, {Timestamp: at(2), RTTMs: 5}}, at(4), 2,
			[]PingBucket{{at(0), 0, 2, 2}, {at(2), 5, 1, 0}}, 2 * time.Second,
		},
		{
			"a silent stretch stays a gap", []PingSample{{Timestamp: at(0), RTTMs: 1}, {Timestamp: at(1), RTTMs: 2}, {Timestamp: at(7), RTTMs: 3}}, at(8), 2,
			[]PingBucket{{at(0), 2, 2, 0}, {at(7), 3, 1, 0}}, 4 * time.Second,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buckets, width := DownsamplePing(c.samples, start, c.windowEnd, c.maxPoints)
			if !reflect.DeepEqual(buckets, c.wantBuckets) || width != c.wantWidth {
				t.Errorf("got %+v width %v, want %+v width %v", buckets, width, c.wantBuckets, c.wantWidth)
			}
		})
	}
}

// prHopSource is a fake hop log.
type prHopSource struct {
	rounds []HopSample
	err    error
	query  SampleQuery
}

func (source *prHopSource) Samples(_ context.Context, query SampleQuery) ([]HopSample, error) {
	source.query = query
	return source.rounds, source.err
}

func TestHopTargetSourcePassesQueryAndErrors(t *testing.T) {
	at := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	query := SampleQuery{Since: at.Add(-time.Hour)}

	failing := &prHopSource{err: errors.New("disk gone")}
	if samples, err := (hopTargetSource{hops: failing, target: HopEndTarget}).Samples(context.Background(), query); err == nil || samples != nil {
		t.Errorf("got %v, %v; want the hop log's error and no samples", samples, err)
	}
	if !reflect.DeepEqual(failing.query, query) {
		t.Errorf("hop log got query %+v, want %+v", failing.query, query)
	}

	rounds := &prHopSource{rounds: []HopSample{
		{Timestamp: at, Hops: map[string]HopResult{"8.8.8.8": {RTTMs: 20}}},
		{Timestamp: at.Add(time.Second), Hops: map[string]HopResult{HopEndTarget: {RTTMs: 9}}},
	}}
	samples, err := (hopTargetSource{hops: rounds, target: HopEndTarget}).Samples(context.Background(), query)
	if err != nil || len(samples) != 1 || samples[0].RTTMs != 9 || !samples[0].Timestamp.Equal(at.Add(time.Second)) {
		t.Errorf("got %+v, %v; want only the end target's round", samples, err)
	}
}

func TestPingWithinReportsAnUnresolvableTarget(t *testing.T) {
	// An empty address fails in resolve, before any socket is opened.
	before := time.Now()
	sample := NewPinger("").PingWithin(context.Background(), time.Second)
	if !sample.Lost || sample.Error == "" || sample.Target != "" || sample.RTTMs != 0 {
		t.Errorf("got %+v, want a lost sample carrying the error", sample)
	}
	if sample.Timestamp.Before(before) {
		t.Errorf("Timestamp %v is before the call", sample.Timestamp)
	}
	if once := NewPinger("").PingOnce(context.Background()); !once.Lost || once.Error == "" {
		t.Errorf("PingOnce got %+v, want the same failure", once)
	}
}

func TestMustParseCIDR(t *testing.T) {
	network := mustParseCIDR("10.1.2.3/8")
	if network.String() != "10.0.0.0/8" {
		t.Errorf("got %v, want 10.0.0.0/8", network)
	}
	defer func() {
		if recover() == nil {
			t.Error("an invalid CIDR did not panic")
		}
	}()
	mustParseCIDR("10.0.0.0/33")
}

func TestPopProberRediscoveryRequestsCoalesce(t *testing.T) {
	prober := NewPopProber()
	prober.requestRediscovery()
	prober.requestRediscovery() // must not block while one is pending
	pending := 0
	for {
		select {
		case <-prober.rediscover:
			pending++
			continue
		default:
		}
		break
	}
	if pending != 1 {
		t.Errorf("pending rediscoveries = %d, want 1", pending)
	}
}

func TestNewPopProber(t *testing.T) {
	first, second := NewPopProber(), NewPopProber()
	if first.Gateway() != "" {
		t.Errorf("Gateway() = %q before discovery, want empty", first.Gateway())
	}
	if !first.target.Equal(net.ParseIP(PopTarget)) {
		t.Errorf("target %v, want %v", first.target, PopTarget)
	}
	if len(first.token) != 8 || reflect.DeepEqual(first.token, second.token) {
		t.Errorf("tokens %x and %x, want two distinct 8-byte tokens", first.token, second.token)
	}
}

func TestAddrIP(t *testing.T) {
	ip := net.ParseIP("100.64.0.1")
	cases := []struct {
		name string
		addr net.Addr
		want net.IP
	}{
		{"udp", &net.UDPAddr{IP: ip, Port: 7}, ip},
		{"ip", &net.IPAddr{IP: ip}, ip},
		{"tcp is not a ping peer", &net.TCPAddr{IP: ip}, nil},
		{"nil", nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := addrIP(c.addr); !got.Equal(c.want) || (c.want == nil && got != nil) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestQuotesOurEchoHeaderEdges(t *testing.T) {
	target := net.ParseIP("1.1.1.1").To4()
	shortIHL := quotedEcho(target, 5, 20)
	shortIHL[0] = 0x44 // header length 16: impossible
	cases := []struct {
		name   string
		quoted []byte
		want   bool
	}{
		{"header length under 20", shortIHL, false},
		{"options header with the echo cut off", quotedEcho(target, 5, 24)[:30], false},
		{"exactly 20 bytes, no echo", quotedEcho(target, 5, 20)[:20], false},
		{"19 bytes", quotedEcho(target, 5, 20)[:19], false},
		{"largest IP header", quotedEcho(target, 5, 60), true},
		{"16-byte target form still matches", quotedEcho(target, 5, 20), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			checkTarget := target
			if c.name == "16-byte target form still matches" {
				checkTarget = net.ParseIP("1.1.1.1")
			}
			if got := quotesOurEcho(c.quoted, checkTarget, 5); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestIsOurEcho(t *testing.T) {
	echo := func(kind byte, seq int) []byte { return []byte{kind, 0, 0, 0, 0, 0, byte(seq >> 8), byte(seq)} }
	cases := []struct {
		name string
		echo []byte
		seq  int
		want bool
	}{
		{"match", echo(8, 0x1234), 0x1234, true},
		{"top sequence number", echo(8, 0xffff), 0xffff, true},
		{"echo reply is not our request", echo(0, 7), 7, false},
		{"other sequence", echo(8, 7), 8, false},
		{"seven bytes", echo(8, 7)[:7], 7, false},
		{"empty", nil, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isOurEcho(c.echo, c.seq); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestPairDone(t *testing.T) {
	cases := []struct {
		name   string
		ttl    int
		result pairResult
		want   bool
	}{
		{"nothing yet", 2, pairResult{}, false},
		{"echo without the pop answer", 2, pairResult{echoAnswered: true}, false},
		{"pop without the echo", 2, pairResult{popAnswered: true}, false},
		{"both", 2, pairResult{echoAnswered: true, popAnswered: true}, true},
		{"echo and a wrong hop", 2, pairResult{echoAnswered: true, popWrongHop: true}, true},
		{"no pop probe: the echo is enough", 0, pairResult{echoAnswered: true}, true},
		{"no pop probe and no echo", 0, pairResult{}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := pairDone(c.result, pairRequest{ttl: c.ttl}); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestClassifyPairReplyGaps(t *testing.T) {
	target := net.ParseIP("1.1.1.1").To4()
	token := []byte("tok12345")
	request := pairRequest{target: target, ttl: 2, popSeq: 10, echoSeq: 11, token: token}
	marshal := func(message icmp.Message) []byte {
		data, err := message.Marshal(nil)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	gateway := net.ParseIP("100.64.0.1")
	cases := []struct {
		name    string
		message []byte
		from    net.IP
		want    int
	}{
		{"top of the PoP range", marshal(icmp.Message{Type: ipv4.ICMPTypeTimeExceeded, Body: &icmp.TimeExceeded{Data: quotedEcho(target, 10, 20)}}), net.ParseIP("100.127.255.254"), pairReplyPoP},
		{"just past the PoP range", marshal(icmp.Message{Type: ipv4.ICMPTypeTimeExceeded, Body: &icmp.TimeExceeded{Data: quotedEcho(target, 10, 20)}}), net.ParseIP("100.128.0.1"), pairReplyWrongHop},
		{"time exceeded for another target", marshal(icmp.Message{Type: ipv4.ICMPTypeTimeExceeded, Body: &icmp.TimeExceeded{Data: quotedEcho(net.ParseIP("8.8.8.8"), 10, 20)}}), gateway, pairReplyNone},
		{"unreachable quoting our pop probe", marshal(icmp.Message{Type: ipv4.ICMPTypeDestinationUnreachable, Body: &icmp.DstUnreach{Data: quotedEcho(target, 10, 20)}}), gateway, pairReplyNone},
		{"an echo request is not a reply", marshal(icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{Seq: 11, Data: token}}), target, pairReplyNone},
		{"echo reply from the 16-byte target form", marshal(icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{Seq: 11, Data: token}}), net.ParseIP("1.1.1.1"), pairReplyEcho},
		{"echo reply with a truncated token", marshal(icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{Seq: 11, Data: token[:4]}}), target, pairReplyNone},
		{"empty message", nil, target, pairReplyNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := classifyPairReply(c.message, c.from, request); got != c.want {
				t.Errorf("got %d, want %d", got, c.want)
			}
		})
	}
}

func TestPingPairRejectsNonIPv4Targets(t *testing.T) {
	prober := NewPopProber()
	for _, target := range []string{"router.lan", "", "fe80::1"} {
		t.Run(target, func(t *testing.T) {
			sample, err := prober.PingPair(context.Background(), target)
			if err == nil {
				t.Fatal("want an error")
			}
			if sample.Target != target || sample.Lost || sample.PoPUp != nil {
				t.Errorf("got %+v, want just the target and timestamp", sample)
			}
		})
	}
}

func TestEchoPacketIsOurEcho(t *testing.T) {
	prober := NewPopProber()
	packet, err := prober.echoPacket(0x0102, []byte("data"))
	if err != nil {
		t.Fatal(err)
	}
	message, err := icmp.ParseMessage(1, packet)
	if err != nil {
		t.Fatal(err)
	}
	echo, ok := message.Body.(*icmp.Echo)
	if message.Type != ipv4.ICMPTypeEcho || !ok || echo.ID != prober.id || echo.Seq != 0x0102 || string(echo.Data) != "data" {
		t.Errorf("got %+v %+v, want an echo request with seq 0x0102", message, message.Body)
	}
	if !isOurEcho(packet, 0x0102) {
		t.Error("the packet a PoP would quote back is not recognised as ours")
	}
}

// prProbe is a hopProbe with a fixed answer.
type prProbe struct {
	sample PingSample
	calls  int
	mutex  sync.Mutex
}

func (probe *prProbe) PingOnce(context.Context) PingSample {
	probe.mutex.Lock()
	probe.calls++
	probe.mutex.Unlock()
	return probe.sample
}

func TestPairedPingerFallsBackAndHonoursCancel(t *testing.T) {
	t.Run("a target PingPair cannot take goes to the fallback", func(t *testing.T) {
		fallback := &prProbe{sample: PingSample{Target: "router.lan", RTTMs: 3}}
		paired := &PairedPinger{target: "router.lan", prober: NewPopProber(), fallback: fallback}
		if got := paired.PingOnce(context.Background()); got.RTTMs != 3 || fallback.calls != 1 {
			t.Errorf("got %+v after %d fallback calls, want the fallback's sample", got, fallback.calls)
		}
	})
	t.Run("cancelled during the stagger delay", func(t *testing.T) {
		fallback := &prProbe{}
		paired := &PairedPinger{target: HopControlTarget, prober: NewPopProber(), fallback: fallback, delay: time.Hour}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		got := paired.PingOnce(ctx)
		if !got.Lost || got.Error != context.Canceled.Error() || got.Target != HopControlTarget || fallback.calls != 0 {
			t.Errorf("got %+v, %d fallback calls; want a lost sample with the cancel error", got, fallback.calls)
		}
	})
}

// prBarrierProbe answers only once every probe in its group is in flight, so
// PingAll hangs (and the probe reports it) unless it pings them all at once.
type prBarrierProbe struct {
	sample  PingSample
	arrived *sync.WaitGroup
	allIn   chan struct{}
}

func (probe *prBarrierProbe) PingOnce(context.Context) PingSample {
	probe.arrived.Done()
	select {
	case <-probe.allIn:
		return probe.sample
	case <-time.After(2 * time.Second):
		return PingSample{Target: probe.sample.Target, Error: "pinged one at a time"}
	}
}

func TestHopPingerPingAll(t *testing.T) {
	up := true
	samples := []PingSample{
		{Target: "192.168.1.1", RTTMs: 1.5},
		{Target: HopEndTarget, Lost: true, Error: "timeout", PoPUp: &up},
		{Target: DishHopTarget, RTTMs: 2, Sent: 20, Dropped: 1},
		{Target: PopHopKey, Lost: true, Error: popWrongHop}, // wrong hop: not the PoP, left out
	}
	var arrived sync.WaitGroup
	arrived.Add(len(samples))
	allIn := make(chan struct{})
	go func() {
		arrived.Wait()
		close(allIn)
	}()
	var pingers []hopProbe
	for _, sample := range samples[:3] {
		pingers = append(pingers, &prBarrierProbe{sample: sample, arrived: &arrived, allIn: allIn})
	}
	hopPinger := &HopPinger{pingers: pingers}
	hopPinger.Add(&prBarrierProbe{sample: samples[3], arrived: &arrived, allIn: allIn})

	before := time.Now()
	round := hopPinger.PingAll(context.Background())
	want := map[string]HopResult{
		"192.168.1.1": {RTTMs: 1.5},
		HopEndTarget:  {Lost: true, Error: "timeout", PoPUp: &up},
		DishHopTarget: {RTTMs: 2, Sent: 20, Dropped: 1},
	}
	if !reflect.DeepEqual(round.Hops, want) {
		t.Errorf("Hops = %+v, want %+v", round.Hops, want)
	}
	if round.Timestamp.Before(before) || round.Timestamp.After(time.Now()) {
		t.Errorf("Timestamp %v is not the round's start", round.Timestamp)
	}
}

func TestHopPingerPingAllWithNoProbes(t *testing.T) {
	round := (&HopPinger{}).PingAll(context.Background())
	if round.Hops == nil || len(round.Hops) != 0 {
		t.Errorf("Hops = %#v, want an empty map", round.Hops)
	}
}

// prBackgroundProbe is a hopProbe with its own Run loop.
type prBackgroundProbe struct {
	prProbe
	started chan context.Context
}

func (probe *prBackgroundProbe) Run(ctx context.Context) { probe.started <- ctx }

func TestHopPingerRunStartsBackgroundProbesAndStopsOnCancel(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "hops.jsonl")
	hub := NewHub[HopSample](10)
	background := &prBackgroundProbe{started: make(chan context.Context, 1)}
	plain := &prProbe{sample: PingSample{Target: "8.8.8.8"}}
	hopPinger := &HopPinger{pingers: []hopProbe{plain, background}, hub: hub, logFile: prOpenLog[HopSample](t, logPath)}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	hopPinger.Run(ctx)

	select {
	case got := <-background.started:
		if got.Err() == nil {
			t.Error("background probe got a live context, want Run's")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("background probe's Run was never started")
	}
	if plain.calls != 0 {
		t.Errorf("a cancelled Run pinged %d times, want 0", plain.calls)
	}
	_, backfill, unsubscribe := hub.Subscribe()
	unsubscribe()
	if len(backfill) != 0 {
		t.Errorf("hub got %d rounds, want 0", len(backfill))
	}
	if lines := prReadLog[HopSample](t, logPath); len(lines) != 0 {
		t.Errorf("logged %d rounds, want 0", len(lines))
	}
}

// prWaitSettled waits until every probe FastProbe has sent has an answer.
func prWaitSettled(t *testing.T, fast *FastProbe) {
	t.Helper()
	prEventually(t, "fast probes to settle", func() bool {
		fast.mutex.Lock()
		defer fast.mutex.Unlock()
		for _, result := range fast.results {
			if !result.done {
				return false
			}
		}
		return true
	})
}

func TestFastProbeSendFeedsPingOnce(t *testing.T) {
	origin := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	clock := &fakeClock{at: origin}
	answers := map[time.Time]PingSample{
		origin.Add(prMs(-600)):  {RTTMs: 40},                      // in the window
		origin.Add(prMs(-500)):  {Lost: true},                     // lost
		origin.Add(prMs(-400)):  {RTTMs: 10},                      // in the window
		origin.Add(prMs(-300)):  {Lost: true, Error: popWrongHop}, // not the PoP: not counted
		origin.Add(prMs(-200)):  {RTTMs: 30},                      // in the window
		origin.Add(prMs(-1200)): {RTTMs: 99},                      // before the window
		origin.Add(prMs(400)):   {RTTMs: 99},                      // after the window end
	}
	var timeouts []time.Duration
	var mutex sync.Mutex
	fast := &FastProbe{
		target: PopHopKey,
		now:    clock.now,
		sleep:  clock.sleep,
	}
	for sentAt, answer := range answers {
		clock.at = sentAt
		answer := answer
		fast.probe = func(_ context.Context, timeout time.Duration) PingSample {
			mutex.Lock()
			timeouts = append(timeouts, timeout)
			mutex.Unlock()
			return answer
		}
		fast.send(context.Background())
		prWaitSettled(t, fast)
	}

	// PingOnce at origin-400ms reads probes sent in [end-1s, end) with end = start+FastProbeLead.
	clock.at = origin.Add(-FastProbeLead)
	got := fast.PingOnce(context.Background())
	want := PingSample{Timestamp: origin.Add(-FastProbeLead), Target: PopHopKey, Sent: 4, Dropped: 1, RTTMs: 30, PeakMs: 40}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for _, timeout := range timeouts {
		if timeout != FastProbeTimeout {
			t.Errorf("probe got timeout %v, want %v", timeout, FastProbeTimeout)
		}
	}
	if !clock.now().Equal(origin.Add(FastProbeTimeout + FastProbeSettle)) {
		t.Errorf("PingOnce waited until %v, want lead+timeout+settle past its start", clock.now().Sub(origin))
	}
}

func TestFastProbeRun(t *testing.T) {
	t.Run("a cancelled context stops it before any probe", func(t *testing.T) {
		calls := 0
		fast := NewFastProbe("x", func(context.Context, time.Duration) PingSample { calls++; return PingSample{} })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		fast.Run(ctx)
		if calls != 0 {
			t.Errorf("probed %d times, want 0", calls)
		}
	})
	t.Run("probes on its ticker until cancelled", func(t *testing.T) {
		probed := make(chan struct{}, 100)
		fast := NewFastProbe("x", func(context.Context, time.Duration) PingSample {
			probed <- struct{}{}
			return PingSample{RTTMs: 5}
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			fast.Run(ctx)
			close(done)
		}()
		select {
		case <-probed:
		case <-time.After(2 * time.Second):
			t.Fatal("no probe within 2s of a 50ms ticker")
		}
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
		prWaitSettled(t, fast)
	})
}

func TestNewHandoverProberLogsBursts(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "handovers.jsonl")
	prober := NewHandoverProber(HandoverBurstTarget, prOpenLog[HandoverSample](t, logPath))
	boundary := time.Date(2026, 9, 25, 12, 0, 12, 0, time.UTC)
	prober.emit(HandoverSample{Boundary: boundary, Target: HandoverBurstTarget, StepMs: 20, RTTMs: []float64{5, -1}, Lost: 1})

	lines := prReadLog[HandoverSample](t, logPath)
	if len(lines) != 1 || !lines[0].Boundary.Equal(boundary) || lines[0].Lost != 1 || lines[0].Target != HandoverBurstTarget {
		t.Fatalf("log = %+v, want the one emitted burst", lines)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		prober.Run(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return on a cancelled context")
	}
	if lines := prReadLog[HandoverSample](t, logPath); len(lines) != 1 {
		t.Errorf("a cancelled Run logged %d more bursts", len(lines)-1)
	}
}
