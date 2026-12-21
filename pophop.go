package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync/atomic"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
)

const (
	PopHopKey             = "pop"
	PopTarget             = HopEndTarget
	PopMaxTTL             = 5
	PopDiscoveryAttempts  = 3
	PopRediscoverInterval = 10 * time.Minute
)

var popGatewayRange = mustParseCIDR("100.64.0.0/10")

func mustParseCIDR(cidr string) *net.IPNet {
	_, network, err := net.ParseCIDR(cidr)
	if err != nil {
		panic(err)
	}
	return network
}

type PopProber struct {
	target             net.IP
	ttl                atomic.Int32
	gateway            atomic.Value
	seq                atomic.Uint32
	id                 int
	token              []byte
	rediscover         chan struct{}
	rediscoverInterval time.Duration
	listenRaw          func() (icmpConn, error)
}

type icmpConn interface {
	WriteTo([]byte, net.Addr) (int, error)
	ReadFrom([]byte) (int, net.Addr, error)
	SetReadDeadline(time.Time) error
	SetTTL(int) error
	Close() error
}

type packetConn struct{ *icmp.PacketConn }

func (conn packetConn) SetTTL(ttl int) error { return conn.IPv4PacketConn().SetTTL(ttl) }

func listenICMP(network string) (icmpConn, error) {
	conn, err := icmp.ListenPacket(network, "0.0.0.0")
	if err != nil {
		return nil, err
	}
	return packetConn{conn}, nil
}

const popWrongHop = "answer did not come from the Starlink PoP"

func (prober *PopProber) requestRediscovery() {
	select {
	case prober.rediscover <- struct{}{}:
	default:
	}
}

func NewPopProber() *PopProber {
	token := make([]byte, 8)
	_, _ = rand.Read(token)
	return &PopProber{
		target:             net.ParseIP(PopTarget).To4(),
		id:                 os.Getpid() & 0xffff,
		token:              token,
		rediscover:         make(chan struct{}, 1),
		rediscoverInterval: PopRediscoverInterval,
		listenRaw:          func() (icmpConn, error) { return listenICMP("ip4:icmp") },
	}
}

func (prober *PopProber) Gateway() string {
	gateway, _ := prober.gateway.Load().(string)
	return gateway
}

func (prober *PopProber) Discover(ctx context.Context) bool {
	for ttl := 1; ttl <= PopMaxTTL; ttl++ {
		for attempt := 0; attempt < PopDiscoveryAttempts; attempt++ {
			if ctx.Err() != nil {
				return false
			}
			from, _, err := prober.probe(ctx, ttl)
			if err != nil {
				if errors.Is(err, errNoAnswer) {
					continue
				}
				log.Printf("pop hop: %v", err)
				return false
			}
			if popGatewayRange.Contains(from) {
				prober.ttl.Store(int32(ttl))
				prober.gateway.Store(from.String())
				return true
			}
			break
		}
	}
	return false
}

func (prober *PopProber) PingOnce(ctx context.Context) PingSample {
	sample := PingSample{Timestamp: time.Now(), Target: PopHopKey}
	from, rtt, err := prober.probe(ctx, int(prober.ttl.Load()))
	if err != nil {
		sample.Lost = true
		if !errors.Is(err, errNoAnswer) {
			sample.Error = err.Error()
		}
		return sample
	}
	if !popGatewayRange.Contains(from) {
		prober.requestRediscovery()
		sample.Lost, sample.Error = true, popWrongHop
		return sample
	}
	if gateway := from.String(); gateway != prober.Gateway() {
		log.Printf("pop hop: gateway is now %s (was %s)", gateway, prober.Gateway())
		prober.gateway.Store(gateway)
	}
	sample.RTTMs = float64(rtt.Microseconds()) / 1000
	return sample
}

func (prober *PopProber) PingWithin(ctx context.Context, timeout time.Duration) PingSample {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return prober.PingOnce(probeCtx)
}

