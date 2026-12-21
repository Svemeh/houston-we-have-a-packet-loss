package main

import (
	"context"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

// icWrite is one packet the fake socket was asked to send.
type icWrite struct {
	packet      []byte
	destination net.Addr
	ttl         int
}

// icRead is one datagram the fake socket hands back, after delay.
type icRead struct {
	packet []byte
	from   net.Addr
	delay  time.Duration
}

// icConn is a fake icmpConn. It replays reads, then reports a timeout. Each
// entry of ttlErrs and writeErrs answers one SetTTL or WriteTo call in turn.
type icConn struct {
	mutex       sync.Mutex
	ttl         int
	reads       []icRead
	respond     func(icWrite) []icRead
	ttlErrs     []error
	writeErrs   []error
	deadlineErr error
	writes      []icWrite
	deadline    time.Time
	closed      bool
}

func (conn *icConn) SetTTL(ttl int) error {
	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	if len(conn.ttlErrs) > 0 {
		err := conn.ttlErrs[0]
		conn.ttlErrs = conn.ttlErrs[1:]
		if err != nil {
			return err
		}
	}
	conn.ttl = ttl
	return nil
}

func (conn *icConn) WriteTo(packet []byte, destination net.Addr) (int, error) {
	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	if len(conn.writeErrs) > 0 {
		err := conn.writeErrs[0]
		conn.writeErrs = conn.writeErrs[1:]
		if err != nil {
			return 0, err
		}
	}
	write := icWrite{packet: append([]byte(nil), packet...), destination: destination, ttl: conn.ttl}
	conn.writes = append(conn.writes, write)
	if conn.respond != nil {
		conn.reads = append(conn.reads, conn.respond(write)...)
	}
	return len(packet), nil
}

func (conn *icConn) SetReadDeadline(deadline time.Time) error {
	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	conn.deadline = deadline
	return conn.deadlineErr
}

func (conn *icConn) ReadFrom(buffer []byte) (int, net.Addr, error) {
	conn.mutex.Lock()
	if len(conn.reads) == 0 {
		conn.mutex.Unlock()
		return 0, nil, os.ErrDeadlineExceeded
	}
	read := conn.reads[0]
	conn.reads = conn.reads[1:]
	conn.mutex.Unlock()
	time.Sleep(read.delay)
	return copy(buffer, read.packet), read.from, nil
}

func (conn *icConn) Close() error {
	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	conn.closed = true
	return nil
}

func (conn *icConn) remaining() int {
	conn.mutex.Lock()
	defer conn.mutex.Unlock()
	return len(conn.reads)
}

// icNet hands out a fresh icConn per listen and keeps every write across them.
type icNet struct {
	mutex   sync.Mutex
	respond func(icWrite) []icRead
	conns   []*icConn
	setup   func(*icConn)
}

func (network *icNet) listen() (icmpConn, error) {
	network.mutex.Lock()
	defer network.mutex.Unlock()
	conn := &icConn{respond: func(write icWrite) []icRead {
		network.mutex.Lock()
		respond := network.respond
		network.mutex.Unlock()
		if respond == nil {
			return nil
		}
		return respond(write)
	}}
	if network.setup != nil {
		network.setup(conn)
	}
	network.conns = append(network.conns, conn)
	return conn, nil
}

func (network *icNet) setRespond(respond func(icWrite) []icRead) {
	network.mutex.Lock()
	defer network.mutex.Unlock()
	network.respond = respond
}

func (network *icNet) writes() []icWrite {
	network.mutex.Lock()
	conns := append([]*icConn(nil), network.conns...)
	network.mutex.Unlock()
	var writes []icWrite
	for _, conn := range conns {
		conn.mutex.Lock()
		writes = append(writes, conn.writes...)
		conn.mutex.Unlock()
	}
	return writes
}

func icProber(network *icNet) *PopProber {
	prober := NewPopProber()
	prober.listenRaw = network.listen
	return prober
}

func icMarshal(t testing.TB, message icmp.Message) []byte {
	t.Helper()
	packet, err := message.Marshal(nil)
	if err != nil {
		t.Fatal(err)
	}
	return packet
}

func icExceeded(t testing.TB, from string, target net.IP, seq int) icRead {
	t.Helper()
	packet := icMarshal(t, icmp.Message{Type: ipv4.ICMPTypeTimeExceeded, Body: &icmp.TimeExceeded{Data: quotedEcho(target, seq, 20)}})
	return icRead{packet: packet, from: &net.IPAddr{IP: net.ParseIP(from)}}
}

func icEchoReply(t testing.TB, from string, seq int, data []byte) icRead {
	t.Helper()
	packet := icMarshal(t, icmp.Message{Type: ipv4.ICMPTypeEchoReply, Body: &icmp.Echo{ID: 1, Seq: seq, Data: data}})
	return icRead{packet: packet, from: &net.IPAddr{IP: net.ParseIP(from)}}
}

// icEcho parses a packet the prober sent as an echo request.
func icEcho(t testing.TB, packet []byte) *icmp.Echo {
	t.Helper()
	message, err := icmp.ParseMessage(1, packet)
	if err != nil {
		t.Fatal(err)
	}
	echo, ok := message.Body.(*icmp.Echo)
	if message.Type != ipv4.ICMPTypeEcho || !ok {
		t.Fatalf("sent %v, want an echo request", message.Type)
	}
	return echo
}

func icDestination(t testing.TB, write icWrite, want string) {
	t.Helper()
	address, ok := write.destination.(*net.IPAddr)
	if !ok || !address.IP.Equal(net.ParseIP(want)) {
		t.Errorf("sent to %v, want %s", write.destination, want)
	}
}

func icTTLs(writes []icWrite) []int {
	ttls := make([]int, len(writes))
	for i, write := range writes {
		ttls[i] = write.ttl
	}
	return ttls
}

func icSameInts(got, want []int) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func icQuietLog(t *testing.T) {
	t.Helper()
	previous := log.Writer()
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(previous) })
}

