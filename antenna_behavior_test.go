package main

import (
	"context"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	device "github.com/starlink-community/starlink-grpc-go/pkg/spacex.com/api/device"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
)

// prDevice is a fake dish gRPC client. Only Handle is implemented; the
// embedded interface is nil, so a Stream call would panic.
type prDevice struct {
	device.DeviceClient

	mutex        sync.Mutex
	status       *device.DishGetStatusResponse // nil: the response carries no status
	statusErr    error
	history      *device.DishGetHistoryResponse // nil: the response carries no history
	historyErr   error
	statusCalls  int
	historyCalls int
}

func (fake *prDevice) Handle(ctx context.Context, request *device.Request, _ ...grpc.CallOption) (*device.Response, error) {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	switch request.Request.(type) {
	case *device.Request_GetStatus:
		fake.statusCalls++
		if fake.statusErr != nil {
			return nil, fake.statusErr
		}
		if fake.status == nil {
			return &device.Response{}, nil
		}
		return &device.Response{Response: &device.Response_DishGetStatus{DishGetStatus: fake.status}}, nil
	case *device.Request_GetHistory:
		fake.historyCalls++
		if fake.historyErr != nil {
			return nil, fake.historyErr
		}
		if fake.history == nil {
			return &device.Response{}, nil
		}
		return &device.Response{Response: &device.Response_DishGetHistory{DishGetHistory: fake.history}}, nil
	}
	return nil, errors.New("unexpected request")
}

// prFixed32 appends one fixed32 float field to unknown-field bytes.
func prFixed32(unknown []byte, number protowire.Number, value float32) []byte {
	return protowire.AppendFixed32(protowire.AppendTag(unknown, number, protowire.Fixed32Type), math.Float32bits(value))
}

// prPowerHistory is a history whose power_in ring holds watts, with current set.
func prPowerHistory(current uint64, watts ...float32) *device.DishGetHistoryResponse {
	var packed []byte
	for _, value := range watts {
		packed = protowire.AppendFixed32(packed, math.Float32bits(value))
	}
	history := prHistory(protowire.AppendBytes(protowire.AppendTag(nil, fieldHistoryPowerIn, protowire.BytesType), packed))
	history.Current = current
	return history
}

func prStatus() *device.DishGetStatusResponse {
	status := &device.DishGetStatusResponse{
		DeviceInfo:            &device.DeviceInfo{HardwareVersion: "rev4_prod1", SoftwareVersion: "2026.09.1"},
		DeviceState:           &device.DeviceState{UptimeS: 3661},
		PopPingDropRate:       0.25,
		PopPingLatencyMs:      37.5,
		DownlinkThroughputBps: 150e6,
		UplinkThroughputBps:   12.5e6,
		ObstructionStats:      &device.DishObstructionStats{FractionObstructed: 0.125},
	}
	unknown := prFixed32(nil, fieldBoresightAzimuthDeg, 12.5)
	unknown = prFixed32(unknown, fieldBoresightElevationDeg, 65.25)
	status.ProtoReflect().SetUnknown(unknown)
	return status
}

func TestStarlinkCollectorCollect(t *testing.T) {
	statusDown := errors.New("connection refused")
	cases := []struct {
		name      string
		dish      *prDevice
		wantErr   error // nil: success
		wantPower float64
	}{
		{"status and power", &prDevice{status: prStatus(), history: prPowerHistory(2, 40, 41.5, 43)}, nil, 41.5},
		{"history failing leaves power at zero", &prDevice{status: prStatus(), historyErr: errors.New("timeout")}, nil, 0},
		{"history without power leaves power at zero", &prDevice{status: prStatus(), history: &device.DishGetHistoryResponse{Current: 9}}, nil, 0},
		{"status error is wrapped", &prDevice{statusErr: statusDown, history: prPowerHistory(1, 40)}, statusDown, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			collector := &StarlinkCollector{deviceClient: c.dish}
			before := time.Now()
			sample, err := collector.Collect(context.Background())
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want it to wrap %v", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if sample.Timestamp.Before(before) || sample.Timestamp.After(time.Now()) {
				t.Errorf("Timestamp %v is not the poll time", sample.Timestamp)
			}
			if sample.LinkState != LinkStateDegraded || sample.LatencyMs != 37.5 || sample.DropRateFraction != 0.25 ||
				sample.DownloadMbps != 150 || sample.UploadMbps != 12.5 || sample.Obstructed {
				t.Errorf("link fields = %+v", sample)
			}
			if sample.ObstructionFraction == nil || *sample.ObstructionFraction != 0.125 {
				t.Errorf("ObstructionFraction = %v, want 0.125", sample.ObstructionFraction)
			}
			if !sample.BoresightValid || sample.BoresightAzimuthDeg != 12.5 || sample.BoresightElevationDeg != 65.25 {
				t.Errorf("boresight = %v/%v valid %v, want 12.5/65.25 valid", sample.BoresightAzimuthDeg, sample.BoresightElevationDeg, sample.BoresightValid)
			}
			if sample.PowerWatts != c.wantPower {
				t.Errorf("PowerWatts = %v, want %v", sample.PowerWatts, c.wantPower)
			}
			if sample.UptimeSeconds != 3661 || sample.HardwareVersion != "rev4_prod1" || sample.SoftwareVersion != "2026.09.1" {
				t.Errorf("device fields = %d %q %q", sample.UptimeSeconds, sample.HardwareVersion, sample.SoftwareVersion)
			}
		})
	}

	t.Run("response without a dish status is an error", func(t *testing.T) {
		collector := &StarlinkCollector{deviceClient: &prDevice{history: prPowerHistory(1, 40)}}
		if _, err := collector.Collect(context.Background()); err == nil {
			t.Error("want an error")
		}
	})

	t.Run("obstructed dish reads obstructed", func(t *testing.T) {
		status := prStatus()
		status.ObstructionStats.CurrentlyObstructed = true
		collector := &StarlinkCollector{deviceClient: &prDevice{status: status}}
		sample, err := collector.Collect(context.Background())
		if err != nil || sample.LinkState != LinkStateObstructed || !sample.Obstructed {
			t.Errorf("got %q obstructed=%v, %v; want %q", sample.LinkState, sample.Obstructed, err, LinkStateObstructed)
		}
	})
}