func (prober *PopProber) KeepCurrent(ctx context.Context, hopPinger *HopPinger) {
	added, lost := false, false
	for {
		found := prober.Discover(ctx)
		switch {
		case found && !added:
			log.Printf("pop hop: probing %s, %d hops out toward %s", prober.Gateway(), prober.ttl.Load(), PopTarget)
			fast := NewFastProbe(PopHopKey, prober.PingWithin)
			go fast.Run(ctx)
			hopPinger.Add(fast)
			added = true
		case found && lost:
			log.Printf("pop hop: found %s again, %d hops out", prober.Gateway(), prober.ttl.Load())
		case !found && !lost:
			log.Printf("pop hop: no Starlink gateway (%s) answered within %d hops; trying again in %s", popGatewayRange, PopMaxTTL, prober.rediscoverInterval)
		}
		lost = !found

		wait := time.After(prober.rediscoverInterval)
		if lost {
			select {
			case <-ctx.Done():
				return
			case <-wait:
			}
			select {
			case <-prober.rediscover:
			default:
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wait:
		case <-prober.rediscover:
			log.Printf("pop hop: an answer came from outside %s; looking for the PoP again", popGatewayRange)
		}
	}
}

var errNoAnswer = errors.New("no answer")

type probeRequest struct {
	target   net.IP
	ttl      int
	seq      int
	packet   []byte
	deadline time.Time
}

func (prober *PopProber) probe(ctx context.Context, ttl int) (net.IP, time.Duration, error) {
	seq := int(prober.seq.Add(1) & 0xffff)
	message := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: prober.id, Seq: seq, Data: []byte(AppName)}}
	packet, err := message.Marshal(nil)
	if err != nil {
		return nil, 0, err
	}
	deadline := time.Now().Add(PingTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	request := probeRequest{target: prober.target, ttl: ttl, seq: seq, packet: packet, deadline: deadline}

	if conn, err := prober.listenRaw(); err == nil {
		defer conn.Close()
		return exchange(conn, &net.IPAddr{IP: prober.target}, request)
	}
	return probeUnprivileged(request)
}

func exchange(conn icmpConn, destination net.Addr, request probeRequest) (net.IP, time.Duration, error) {
	if err := conn.SetTTL(request.ttl); err != nil {
		return nil, 0, fmt.Errorf("set ttl: %w", err)
	}
	sent := time.Now()
	if _, err := conn.WriteTo(request.packet, destination); err != nil {
		return nil, 0, fmt.Errorf("send: %w", err)
	}
	if err := conn.SetReadDeadline(request.deadline); err != nil {
		return nil, 0, err
	}

	buffer := make([]byte, 1500)
	for {
		n, peer, err := conn.ReadFrom(buffer)
		if err != nil {
			return nil, 0, errNoAnswer
		}
		reply, err := icmp.ParseMessage(1, buffer[:n])
		if err != nil || reply.Type != ipv4.ICMPTypeTimeExceeded {
			continue
		}
		exceeded, ok := reply.Body.(*icmp.TimeExceeded)
		if !ok || !quotesOurEcho(exceeded.Data, request.target, request.seq) {
			continue
		}
		return addrIP(peer), time.Since(sent), nil
	}
}

func quotesOurEcho(quoted []byte, target net.IP, seq int) bool {
	if len(quoted) < 20 {
		return false
	}
	headerLength := int(quoted[0]&0x0f) * 4
	if headerLength < 20 || len(quoted) < headerLength+8 {
		return false
	}
	if !net.IP(quoted[16:20]).Equal(target) {
		return false
	}
	return isOurEcho(quoted[headerLength:], seq)
}

func isOurEcho(echo []byte, seq int) bool {
	return len(echo) >= 8 && echo[0] == byte(ipv4.ICMPTypeEcho) && int(echo[6])<<8|int(echo[7]) == seq
}

func addrIP(addr net.Addr) net.IP {
	switch peer := addr.(type) {
	case *net.UDPAddr:
		return peer.IP
	case *net.IPAddr:
		return peer.IP
	}
	return nil
}