var errIcBoom = errors.New("boom")

const icGateway = "100.64.0.1"

func TestExchangeConn(t *testing.T) {
	target := net.ParseIP("1.1.1.1").To4()
	request := probeRequest{target: target, ttl: 3, seq: 42, packet: []byte("probe"), deadline: time.Now().Add(time.Second)}
	destination := &net.IPAddr{IP: target}
	destinationUnreachable := icMarshal(t, icmp.Message{Type: ipv4.ICMPTypeDestinationUnreachable, Body: &icmp.DstUnreach{Data: quotedEcho(target, 42, 20)}})
	cases := []struct {
		name       string
		conn       *icConn
		wantFrom   string
		wantErr    error
		wantPrefix string
		wantWrites int
		minRTT     time.Duration
	}{
		{name: "answer", conn: &icConn{reads: []icRead{icExceeded(t, icGateway, target, 42)}}, wantFrom: icGateway, wantWrites: 1},
		{name: "rtt covers the wait", conn: &icConn{reads: []icRead{{packet: icExceeded(t, icGateway, target, 42).packet, from: &net.IPAddr{IP: net.ParseIP(icGateway)}, delay: 20 * time.Millisecond}}}, wantFrom: icGateway, wantWrites: 1, minRTT: 20 * time.Millisecond},
		{name: "udp peer", conn: &icConn{reads: []icRead{{packet: icExceeded(t, icGateway, target, 42).packet, from: &net.UDPAddr{IP: net.ParseIP(icGateway)}}}}, wantFrom: icGateway, wantWrites: 1},
		{name: "skips other replies", conn: &icConn{reads: []icRead{
			{packet: []byte{1, 2}, from: destination},
			{packet: destinationUnreachable, from: destination},
			icEchoReply(t, "1.1.1.1", 42, nil),
			icExceeded(t, "100.64.0.7", target, 43),
			icExceeded(t, "100.64.0.8", net.ParseIP("8.8.8.8"), 42),
			icExceeded(t, "100.64.0.9", target, 42),
		}}, wantFrom: "100.64.0.9", wantWrites: 1},
		{name: "no answer", conn: &icConn{}, wantErr: errNoAnswer, wantWrites: 1},
		{name: "only noise", conn: &icConn{reads: []icRead{icExceeded(t, icGateway, target, 43)}}, wantErr: errNoAnswer, wantWrites: 1},
		{name: "set ttl fails", conn: &icConn{ttlErrs: []error{errIcBoom}}, wantErr: errIcBoom, wantPrefix: "set ttl: "},
		{name: "send fails", conn: &icConn{writeErrs: []error{errIcBoom}}, wantErr: errIcBoom, wantPrefix: "send: "},
		{name: "deadline fails", conn: &icConn{deadlineErr: errIcBoom}, wantErr: errIcBoom, wantPrefix: "boom", wantWrites: 1},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			from, rtt, err := exchange(test.conn, destination, request)
			if test.wantErr != nil {
				if !errors.Is(err, test.wantErr) || !strings.HasPrefix(err.Error(), test.wantPrefix) {
					t.Fatalf("err %v, want %v with prefix %q", err, test.wantErr, test.wantPrefix)
				}
				if from != nil || rtt != 0 {
					t.Errorf("got %v %v alongside an error", from, rtt)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if !from.Equal(net.ParseIP(test.wantFrom)) {
					t.Errorf("from %v, want %s", from, test.wantFrom)
				}
				if rtt < test.minRTT {
					t.Errorf("rtt %v, want at least %v", rtt, test.minRTT)
				}
			}
			if len(test.conn.writes) != test.wantWrites {
				t.Fatalf("%d writes, want %d", len(test.conn.writes), test.wantWrites)
			}
			if test.wantWrites == 1 {
				write := test.conn.writes[0]
				if string(write.packet) != "probe" || write.destination != destination || write.ttl != 3 {
					t.Errorf("sent %q to %v at ttl %d, want the probe at ttl 3", write.packet, write.destination, write.ttl)
				}
				if !test.conn.deadline.Equal(request.deadline) {
					t.Errorf("read deadline %v, want %v", test.conn.deadline, request.deadline)
				}
			}
		})
	}
}

