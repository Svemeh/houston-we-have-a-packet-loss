package main

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	device "github.com/starlink-community/starlink-grpc-go/pkg/spacex.com/api/device"
	"google.golang.org/protobuf/encoding/protowire"
)

// prHistory wraps raw unknown-field bytes in a history message.
func prHistory(unknown []byte) *device.DishGetHistoryResponse {
	history := &device.DishGetHistoryResponse{}
	history.ProtoReflect().SetUnknown(unknown)
	return history
}

// prOutageField wraps one encoded DishOutage as a history outages entry.
func prOutageField(message []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(nil, fieldHistoryOutages, protowire.BytesType), message)
}

func TestReadOutagesErrorBranches(t *testing.T) {
	varintField := func(number protowire.Number, value uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(nil, number, protowire.VarintType), value)
	}
	cases := []struct {
		name      string
		unknown   []byte
		wantErr   bool
		wantCount int
	}{
		{"no unknown fields", nil, false, 0},
		{"unterminated tag", []byte{0x80}, true, 0},
		{"field number zero", []byte{0x00}, true, 0},
		{"unrelated field with a truncated value", protowire.AppendTag(nil, 7, protowire.VarintType), true, 0},
		{"outages field sent as a varint is skipped", varintField(fieldHistoryOutages, 5), false, 0},
		{"outage with a broken inner tag", prOutageField([]byte{0x80}), true, 0},
		{"outage with a truncated varint", prOutageField(append(protowire.AppendTag(nil, fieldOutageCause, protowire.VarintType), 0x80)), true, 0},
		{
			"outage with a truncated non-varint field",
			prOutageField(protowire.AppendVarint(protowire.AppendTag(nil, 9, protowire.BytesType), 5)),
			true, 0,
		},
		{
			"non-varint fields inside an outage are skipped",
			prOutageField(append(protowire.AppendBytes(protowire.AppendTag(nil, 9, protowire.BytesType), []byte("xx")), encodeOutage(6, 0, 0, false)...)),
			false, 1,
		},
		{"an error after a good outage drops the lot", append(prOutageField(encodeOutage(4, 0, 0, false)), 0x80), true, 0},
	}
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			outages, err := readOutages(prHistory(c.unknown), now)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if len(outages) != c.wantCount {
				t.Errorf("got %d outages, want %d", len(outages), c.wantCount)
			}
		})
	}
}