func TestReadPowerPicksTheLatestRingSlot(t *testing.T) {
	cases := []struct {
		name    string
		current uint64
		want    float64
	}{
		{"nothing recorded yet", 0, 0},
		{"first second", 1, 10},
		{"last slot of the ring", 3, 30},
		{"ring wrapped once", 4, 10},
		{"ring wrapped many times", 302, 20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			collector := &StarlinkCollector{deviceClient: &prDevice{history: prPowerHistory(c.current, 10, 20, 30)}}
			if got := collector.readPower(context.Background()); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestCollectOutagesHistorySources(t *testing.T) {
	recentOutage := encodeOutage(4, time.Now().Add(-time.Minute).UnixNano(), uint64(time.Second), false)
	cases := []struct {
		name             string
		cachedAge        time.Duration // -1: nothing cached
		dish             *prDevice
		wantOutages      int
		wantErr          bool
		wantHistoryCalls int
	}{
		{"fresh cache is reused", time.Second, &prDevice{}, 1, false, 0},
		{"stale cache is refetched", HistoryReuseAge + time.Second, &prDevice{history: prHistory(nil)}, 0, false, 1},
		{"nothing cached fetches", -1, &prDevice{history: prHistory(prOutageField(recentOutage))}, 1, false, 1},
		{"fetch failure is an error", -1, &prDevice{historyErr: errors.New("timeout")}, 0, true, 1},
		{"response without history is an error", -1, &prDevice{}, 0, true, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			collector := &StarlinkCollector{deviceClient: c.dish}
			if c.cachedAge >= 0 {
				collector.latestHistory = prHistory(prOutageField(recentOutage))
				collector.latestHistoryAt = time.Now().Add(-c.cachedAge)
			}
			outages, err := collector.CollectOutages(context.Background())
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if len(outages) != c.wantOutages {
				t.Errorf("got %d outages, want %d", len(outages), c.wantOutages)
			}
			if c.dish.historyCalls != c.wantHistoryCalls {
				t.Errorf("GetHistory calls = %d, want %d", c.dish.historyCalls, c.wantHistoryCalls)
			}
		})
	}
}

func TestCollectThenCollectOutagesSharesOneHistoryCall(t *testing.T) {
	dish := &prDevice{status: prStatus(), history: prPowerHistory(1, 40)}
	dish.history.ProtoReflect().SetUnknown(append(dish.history.ProtoReflect().GetUnknown(),
		prOutageField(encodeOutage(6, time.Now().Add(-time.Minute).UnixNano(), uint64(time.Second), false))...))
	collector := &StarlinkCollector{deviceClient: dish}
	if _, err := collector.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	outages, err := collector.CollectOutages(context.Background())
	if err != nil || len(outages) != 1 || outages[0].Cause != "OBSTRUCTED" {
		t.Fatalf("got %+v, %v; want the OBSTRUCTED outage", outages, err)
	}
	if dish.historyCalls != 1 {
		t.Errorf("GetHistory calls = %d, want 1 (the outage poll reuses the per-second one)", dish.historyCalls)
	}
}

func TestReadBoresight(t *testing.T) {
	both := prFixed32(prFixed32(nil, fieldBoresightAzimuthDeg, 180.5), fieldBoresightElevationDeg, 70)
	cases := []struct {
		name           string
		unknown        []byte
		wantAz, wantEl float64
		wantOK         bool
	}{
		{"both angles", both, 180.5, 70, true},
		{"other fixed32 and varint fields are skipped", append(protowire.AppendVarint(protowire.AppendTag(prFixed32(nil, 1013, 9), 7, protowire.VarintType), 3), both...), 180.5, 70, true},
		{"older firmware sends neither", nil, 0, 0, false},
		{"azimuth alone is not enough", prFixed32(nil, fieldBoresightAzimuthDeg, 10), 10, 0, false},
		{"angles sent with the wrong wire type are ignored", protowire.AppendBytes(protowire.AppendTag(nil, fieldBoresightAzimuthDeg, protowire.BytesType), []byte{1, 2, 3, 4}), 0, 0, false},
		{"malformed tag", append(both, 0x80), 0, 0, false},
		{"truncated angle", append(protowire.AppendTag(both, fieldBoresightAzimuthDeg, protowire.Fixed32Type), 1, 2), 0, 0, false},
		{"truncated skipped field", protowire.AppendTag(both, 7, protowire.VarintType), 0, 0, false},
		{"a later value wins", prFixed32(both, fieldBoresightAzimuthDeg, 5), 5, 70, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			status := &device.DishGetStatusResponse{}
			status.ProtoReflect().SetUnknown(c.unknown)
			az, el, ok := readBoresight(status)
			if ok != c.wantOK || (ok && (az != c.wantAz || el != c.wantEl)) {
				t.Errorf("got %v/%v %v, want %v/%v %v", az, el, ok, c.wantAz, c.wantEl, c.wantOK)
			}
			if c.name == "malformed tag" || c.name == "truncated angle" || c.name == "truncated skipped field" {
				if az != 0 || el != 0 {
					t.Errorf("malformed input returned angles %v/%v, want 0/0", az, el)
				}
			}
		})
	}
}

func TestReadFloatsMalformed(t *testing.T) {
	cases := []struct {
		name    string
		unknown []byte
		want    int // values returned
	}{
		{"packed length not a multiple of four", protowire.AppendBytes(protowire.AppendTag(nil, fieldHistoryPowerIn, protowire.BytesType), []byte{1, 2, 3}), 0},
		{"packed length past the end", protowire.AppendVarint(protowire.AppendTag(nil, fieldHistoryPowerIn, protowire.BytesType), 8), 0},
		{"truncated fixed32", append(protowire.AppendTag(nil, fieldHistoryPowerIn, protowire.Fixed32Type), 1), 0},
		{"malformed tag after values drops them all", append(prFixed32(nil, fieldHistoryPowerIn, 1), 0x80), 0},
		{"truncated other field drops them all", protowire.AppendTag(prFixed32(nil, fieldHistoryPowerIn, 1), 7, protowire.VarintType), 0},
		{"other field number as fixed32 is skipped", prFixed32(prFixed32(nil, 1011, 1), fieldHistoryPowerIn, 2), 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := readFloats(c.unknown, fieldHistoryPowerIn); len(got) != c.want {
				t.Errorf("got %v, want %d values", got, c.want)
			}
		})
	}
}