func TestExchangePairConn(t *testing.T) {
	target := net.ParseIP("1.1.1.1").To4()
	token := []byte("12345678")
	request := func(ttl int) pairRequest {
		return pairRequest{target: target, ttl: ttl, popSeq: 10, echoSeq: 11, popPacket: []byte("pop"), echoPacket: []byte("echo"), token: token, deadline: time.Now().Add(time.Second)}
	}
	destination := &net.IPAddr{IP: target}
	echo := func() icRead {
		return icEchoReply(t, "1.1.1.1", 11, append(append([]byte(nil), token...), "houston"...))
	}
	pop := func() icRead { return icExceeded(t, icGateway, target, 10) }
	wrongHop := func() icRead { return icExceeded(t, "192.168.1.1", target, 10) }
	cases := []struct {
		name          string
		ttl           int
		conn          *icConn
		want          pairResult
		wantErr       string
		wantSent      []string
		wantTTLs      []int
		wantRemaining int
	}{
		{name: "both answer", ttl: 2, conn: &icConn{reads: []icRead{pop(), echo()}}, want: pairResult{popAnswered: true, echoAnswered: true}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
		{name: "ttl 0 sends only the echo", ttl: 0, conn: &icConn{reads: []icRead{echo(), pop()}}, want: pairResult{echoAnswered: true}, wantSent: []string{"echo"}, wantTTLs: []int{64}, wantRemaining: 1},
		{name: "wrong hop", ttl: 2, conn: &icConn{reads: []icRead{wrongHop(), echo()}}, want: pairResult{popWrongHop: true, echoAnswered: true}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
		{name: "stops once both answered", ttl: 2, conn: &icConn{reads: []icRead{echo(), pop(), wrongHop(), echo()}}, want: pairResult{popAnswered: true, echoAnswered: true}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}, wantRemaining: 2},
		{name: "keeps reading for the pop after the echo", ttl: 2, conn: &icConn{reads: []icRead{echo(), {packet: []byte{1}, from: destination}, icEchoReply(t, "1.1.1.1", 11, []byte("not ours")), pop()}}, want: pairResult{popAnswered: true, echoAnswered: true}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
		{name: "pop silent", ttl: 2, conn: &icConn{reads: []icRead{echo()}}, want: pairResult{echoAnswered: true}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
		{name: "echo lost", ttl: 2, conn: &icConn{reads: []icRead{pop()}}, want: pairResult{popAnswered: true}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
		{name: "nothing", ttl: 2, conn: &icConn{}, wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
		{name: "echo ttl fails", ttl: 2, conn: &icConn{ttlErrs: []error{errIcBoom}}, wantErr: "set ttl: boom"},
		{name: "echo send fails", ttl: 2, conn: &icConn{writeErrs: []error{errIcBoom}}, wantErr: "send: boom"},
		{name: "pop ttl fails", ttl: 2, conn: &icConn{ttlErrs: []error{nil, errIcBoom}}, wantErr: "set ttl: boom", wantSent: []string{"echo"}, wantTTLs: []int{64}},
		{name: "pop send fails", ttl: 2, conn: &icConn{writeErrs: []error{nil, errIcBoom}}, wantErr: "send: boom", wantSent: []string{"echo"}, wantTTLs: []int{64}},
		{name: "deadline fails", ttl: 2, conn: &icConn{deadlineErr: errIcBoom}, wantErr: "boom", wantSent: []string{"echo", "pop"}, wantTTLs: []int{64, 2}},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			pairRequest := request(test.ttl)
			result, err := exchangePair(test.conn, destination, pairRequest)
			if test.wantErr != "" {
				if !errors.Is(err, errIcBoom) || err.Error() != test.wantErr {
					t.Fatalf("err %v, want %q", err, test.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			result.echoRTT = 0
			if result != test.want {
				t.Errorf("result %+v, want %+v", result, test.want)
			}
			var sent []string
			for _, write := range test.conn.writes {
				sent = append(sent, string(write.packet))
				if write.destination != destination {
					t.Errorf("sent to %v, want %v", write.destination, destination)
				}
			}
			if strings.Join(sent, ",") != strings.Join(test.wantSent, ",") || !icSameInts(icTTLs(test.conn.writes), test.wantTTLs) {
				t.Errorf("sent %v at ttls %v, want %v at %v", sent, icTTLs(test.conn.writes), test.wantSent, test.wantTTLs)
			}
			if test.wantErr == "" && !test.conn.deadline.Equal(pairRequest.deadline) {
				t.Errorf("read deadline %v, want %v", test.conn.deadline, pairRequest.deadline)
			}
			if got := test.conn.remaining(); got != test.wantRemaining {
				t.Errorf("%d replies left unread, want %d", got, test.wantRemaining)
			}
		})
	}
}

func TestExchangePairKeepsTheFirstEchoRTT(t *testing.T) {
	target := net.ParseIP("1.1.1.1").To4()
	token := []byte("12345678")
	request := pairRequest{target: target, ttl: 2, popSeq: 10, echoSeq: 11, popPacket: []byte("pop"), echoPacket: []byte("echo"), token: token, deadline: time.Now().Add(time.Second)}
	first := icEchoReply(t, "1.1.1.1", 11, token)
	first.delay = 10 * time.Millisecond
	second := icEchoReply(t, "1.1.1.1", 11, token)
	second.delay = 40 * time.Millisecond
	conn := &icConn{reads: []icRead{first, second, icExceeded(t, icGateway, target, 10)}}
	result, err := exchangePair(conn, &net.IPAddr{IP: target}, request)
	if err != nil {
		t.Fatal(err)
	}
	if !result.echoAnswered || !result.popAnswered || result.echoRTT < 10*time.Millisecond || result.echoRTT >= 50*time.Millisecond {
		t.Errorf("result %+v, want both answered with the first echo's rtt (10ms to 50ms)", result)
	}
}

func TestProbeSendsAnEchoAndClosesTheSocket(t *testing.T) {
	network := &icNet{}
	prober := icProber(network)
	network.setRespond(func(write icWrite) []icRead {
		return []icRead{icExceeded(t, icGateway, prober.target, icEcho(t, write.packet).Seq)}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	ctxDeadline, _ := ctx.Deadline()
	start := time.Now()
	for _, ttl := range []int{4, 1} {
		from, _, err := prober.probe(ctx, ttl)
		if err != nil || !from.Equal(net.ParseIP(icGateway)) {
			t.Fatalf("ttl %d: got %v %v, want %s", ttl, from, err, icGateway)
		}
	}
	if _, _, err := prober.probe(context.Background(), 2); err != nil {
		t.Fatal(err)
	}

	writes := network.writes()
	if !icSameInts(icTTLs(writes), []int{4, 1, 2}) {
		t.Fatalf("ttls %v, want [4 1 2]", icTTLs(writes))
	}
	var seqs []int
	for _, write := range writes {
		echo := icEcho(t, write.packet)
		if echo.ID != prober.id || string(echo.Data) != AppName {
			t.Errorf("sent id %d data %q, want id %d data %q", echo.ID, echo.Data, prober.id, AppName)
		}
		icDestination(t, write, PopTarget)
		seqs = append(seqs, echo.Seq)
	}
	if seqs[1] != seqs[0]+1 || seqs[2] != seqs[1]+1 {
		t.Errorf("seqs %v, want consecutive", seqs)
	}
	for i, conn := range network.conns {
		if !conn.closed {
			t.Errorf("socket %d left open", i)
		}
	}
	if !network.conns[0].deadline.Equal(ctxDeadline) {
		t.Errorf("read deadline %v, want the context's %v", network.conns[0].deadline, ctxDeadline)
	}
	if got := network.conns[2].deadline.Sub(start); got < PingTimeout || got > PingTimeout+time.Second {
		t.Errorf("read deadline %v after start, want about %v", got, PingTimeout)
	}
}

// icHops answers a probe at ttl n from hops[n-1]; "" stays silent.
func icHops(t testing.TB, target net.IP, hops ...string) func(icWrite) []icRead {
	return func(write icWrite) []icRead {
		if write.ttl < 1 || write.ttl > len(hops) || hops[write.ttl-1] == "" {
			return nil
		}
		return []icRead{icExceeded(t, hops[write.ttl-1], target, icEcho(t, write.packet).Seq)}
	}
}

func TestDiscoverConn(t *testing.T) {
	icQuietLog(t)
	target := net.ParseIP(PopTarget).To4()
	cases := []struct {
		name        string
		respond     func(icWrite) []icRead
		setup       func(*icConn)
		cancelled   bool
		wantFound   bool
		wantGateway string
		wantTTL     int32
		wantTTLs    []int
	}{
		{name: "pop at the second hop", respond: icHops(t, target, "192.168.1.1", icGateway), wantFound: true, wantGateway: icGateway, wantTTL: 2, wantTTLs: []int{1, 2}},
		{name: "silent first hop is retried", respond: icHops(t, target, "", "100.100.0.1"), wantFound: true, wantGateway: "100.100.0.1", wantTTL: 2, wantTTLs: []int{1, 1, 1, 2}},
		{name: "no pop within reach", respond: icHops(t, target, "192.168.1.1", "10.0.0.1", "", "", "8.8.8.8"), wantTTLs: []int{1, 2, 3, 3, 3, 4, 4, 4, 5}},
		{name: "send error gives up", setup: func(conn *icConn) { conn.writeErrs = []error{errIcBoom} }},
		{name: "cancelled", cancelled: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			network := &icNet{respond: test.respond, setup: test.setup}
			prober := icProber(network)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if test.cancelled {
				cancel()
			}
			if found := prober.Discover(ctx); found != test.wantFound {
				t.Errorf("found %v, want %v", found, test.wantFound)
			}
			if prober.Gateway() != test.wantGateway || prober.ttl.Load() != test.wantTTL {
				t.Errorf("gateway %q at ttl %d, want %q at %d", prober.Gateway(), prober.ttl.Load(), test.wantGateway, test.wantTTL)
			}
			if got := icTTLs(network.writes()); !icSameInts(got, test.wantTTLs) {
				t.Errorf("probed ttls %v, want %v", got, test.wantTTLs)
			}
			if test.setup != nil && len(network.conns) != 1 {
				t.Errorf("%d sockets opened, want 1", len(network.conns))
			}
		})
	}
}

func TestPingOnceConn(t *testing.T) {
	icQuietLog(t)
	target := net.ParseIP(PopTarget).To4()
	from := func(address string, delay time.Duration) func(icWrite) []icRead {
		return func(write icWrite) []icRead {
			read := icExceeded(t, address, target, icEcho(t, write.packet).Seq)
			read.delay = delay
			return []icRead{read}
		}
	}
	cases := []struct {
		name            string
		respond         func(icWrite) []icRead
		setup           func(*icConn)
		wantLost        bool
		wantError       string
		wantGateway     string
		wantRediscovery bool
		minRTTMs        float64
	}{
		{name: "pop answers", respond: from(icGateway, 20*time.Millisecond), wantGateway: icGateway, minRTTMs: 20},
		{name: "gateway moved", respond: from("100.64.0.9", 0), wantGateway: "100.64.0.9"},
		{name: "wrong hop", respond: from("192.168.1.1", 0), wantLost: true, wantError: popWrongHop, wantGateway: icGateway, wantRediscovery: true},
		{name: "no answer", wantLost: true, wantGateway: icGateway},
		{name: "send error", setup: func(conn *icConn) { conn.writeErrs = []error{errIcBoom} }, wantLost: true, wantError: "send: boom", wantGateway: icGateway},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			network := &icNet{respond: test.respond, setup: test.setup}
			prober := icProber(network)
			prober.ttl.Store(2)
			prober.gateway.Store(icGateway)
			before := time.Now()
			sample := prober.PingOnce(context.Background())
			if sample.Target != PopHopKey || sample.Timestamp.Before(before) {
				t.Errorf("sample %+v, want target %q stamped now", sample, PopHopKey)
			}
			if sample.Lost != test.wantLost || sample.Error != test.wantError {
				t.Errorf("lost %v error %q, want %v %q", sample.Lost, sample.Error, test.wantLost, test.wantError)
			}
			if test.wantLost && sample.RTTMs != 0 {
				t.Errorf("rtt %v on a lost sample", sample.RTTMs)
			}
			if !test.wantLost && (sample.RTTMs < test.minRTTMs || sample.RTTMs > test.minRTTMs+500) {
				t.Errorf("rtt %vms, want at least %vms", sample.RTTMs, test.minRTTMs)
			}
			if prober.Gateway() != test.wantGateway {
				t.Errorf("gateway %q, want %q", prober.Gateway(), test.wantGateway)
			}
			if requested := len(prober.rediscover) == 1; requested != test.wantRediscovery {
				t.Errorf("rediscovery requested %v, want %v", requested, test.wantRediscovery)
			}
			if test.setup == nil {
				if writes := network.writes(); len(writes) != 1 || writes[0].ttl != 2 {
					t.Errorf("ttls %v, want one probe at ttl 2", icTTLs(writes))
				}
			}
		})
	}
}

func TestPingWithinBoundsTheReadDeadline(t *testing.T) {
	network := &icNet{}
	prober := icProber(network)
	prober.ttl.Store(2)
	start := time.Now()
	if sample := prober.PingWithin(context.Background(), 30*time.Millisecond); !sample.Lost || sample.Error != "" {
		t.Errorf("sample %+v, want a plain loss", sample)
	}
	if got := network.conns[0].deadline.Sub(start); got < 30*time.Millisecond || got > PingTimeout/2 {
		t.Errorf("read deadline %v after start, want about 30ms", got)
	}
}

func TestPingPairConn(t *testing.T) {
	const target = "1.1.1.1"
	targetIP := net.ParseIP(target).To4()
	// icPair answers the echo (sent at ttl 64) with echo and the pop probe with pop.
	icPair := func(echo bool, pop string) func(icWrite) []icRead {
		return func(write icWrite) []icRead {
			sent := icEcho(t, write.packet)
			if write.ttl == pairEchoTTL {
				if !echo {
					return nil
				}
				return []icRead{icEchoReply(t, target, sent.Seq, sent.Data)}
			}
			if pop == "" {
				return nil
			}
			return []icRead{icExceeded(t, pop, targetIP, sent.Seq)}
		}
	}
	yes, no := true, false
	cases := []struct {
		name            string
		ttl             int32
		respond         func(icWrite) []icRead
		setup           func(*icConn)
		wantPoPUp       *bool
		wantLost        bool
		wantErr         string
		wantTTLs        []int
		wantRediscovery bool
	}{
		{name: "both answer", ttl: 2, respond: icPair(true, icGateway), wantPoPUp: &yes, wantTTLs: []int{64, 2}},
		{name: "pop silent", ttl: 2, respond: icPair(true, ""), wantPoPUp: &no, wantTTLs: []int{64, 2}},
		{name: "pop not found yet", ttl: 0, respond: icPair(true, icGateway), wantTTLs: []int{64}},
		{name: "wrong hop asks for rediscovery", ttl: 2, respond: icPair(true, "192.168.1.1"), wantTTLs: []int{64, 2}, wantRediscovery: true},
		{name: "echo lost", ttl: 2, respond: icPair(false, icGateway), wantPoPUp: &yes, wantLost: true, wantTTLs: []int{64, 2}},
		{name: "send error", ttl: 2, setup: func(conn *icConn) { conn.writeErrs = []error{errIcBoom} }, wantErr: "send: boom"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			network := &icNet{respond: test.respond, setup: test.setup}
			prober := icProber(network)
			prober.ttl.Store(test.ttl)
			sample, err := prober.PingPair(context.Background(), target)
			if test.wantErr != "" {
				if !errors.Is(err, errIcBoom) || err.Error() != test.wantErr {
					t.Fatalf("err %v, want %q", err, test.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if sample.Target != target {
				t.Errorf("target %q, want %q", sample.Target, target)
			}
			if (sample.PoPUp == nil) != (test.wantPoPUp == nil) || (sample.PoPUp != nil && *sample.PoPUp != *test.wantPoPUp) {
				t.Errorf("PoPUp %v, want %v", sample.PoPUp, test.wantPoPUp)
			}
			if sample.Lost != test.wantLost {
				t.Errorf("lost %v, want %v", sample.Lost, test.wantLost)
			}
			if sample.Lost && sample.RTTMs != 0 {
				t.Errorf("rtt %v on a lost echo", sample.RTTMs)
			}
			if requested := len(prober.rediscover) == 1; requested != test.wantRediscovery {
				t.Errorf("rediscovery requested %v, want %v", requested, test.wantRediscovery)
			}
			writes := network.writes()
			if !icSameInts(icTTLs(writes), test.wantTTLs) {
				t.Fatalf("ttls %v, want %v", icTTLs(writes), test.wantTTLs)
			}
			for i, write := range writes {
				icDestination(t, write, target)
				echo := icEcho(t, write.packet)
				if echo.ID != prober.id {
					t.Errorf("id %d, want %d", echo.ID, prober.id)
				}
				wantData := AppName
				if i == 0 {
					wantData = string(prober.token) + AppName
				}
				if string(echo.Data) != wantData {
					t.Errorf("packet %d data %q, want %q", i, echo.Data, wantData)
				}
			}
			if len(writes) == 2 && icEcho(t, writes[0].packet).Seq != icEcho(t, writes[1].packet).Seq+1 {
				t.Errorf("echo seq %d, want one past the pop seq %d", icEcho(t, writes[0].packet).Seq, icEcho(t, writes[1].packet).Seq)
			}
			for i, conn := range network.conns {
				if !conn.closed {
					t.Errorf("socket %d left open", i)
				}
			}
		})
	}
}

func TestPingPairRTT(t *testing.T) {
	network := &icNet{respond: func(write icWrite) []icRead {
		sent := icEcho(t, write.packet)
		read := icEchoReply(t, "1.1.1.1", sent.Seq, sent.Data)
		read.delay = 20 * time.Millisecond
		return []icRead{read}
	}}
	prober := icProber(network)
	sample, err := prober.PingPair(context.Background(), "1.1.1.1")
	if err != nil {
		t.Fatal(err)
	}
	if sample.Lost || sample.RTTMs < 20 || sample.RTTMs > 500 {
		t.Errorf("sample %+v, want an echo of about 20ms", sample)
	}
}

func icPingers(hopPinger *HopPinger) int {
	hopPinger.mutex.Lock()
	defer hopPinger.mutex.Unlock()
	return len(hopPinger.pingers)
}

func icWaitFor(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// icDiscoveries counts probes at ttl 1, which every Discover pass sends first
// and the fast probe never sends while the PoP sits at ttl 2.
func icDiscoveries(network *icNet) int {
	count := 0
	for _, write := range network.writes() {
		if write.ttl == 1 {
			count++
		}
	}
	return count
}

func icRunKeepCurrent(t *testing.T, prober *PopProber) *HopPinger {
	t.Helper()
	icQuietLog(t)
	hopPinger := &HopPinger{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		prober.KeepCurrent(ctx, hopPinger)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Error("KeepCurrent did not stop when its context ended")
		}
	})
	return hopPinger
}

func TestKeepCurrentAddsTheProbeOnceAndRediscoversOnRequest(t *testing.T) {
	network := &icNet{}
	prober := icProber(network)
	network.setRespond(icHops(t, prober.target, "192.168.1.1", icGateway))
	prober.rediscoverInterval = time.Hour
	hopPinger := icRunKeepCurrent(t, prober)

	icWaitFor(t, "the pop probe", func() bool { return icPingers(hopPinger) == 1 })
	hopPinger.mutex.Lock()
	fast, ok := hopPinger.pingers[0].(*FastProbe)
	hopPinger.mutex.Unlock()
	if !ok || fast.target != PopHopKey {
		t.Fatalf("added %T, want the pop fast probe", hopPinger.pingers[0])
	}
	icWaitFor(t, "the fast probe to ping", func() bool { return len(network.writes()) > 1 })

	prober.requestRediscovery()
	icWaitFor(t, "a second discovery", func() bool { return icDiscoveries(network) == 2 })
	if got := icPingers(hopPinger); got != 1 {
		t.Errorf("%d probes after rediscovery, want 1", got)
	}
}

func TestKeepCurrentRetriesUntilThePopAnswers(t *testing.T) {
	network := &icNet{}
	prober := icProber(network)
	prober.rediscoverInterval = 5 * time.Millisecond
	hopPinger := icRunKeepCurrent(t, prober)

	icWaitFor(t, "two discoveries", func() bool { return icDiscoveries(network) >= 2*PopDiscoveryAttempts })
	if got := icPingers(hopPinger); got != 0 {
		t.Fatalf("%d probes before the pop answered, want 0", got)
	}
	network.setRespond(icHops(t, prober.target, "192.168.1.1", icGateway))
	icWaitFor(t, "the pop probe", func() bool { return icPingers(hopPinger) == 1 })
	if prober.Gateway() != icGateway {
		t.Errorf("gateway %q, want %s", prober.Gateway(), icGateway)
	}
}

func TestKeepCurrentFindsThePopAgainWithoutAddingASecondProbe(t *testing.T) {
	network := &icNet{}
	prober := icProber(network)
	network.setRespond(icHops(t, prober.target, "192.168.1.1", icGateway))
	prober.rediscoverInterval = 5 * time.Millisecond
	hopPinger := icRunKeepCurrent(t, prober)

	icWaitFor(t, "the pop probe", func() bool { return icPingers(hopPinger) == 1 })
	network.setRespond(nil)
	lostAt := icDiscoveries(network)
	icWaitFor(t, "a discovery that finds nothing", func() bool { return icDiscoveries(network) >= lostAt+2*PopDiscoveryAttempts })
	network.setRespond(icHops(t, prober.target, "192.168.1.1", "100.64.0.2"))
	icWaitFor(t, "the new gateway", func() bool { return prober.Gateway() == "100.64.0.2" })
	if got := icPingers(hopPinger); got != 1 {
		t.Errorf("%d probes, want 1", got)
	}
}

func TestKeepCurrentIgnoresRediscoveryWhileLost(t *testing.T) {
	network := &icNet{}
	prober := icProber(network)
	prober.rediscoverInterval = time.Hour
	icRunKeepCurrent(t, prober)

	icWaitFor(t, "the first discovery", func() bool { return len(network.writes()) == PopMaxTTL*PopDiscoveryAttempts })
	prober.requestRediscovery()
	time.Sleep(30 * time.Millisecond)
	if got := len(network.writes()); got != PopMaxTTL*PopDiscoveryAttempts {
		t.Errorf("%d probes, want %d: a lost prober waits out its interval", got, PopMaxTTL*PopDiscoveryAttempts)
	}
}