func TestParseOutageFields(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	// A GPS-clock zero is the GPS epoch, 1980-01-06, minus 18 leap seconds as Unix.
	gpsZero := time.Date(1980, 1, 5, 23, 59, 42, 0, time.UTC)
	unixStart := now.Add(-10 * time.Minute)

	cases := []struct {
		name    string
		message []byte
		want    DishOutage
	}{
		{
			name:    "empty message is an UNKNOWN outage at the GPS epoch",
			message: nil,
			want:    DishOutage{Cause: "UNKNOWN", Start: gpsZero, End: gpsZero},
		},
		{
			name:    "cause 12 has no name",
			message: encodeOutage(12, unixStart.UnixNano(), 0, false),
			want:    DishOutage{Cause: "CAUSE_12", Start: unixStart, End: unixStart, StartTimestampNs: unixStart.UnixNano()},
		},
		{
			name:    "every named cause, duration and switch",
			message: encodeOutage(14, unixStart.UnixNano(), uint64(2500*time.Millisecond), true),
			want: DishOutage{
				Cause: "INHIBIT_RF", Start: unixStart, End: unixStart.Add(2500 * time.Millisecond), DurationS: 2.5,
				DidSwitch: true, StartTimestampNs: unixStart.UnixNano(),
			},
		},
		{
			name:    "a later duplicate field wins",
			message: append(encodeOutage(4, unixStart.UnixNano(), 0, false), protowire.AppendVarint(protowire.AppendTag(nil, fieldOutageCause, protowire.VarintType), 6)...),
			want:    DishOutage{Cause: "OBSTRUCTED", Start: unixStart, End: unixStart, StartTimestampNs: unixStart.UnixNano()},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseOutage(c.message, now)
			if err != nil {
				t.Fatal(err)
			}
			if got.Cause != c.want.Cause || !got.Start.Equal(c.want.Start) || !got.End.Equal(c.want.End) ||
				got.DurationS != c.want.DurationS || got.DidSwitch != c.want.DidSwitch || got.StartTimestampNs != c.want.StartTimestampNs {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestOutageCauseNames(t *testing.T) {
	want := map[uint64]string{
		0: "UNKNOWN", 1: "BOOTING", 2: "STOWED", 3: "THERMAL_SHUTDOWN", 4: "NO_SCHEDULE",
		5: "NO_SATS", 6: "OBSTRUCTED", 7: "NO_DOWNLINK", 8: "NO_PINGS", 9: "ACTUATOR_ACTIVITY",
		10: "CABLE_TEST", 11: "SLEEPING", 12: "CAUSE_12", 13: "SKY_SEARCH", 14: "INHIBIT_RF", 15: "CAUSE_15",
	}
	now := time.Now()
	for cause, name := range want {
		got, err := parseOutage(encodeOutage(cause, now.UnixNano(), 0, false), now)
		if err != nil || got.Cause != name {
			t.Errorf("cause %d: got %q, %v; want %q", cause, got.Cause, err, name)
		}
	}
}

func TestDishTimeToTimeEdges(t *testing.T) {
	now := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	gpsOffset := (315964800 - 18) * time.Second
	cases := []struct {
		name string
		at   time.Time // the timestamp, read as Unix
		want time.Time
	}{
		{"recent Unix time is kept", now.Add(-time.Hour), now.Add(-time.Hour)},
		{"a future Unix time is kept", now.Add(time.Hour), now.Add(time.Hour)},
		{"just inside five years is Unix", now.Add(-gpsDetectionAge + time.Second), now.Add(-gpsDetectionAge + time.Second)},
		{"exactly five years old is taken as GPS", now.Add(-gpsDetectionAge), now.Add(-gpsDetectionAge).Add(gpsOffset)},
		{"a GPS reading lands on today", now.Add(-gpsOffset), now},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := dishTimeToTime(c.at.UnixNano(), now); !got.Equal(c.want) {
				t.Errorf("got %v, want %v", got.UTC(), c.want.UTC())
			}
		})
	}
}

func TestDishOutageSampleTimeIsTheStart(t *testing.T) {
	start := time.Date(2026, 9, 25, 12, 0, 0, 0, time.UTC)
	if got := (DishOutage{Start: start, End: start.Add(time.Minute)}).SampleTime(); !got.Equal(start) {
		t.Errorf("got %v, want %v", got, start)
	}
}

// prOutageSource is a fake dish outage list.
type prOutageSource struct {
	mutex     sync.Mutex
	outages   []DishOutage
	err       error
	calls     int
	deadlines []time.Duration // how far ahead each call's deadline was
	onCall    func()
}

func (source *prOutageSource) CollectOutages(ctx context.Context) ([]DishOutage, error) {
	source.mutex.Lock()
	source.calls++
	if deadline, ok := ctx.Deadline(); ok {
		source.deadlines = append(source.deadlines, time.Until(deadline))
	}
	onCall := source.onCall
	source.mutex.Unlock()
	if onCall != nil {
		onCall()
	}
	return append([]DishOutage(nil), source.outages...), source.err
}

func TestOutageLoopAppendsNewSettledOutages(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	outage := func(ns int64, start time.Time, length time.Duration, cause string) DishOutage {
		return DishOutage{StartTimestampNs: ns, Start: start, End: start.Add(length), DurationS: length.Seconds(), Cause: cause}
	}
	prior := outage(100, now.Add(-time.Hour), 2*time.Second, "NO_SCHEDULE")
	early := outage(200, now.Add(-40*time.Minute), time.Second, "OBSTRUCTED")
	later := outage(300, now.Add(-30*time.Minute), time.Second, "NO_SATS")
	growing := outage(250, now.Add(-2*time.Second), time.Second, "NO_PINGS") // ended under 5 s ago
	// The sentinel sorts last by dish timestamp, so once it is in the file
	// the whole poll has been handled.
	sentinel := outage(900, now.Add(-10*time.Minute), time.Second, "SENTINEL")

	dir := t.TempDir()
	logPath := prWriteLog(t, dir, "outages.jsonl", prior)
	logFile := prOpenLog[DishOutage](t, logPath)
	source := &prOutageSource{outages: []DishOutage{later, prior, early, growing, later, sentinel}}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		outageLoop(ctx, OutagePollInterval, source, logFile, logPath)
		close(done)
	}()
	prEventually(t, "the sentinel outage in the log", func() bool {
		lines := prReadLog[DishOutage](t, logPath)
		return len(lines) > 0 && lines[len(lines)-1].Cause == "SENTINEL"
	})
	cancel()
	<-done

	var got []int64
	for _, line := range prReadLog[DishOutage](t, logPath) {
		got = append(got, line.StartTimestampNs)
	}
	want := []int64{100, 200, 300, 900}
	if len(got) != len(want) {
		t.Fatalf("logged %v, want %v", got, want)
	}
	for index := range want {
		if got[index] != want[index] {
			t.Fatalf("logged %v, want %v", got, want)
		}
	}
	if len(source.deadlines) == 0 || source.deadlines[0] <= 0 || source.deadlines[0] > DefaultRequestTimeout {
		t.Errorf("poll deadlines %v, want one within %v", source.deadlines, DefaultRequestTimeout)
	}
}

func TestOutageLoopLogsPollErrorAndWritesNothing(t *testing.T) {
	logged := prCaptureLog(t)
	dir := t.TempDir()
	logPath := filepath.Join(dir, "outages.jsonl")
	logFile := prOpenLog[DishOutage](t, logPath)
	source := &prOutageSource{err: errors.New("dish unreachable")}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		outageLoop(ctx, OutagePollInterval, source, logFile, logPath)
		close(done)
	}()
	prEventually(t, "the poll error in the log", func() bool {
		return strings.Contains(logged.String(), "dish outages: dish unreachable")
	})
	cancel()
	<-done

	if lines := prReadLog[DishOutage](t, logPath); len(lines) != 0 {
		t.Errorf("logged %d outages after an error, want 0", len(lines))
	}
}

func TestOutageLoopDropsAPollCancelledMidway(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "outages.jsonl")
	logFile := prOpenLog[DishOutage](t, logPath)
	ctx, cancel := context.WithCancel(context.Background())
	settled := time.Now().Add(-time.Hour)
	source := &prOutageSource{
		outages: []DishOutage{{StartTimestampNs: 1, Start: settled, End: settled.Add(time.Second)}},
		onCall:  cancel, // shut down while the dish is answering
	}

	done := make(chan struct{})
	go func() {
		outageLoop(ctx, OutagePollInterval, source, logFile, logPath)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("outageLoop did not return after cancel")
	}
	if lines := prReadLog[DishOutage](t, logPath); len(lines) != 0 {
		t.Errorf("logged %d outages from a cancelled poll, want 0", len(lines))
	}
}