func TestDeriveLinkStateThresholds(t *testing.T) {
	cases := []struct {
		drop       float64
		obstructed bool
		want       string
	}{
		{0, false, LinkStateOnline},
		{DropRateDegradedThreshold, false, LinkStateOnline},
		{math.Nextafter(DropRateDegradedThreshold, 1), false, LinkStateDegraded},
		{math.Nextafter(DropRateNoSignalThreshold, 0), false, LinkStateDegraded},
		{DropRateNoSignalThreshold, false, LinkStateNoSignal},
		{1, false, LinkStateNoSignal},
		{1, true, LinkStateObstructed},
		{0, true, LinkStateObstructed},
	}
	for _, c := range cases {
		if got := deriveLinkState(c.drop, c.obstructed); got != c.want {
			t.Errorf("deriveLinkState(%v, %v) = %q, want %q", c.drop, c.obstructed, got, c.want)
		}
	}
}

func TestNewCollector(t *testing.T) {
	prCaptureLog(t) // the fake announces itself
	fake, err := newCollector(true, "ignored")
	if err != nil {
		t.Fatal(err)
	}
	if _, isFake := fake.(*FakeCollector); !isFake {
		t.Errorf("-fake gave %T, want *FakeCollector", fake)
	}
	if err := fake.Close(); err != nil {
		t.Errorf("fake Close: %v", err)
	}

	// grpc.NewClient connects lazily, so this opens no socket.
	live, err := newCollector(false, "127.0.0.1:9200")
	if err != nil {
		t.Fatal(err)
	}
	if _, isLive := live.(*StarlinkCollector); !isLive {
		t.Errorf("live dish gave %T, want *StarlinkCollector", live)
	}
	if err := live.Close(); err != nil {
		t.Errorf("live Close: %v", err)
	}
}
