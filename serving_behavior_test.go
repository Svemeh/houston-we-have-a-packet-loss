package main

import (
	"bytes"
	"context"
	"errors"
	"math"
	"path/filepath"
	"testing"
	"time"

	device "github.com/starlink-community/starlink-grpc-go/pkg/spacex.com/api/device"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
)

// skDeviceClient fakes the dish's gRPC Handle call; any other method panics through the nil embedded interface.
type skDeviceClient struct {
	device.DeviceClient
	requests [][]byte // raw unknown bytes of each request
	reply    []byte   // raw unknown bytes of the response
	err      error
}

func (fake *skDeviceClient) Handle(_ context.Context, request *device.Request, _ ...grpc.CallOption) (*device.Response, error) {
	fake.requests = append(fake.requests, append([]byte(nil), request.ProtoReflect().GetUnknown()...))
	if fake.err != nil {
		return nil, fake.err
	}
	response := &device.Response{}
	response.ProtoReflect().SetUnknown(fake.reply)
	return response, nil
}

func TestSkCollectorObstructionMap(t *testing.T) {
	snr := []float32{-1, 1, 0.5, 0, -1, 1, 1, 1, -1}
	wrapped := protowire.AppendTag(nil, 1, protowire.VarintType) // an unrelated field first
	wrapped = protowire.AppendVarint(wrapped, 3)
	wrapped = protowire.AppendTag(wrapped, fieldResponseGetObstructionMap, protowire.BytesType)
	wrapped = protowire.AppendBytes(wrapped, encodeObstructionMap(3, 3, snr, obstructionFrameEarth, true))
	refused := errors.New("unavailable")

	// Tag for field 2008, length-delimited (2008<<3|2 = 16066 as a varint), then an empty payload.
	wantRequest := []byte{0xC2, 0x7D, 0x00}
	cases := []struct {
		name    string
		reply   []byte
		err     error
		wantErr bool
	}{
		{name: "map returned", reply: wrapped},
		{name: "no map field", reply: protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 3), wantErr: true},
		{name: "empty response", wantErr: true},
		{name: "map unparsable", reply: protowire.AppendBytes(protowire.AppendTag(nil, fieldResponseGetObstructionMap, protowire.BytesType), []byte{0xff}), wantErr: true},
		{name: "dish refuses", err: refused, wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fake := &skDeviceClient{reply: c.reply, err: c.err}
			collector := &StarlinkCollector{deviceClient: fake}
			got, err := collector.ObstructionMap(context.Background())
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if c.err != nil && !errors.Is(err, c.err) {
				t.Errorf("error %v does not wrap the dish's error", err)
			}
			if len(fake.requests) != 1 || !bytes.Equal(fake.requests[0], wantRequest) {
				t.Errorf("request bytes %x, want %x", fake.requests, wantRequest)
			}
			if c.wantErr {
				return
			}
			if got.Rows != 3 || got.Cols != 3 || got.MaxThetaDeg != 80 || got.Frame != obstructionFrameEarth || len(got.SNR) != 9 || got.SNR[2] != 0.5 {
				t.Errorf("map = %+v", got)
			}
		})
	}
}

func TestSkCollectorClearObstructionMap(t *testing.T) {
	// Tag for field 2017, length-delimited (2017<<3|2 = 16138 as a varint), then an empty payload.
	wantRequest := []byte{0x8A, 0x7E, 0x00}
	refused := errors.New("permission denied")
	for _, dishErr := range []error{nil, refused} {
		fake := &skDeviceClient{err: dishErr}
		err := (&StarlinkCollector{deviceClient: fake}).ClearObstructionMap(context.Background())
		if !errors.Is(err, dishErr) || (dishErr == nil) != (err == nil) {
			t.Errorf("dish error %v: got %v", dishErr, err)
		}
		if len(fake.requests) != 1 || !bytes.Equal(fake.requests[0], wantRequest) {
			t.Errorf("request bytes %x, want %x", fake.requests, wantRequest)
		}
	}
}

func TestSkFindBytesField(t *testing.T) {
	const field = 2008
	bytesField := func(raw []byte, number protowire.Number, payload []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(raw, number, protowire.BytesType), payload)
	}
	varintField := func(raw []byte, number protowire.Number, value uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(raw, number, protowire.VarintType), value)
	}
	cases := []struct {
		name   string
		raw    []byte
		want   []byte
		wantOK bool
	}{
		{name: "empty input"},
		{name: "only the field", raw: bytesField(nil, field, []byte("abc")), want: []byte("abc"), wantOK: true},
		{name: "empty payload", raw: bytesField(nil, field, nil), want: []byte{}, wantOK: true},
		{name: "after other fields", raw: bytesField(varintField(bytesField(nil, 7, []byte("xx")), 1, 300), field, []byte{9}), want: []byte{9}, wantOK: true},
		{name: "first of two wins", raw: bytesField(bytesField(nil, field, []byte{1}), field, []byte{2}), want: []byte{1}, wantOK: true},
		{name: "same number, wrong wire type", raw: varintField(nil, field, 5)},
		{name: "wrong type, then right type", raw: bytesField(varintField(nil, field, 5), field, []byte{4}), want: []byte{4}, wantOK: true},
		{name: "different field only", raw: bytesField(nil, 2015, []byte{1})},
		{name: "malformed tag", raw: []byte{0xff}},
		{name: "truncated payload", raw: protowire.AppendVarint(protowire.AppendTag(nil, field, protowire.BytesType), 10)},
		{name: "truncated field before ours", raw: append(protowire.AppendVarint(protowire.AppendTag(nil, 3, protowire.BytesType), 10), 1)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := findBytesField(c.raw, field)
			if ok != c.wantOK || (c.wantOK && !bytes.Equal(got, c.want)) {
				t.Errorf("got %v, %v; want %v, %v", got, ok, c.want, c.wantOK)
			}
		})
	}
}

func TestSkParseObstructionMap(t *testing.T) {
	nine := []float32{-1, 1, 0.5, 0, -1, 1, 1, 1, -1}
	fixed32 := func(raw []byte, number protowire.Number, value float32) []byte {
		return protowire.AppendFixed32(protowire.AppendTag(raw, number, protowire.Fixed32Type), math.Float32bits(value))
	}
	varint := func(raw []byte, number protowire.Number, value uint64) []byte {
		return protowire.AppendVarint(protowire.AppendTag(raw, number, protowire.VarintType), value)
	}
	cellsPacked := func(values []float32) []byte {
		var packed []byte
		for _, value := range values {
			packed = protowire.AppendFixed32(packed, math.Float32bits(value))
		}
		return packed
	}
	build := func(rows, cols uint64, maxTheta float32, packed []byte) []byte {
		raw := varint(nil, 1, rows)
		raw = varint(raw, 2, cols)
		raw = protowire.AppendBytes(protowire.AppendTag(raw, 3, protowire.BytesType), packed)
		raw = fixed32(raw, 5, maxTheta)
		return varint(raw, 6, obstructionFrameEarth)
	}
	cases := []struct {
		name      string
		raw       []byte
		wantErr   bool
		wantRows  int
		wantCols  int
		wantCells int
		wantFrame int
	}{
		{name: "packed", raw: encodeObstructionMap(3, 3, nine, obstructionFrameEarth, true), wantRows: 3, wantCols: 3, wantCells: 9, wantFrame: obstructionFrameEarth},
		{name: "unpacked", raw: encodeObstructionMap(3, 3, nine, 2, false), wantRows: 3, wantCols: 3, wantCells: 9, wantFrame: 2},
		{name: "non-square", raw: encodeObstructionMap(3, 2, nine[:6], obstructionFrameEarth, true), wantRows: 3, wantCols: 2, wantCells: 6, wantFrame: obstructionFrameEarth},
		{name: "unknown fields skipped", raw: append(protowire.AppendBytes(protowire.AppendTag(nil, 9, protowire.BytesType), []byte("future")),
			encodeObstructionMap(3, 3, nine, obstructionFrameEarth, true)...), wantRows: 3, wantCols: 3, wantCells: 9, wantFrame: obstructionFrameEarth},
		{name: "no frame field means frame 0", raw: varint(varint(protowire.AppendBytes(protowire.AppendTag(fixed32(nil, 5, 80), 3, protowire.BytesType), cellsPacked(nine[:4])), 1, 2), 2, 2),
			wantRows: 2, wantCols: 2, wantCells: 4, wantFrame: 0},
		// A packed run with 1-3 stray bytes at the end keeps the whole cells and drops the rest.
		{name: "packed run with stray trailing bytes", raw: build(3, 3, 80, append(cellsPacked(nine), 0xAA, 0xBB)), wantRows: 3, wantCols: 3, wantCells: 9, wantFrame: obstructionFrameEarth},
		{name: "empty input", raw: nil, wantErr: true},
		{name: "one row is not a map", raw: encodeObstructionMap(1, 9, nine, obstructionFrameEarth, true), wantErr: true},
		{name: "missing cell", raw: encodeObstructionMap(3, 3, nine[:8], obstructionFrameEarth, true), wantErr: true},
		{name: "extra cell", raw: encodeObstructionMap(3, 3, append(append([]float32(nil), nine...), 1), obstructionFrameEarth, true), wantErr: true},
		{name: "zero max theta", raw: build(3, 3, 0, cellsPacked(nine)), wantErr: true},
		{name: "negative max theta", raw: build(3, 3, -10, cellsPacked(nine)), wantErr: true},
		{name: "malformed tag", raw: []byte{0xff}, wantErr: true},
		{name: "truncated varint", raw: append(protowire.AppendTag(nil, 1, protowire.VarintType), 0x80), wantErr: true},
		{name: "truncated fixed32 cell", raw: append(protowire.AppendTag(nil, 3, protowire.Fixed32Type), 1, 2), wantErr: true},
		{name: "truncated max theta", raw: append(protowire.AppendTag(nil, 5, protowire.Fixed32Type), 1), wantErr: true},
		{name: "truncated packed run", raw: append(protowire.AppendTag(nil, 3, protowire.BytesType), 40, 1, 2), wantErr: true},
		{name: "truncated unknown field", raw: append(protowire.AppendTag(nil, 9, protowire.BytesType), 40), wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := parseObstructionMap(c.raw)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if c.wantErr {
				if got.Rows != 0 || got.SNR != nil {
					t.Errorf("error with a partial map: %+v", got)
				}
				return
			}
			if got.Rows != c.wantRows || got.Cols != c.wantCols || len(got.SNR) != c.wantCells || got.Frame != c.wantFrame || got.MaxThetaDeg != 80 {
				t.Errorf("got %dx%d, %d cells, frame %d, max theta %v", got.Rows, got.Cols, len(got.SNR), got.Frame, got.MaxThetaDeg)
			}
			for i := range got.SNR {
				if got.SNR[i] != nine[i] {
					t.Errorf("cell %d = %v, want %v", i, got.SNR[i], nine[i])
				}
			}
		})
	}
}

func TestSkPixelDirection(t *testing.T) {
	cases := []struct {
		name             string
		row, col, rows   int
		maxTheta         float64
		wantAz, wantElev float64 // wantAz < 0: azimuth undefined (zenith)
	}{
		{"centre of 3x3", 1, 1, 3, 80, -1, 90},
		{"top edge is north", 0, 1, 3, 80, 0, 10},
		{"right edge is east", 1, 2, 3, 80, 90, 10},
		{"bottom edge is south", 2, 1, 3, 80, 180, 10},
		{"left edge is west", 1, 0, 3, 80, 270, 10},
		{"north-east corner lies past max theta", 0, 2, 3, 80, 45, 90 - math.Sqrt2*80},
		{"south-west corner", 2, 0, 3, 80, 225, 90 - math.Sqrt2*80},
		{"north-west corner", 0, 0, 3, 80, 315, 90 - math.Sqrt2*80},
		{"halfway north on 121 grid", 30, 60, 121, 80, 0, 50},
		{"max theta 90 reaches the horizon", 61, 122, 123, 90, 90, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			azimuth, elevation := pixelDirection(c.row, c.col, c.rows, c.maxTheta)
			if math.Abs(elevation-c.wantElev) > 1e-9 {
				t.Errorf("elevation %v, want %v", elevation, c.wantElev)
			}
			if c.wantAz >= 0 && math.Abs(azimuth-c.wantAz) > 1e-9 {
				t.Errorf("azimuth %v, want %v", azimuth, c.wantAz)
			}
			if azimuth < 0 || azimuth >= 360 {
				t.Errorf("azimuth %v outside [0, 360)", azimuth)
			}
		})
	}
}

func TestSkMedianOf(t *testing.T) {
	cases := []struct {
		name   string
		values []float64
		want   float64
	}{
		{"single", []float64{5}, 5},
		{"odd, unsorted", []float64{3, 1, 2}, 2},
		{"even takes the upper middle", []float64{4, 1, 3, 2}, 3},
		{"outlier ignored", []float64{0.1, 0.2, 90, 0.3, 0.2}, 0.2},
		{"negative values", []float64{-3, -1, -2}, -2},
	}
	for _, c := range cases {
		input := append([]float64(nil), c.values...)
		if got := medianOf(input); got != c.want {
			t.Errorf("%s: medianOf(%v) = %v, want %v", c.name, c.values, got, c.want)
		}
		for i := range input {
			if input[i] != c.values[i] {
				t.Errorf("%s: input reordered to %v", c.name, input)
				break
			}
		}
	}
}

func TestSkClassifyMatchBoundaries(t *testing.T) {
	fit := func(deg float64) *ServingCandidate { return &ServingCandidate{FitDeg: deg} }
	cases := []struct {
		name           string
		best, runnerUp *ServingCandidate
		want           string
	}{
		{"nothing to match", nil, nil, ServingNoElements},
		{"no best but a runner-up", nil, fit(1), ServingNoElements},
		{"fit exactly at the limit", fit(ServingMaxFitDeg), nil, ServingMatched},
		{"fit just over the limit", fit(ServingMaxFitDeg + 0.01), nil, ServingAmbiguous},
		{"margin exactly at the limit", fit(0.5), fit(0.5 + ServingMinMarginDeg), ServingMatched},
		{"margin just under the limit", fit(0.5), fit(0.5 + ServingMinMarginDeg - 0.01), ServingAmbiguous},
		{"perfect fit, tied runner-up", fit(0), fit(0), ServingAmbiguous},
		{"loose fit, clear margin", fit(3), fit(30), ServingAmbiguous},
	}
	for _, c := range cases {
		if got := classifySlot(c.best, c.runnerUp, 0); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestSkClassifySlotBoundaries(t *testing.T) {
	tight, loose := &ServingCandidate{FitDeg: 0.5}, &ServingCandidate{FitDeg: 5}
	cases := []struct {
		name           string
		best, runnerUp *ServingCandidate
		age            time.Duration
		want           string
	}{
		{"matched with fresh elements", tight, nil, time.Hour, ServingMatched},
		{"matched with ancient elements stays matched", tight, nil, 30 * 24 * time.Hour, ServingMatched},
		{"ambiguous at exactly the age limit", loose, nil, ServingMaxElementAge, ServingAmbiguous},
		{"ambiguous just past the age limit", loose, nil, ServingMaxElementAge + time.Nanosecond, ServingStaleElements},
		{"no candidates with old elements", nil, nil, ServingMaxElementAge + time.Hour, ServingStaleElements},
		{"no candidates and no elements at all", nil, nil, -1, ServingNoElements},
	}
	for _, c := range cases {
		if got := classifySlot(c.best, c.runnerUp, c.age); got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

func TestSkArcPoints(t *testing.T) {
	start := time.Unix(1793488482, 0)
	pixels := []arcPixel{
		{at: start.Add(800 * time.Millisecond), azimuthDeg: 12.3456, elevationDeg: 45.6789},
		{at: start.Add(1800*time.Millisecond + 700*time.Microsecond), azimuthDeg: 359.999, elevationDeg: 0.004},
		{at: start.Add(-200 * time.Millisecond), azimuthDeg: 0.006, elevationDeg: 89.996},
	}
	want := []ArcPoint{
		{OffsetMs: 800, AzimuthDeg: 12.35, ElevationDeg: 45.68},
		{OffsetMs: 1800, AzimuthDeg: 360, ElevationDeg: 0},
		{OffsetMs: -200, AzimuthDeg: 0.01, ElevationDeg: 90},
	}
	got := arcPoints(start, pixels)
	if len(got) != len(want) {
		t.Fatalf("got %d points, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("point %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if empty := arcPoints(start, nil); empty == nil || len(empty) != 0 {
		t.Errorf("no pixels: %#v, want an empty slice", empty)
	}
}

func TestSkLookAnglesRoundToTheSecond(t *testing.T) {
	tracked := skTracked(t)
	observer := observerUnder(tracked[0].propagator, skMoment)
	look := func(at time.Time) [3]float64 {
		azimuth, elevation, rangeKm, ok := lookAngles(tracked[0].propagator, observer, at)
		if !ok {
			t.Fatalf("propagation failed at %v", at)
		}
		return [3]float64{azimuth, elevation, rangeKm}
	}
	whole, next := look(skMoment), look(skMoment.Add(time.Second))
	if whole == next {
		t.Fatal("test geometry: the satellite did not move in a second")
	}
	cases := []struct {
		offset time.Duration
		want   [3]float64
	}{
		{400 * time.Millisecond, whole},
		{-400 * time.Millisecond, whole},
		{600 * time.Millisecond, next},
	}
	for _, c := range cases {
		if got := look(skMoment.Add(c.offset)); got != c.want {
			t.Errorf("offset %v: %v, want %v", c.offset, got, c.want)
		}
	}
	if got := look(skMoment.In(time.FixedZone("UTC-5", -5*3600))); got != whole {
		t.Errorf("time zone changed the answer: %v vs %v", got, whole)
	}
}

func TestSkServingCandidates(t *testing.T) {
	tracked := skTracked(t)
	observer := observerUnder(tracked[0].propagator, skMoment)
	cases := []struct {
		name         string
		source       string
		minElevation float64
		wantOK       bool
		wantNames    []string
	}{
		{"no location", "", 5, false, nil},
		{"high pass clears a 5 degree mask", LocationFromSettings, 5, true, []string{"STARLINK-1008"}},
		{"nothing clears a 90 degree mask", LocationFromEnv, 90, true, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sky := NewSkyTracker(observer, c.source)
			sky.storeElements(tracked, 3, skMoment)
			candidates, gotObserver, ok := sky.servingCandidates(skMoment, c.minElevation)
			if ok != c.wantOK || gotObserver != observer {
				t.Fatalf("ok %v observer %+v, want %v %+v", ok, gotObserver, c.wantOK, observer)
			}
			var names []string
			for _, candidate := range candidates {
				names = append(names, candidate.name)
			}
			if len(names) != len(c.wantNames) || (len(names) > 0 && names[0] != c.wantNames[0]) {
				t.Errorf("candidates %v, want %v", names, c.wantNames)
			}
		})
	}
}

func TestSkMatchArcWithoutCandidates(t *testing.T) {
	pixels := []arcPixel{{at: skMoment, azimuthDeg: 10, elevationDeg: 50}}
	if best, runnerUp := matchArc(pixels, nil, Observer{}); best != nil || runnerUp != nil {
		t.Errorf("no candidates: %+v, %+v", best, runnerUp)
	}
	tracked := skTracked(t)
	observer := observerUnder(tracked[0].propagator, skMoment)
	best, runnerUp := matchArc(syntheticArc(tracked[0].propagator, observer, skMoment, 0), tracked[:1], observer)
	if best == nil || runnerUp != nil || best.Satellite != "STARLINK-1008" || best.NoradID != 44714 || best.TimeOffsetS != 0 || best.FitDeg != 0 {
		t.Errorf("one candidate tracing its own arc: %+v, runner-up %+v", best, runnerUp)
	}
}

// skMapSource serves one reading per ObstructionMap call; err entries fail that read.
type skMapSource struct {
	clearErr error
	reads    []ObstructionMap
	readErrs []error
	cleared  int
	read     int
}

func (source *skMapSource) ClearObstructionMap(context.Context) error {
	source.cleared++
	return source.clearErr
}

func (source *skMapSource) ObstructionMap(context.Context) (ObstructionMap, error) {
	index := source.read
	source.read++
	if index < len(source.readErrs) && source.readErrs[index] != nil {
		return ObstructionMap{}, source.readErrs[index]
	}
	return source.reads[min(index, len(source.reads)-1)], nil
}

// skArcMap draws a line of traced cells along row 40 of a 123x123 map.
func skArcMap(cells int) ObstructionMap {
	traced := blankMap(obstructionFrameEarth)
	for col := 60; col < 60+cells; col++ {
		traced.SNR[40*123+col] = 1
	}
	return traced
}

// skTracedReads returns the 14 cumulative map reads the dish would give while sat traces its arc from start.
func skTracedReads(sat trackedSatellite, observer Observer, start time.Time) (reads []ObstructionMap, distinctCells int) {
	traced := blankMap(obstructionFrameEarth)
	const centre = 61.0
	for read := 1; read <= ServingReadsPerSlot; read++ {
		at := start.Add(ServingClearDelay + time.Duration(read)*ServingReadInterval - ServingReadInterval/2)
		azimuthDeg, elevationDeg, _, _ := lookAngles(sat.propagator, observer, at)
		radius := (90 - elevationDeg) / 80
		row := int(math.Round(centre - radius*math.Cos(azimuthDeg*math.Pi/180)*centre))
		col := int(math.Round(centre + radius*math.Sin(azimuthDeg*math.Pi/180)*centre))
		if traced.SNR[row*123+col] < 0 {
			distinctCells++
		}
		traced.SNR[row*123+col] = 1
		reads = append(reads, ObstructionMap{Rows: 123, Cols: 123, SNR: append([]float32(nil), traced.SNR...), MaxThetaDeg: 80, Frame: obstructionFrameEarth})
	}
	return reads, distinctCells
}

func TestSkObserveSlotMatchesATracedArc(t *testing.T) {
	tracked := skTracked(t)
	start := skMoment
	observer := observerUnder(tracked[0].propagator, start)
	sky := NewSkyTracker(observer, LocationFromSettings)
	sky.storeElements(tracked, 3, time.Now())
	reads, distinct := skTracedReads(tracked[0], observer, start)
	if distinct < ServingMinPixels {
		t.Fatalf("test geometry: only %d distinct cells", distinct)
	}

	slot, ok := testServingTracker(&skMapSource{reads: reads}, sky, start).observeSlot(context.Background(), start)
	if !ok {
		t.Fatal("slot cut short")
	}
	if slot.Status != ServingMatched || slot.Best == nil || slot.Best.Satellite != "STARLINK-1008" || slot.Best.NoradID != 44714 {
		t.Fatalf("slot = %+v best %+v", slot, slot.Best)
	}
	if slot.Pixels != distinct || slot.Arc != nil || slot.ElementsAgeH != 0 || !slot.Start.Equal(start) || slot.Error != "" {
		t.Errorf("slot = %+v", slot)
	}
	if slot.Best.TimeOffsetS < -1 || slot.Best.TimeOffsetS > 1 || slot.Best.FitDeg > ServingMaxFitDeg {
		t.Errorf("best = %+v, want a tight fit near offset 0", slot.Best)
	}
}

func TestSkObserveSlotOutcomes(t *testing.T) {
	start := time.Unix(1793488482, 0)
	located := NewSkyTracker(Observer{LatitudeDeg: 60.2, LongitudeDeg: 12.1}, LocationFromSettings)
	unlocated := NewSkyTracker(Observer{}, "")
	readFailed := errors.New("read timed out")
	failEvery := make([]error, ServingReadsPerSlot)
	for i := range failEvery {
		failEvery[i] = readFailed
	}
	failAllButLast := append([]error(nil), failEvery[:ServingReadsPerSlot-1]...)

	// A cell that first shows on read k is stamped half a read interval before read k.
	growing := func() []ObstructionMap {
		var reads []ObstructionMap
		traced := blankMap(obstructionFrameEarth)
		for read := 1; read <= ServingReadsPerSlot; read++ {
			if read == 3 || read == 1 {
				traced.SNR[50*123+60+read] = 1
			}
			if read == 5 {
				for col := 70; col < 75; col++ {
					traced.SNR[50*123+col] = 0.2
				}
			}
			reads = append(reads, ObstructionMap{Rows: 123, Cols: 123, SNR: append([]float32(nil), traced.SNR...), MaxThetaDeg: 80, Frame: obstructionFrameEarth})
		}
		return reads
	}()

	cases := []struct {
		name       string
		sky        *SkyTracker
		source     *skMapSource
		wantStatus string
		wantError  string
		wantPixels int
		wantArcMs  []int
		wantReads  int
	}{
		{name: "every read fails", sky: located, source: &skMapSource{reads: []ObstructionMap{skArcMap(10)}, readErrs: failEvery},
			wantStatus: ServingError, wantError: "read timed out", wantReads: ServingReadsPerSlot},
		{name: "only the last read works", sky: located, source: &skMapSource{reads: []ObstructionMap{skArcMap(6)}, readErrs: failAllButLast},
			wantStatus: ServingNoElements, wantPixels: 6, wantArcMs: []int{13800, 13800, 13800, 13800, 13800, 13800}, wantReads: ServingReadsPerSlot},
		{name: "four pixels are too few", sky: located, source: &skMapSource{reads: []ObstructionMap{skArcMap(4)}},
			wantStatus: ServingFewPixels, wantPixels: 4, wantArcMs: []int{800, 800, 800, 800}, wantReads: ServingReadsPerSlot},
		{name: "five pixels but no location", sky: unlocated, source: &skMapSource{reads: []ObstructionMap{skArcMap(5)}},
			wantStatus: ServingNoLocation, wantPixels: 5, wantArcMs: []int{800, 800, 800, 800, 800}, wantReads: ServingReadsPerSlot},
		{name: "arc stamped by first sighting", sky: located, source: &skMapSource{reads: growing},
			wantStatus: ServingNoElements, wantPixels: 7, wantArcMs: []int{800, 2800, 4800, 4800, 4800, 4800, 4800}, wantReads: ServingReadsPerSlot},
		{name: "clear fails", sky: located, source: &skMapSource{clearErr: errors.New("busy"), reads: []ObstructionMap{skArcMap(10)}},
			wantStatus: ServingError, wantError: "busy", wantReads: 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			slot, ok := testServingTracker(c.source, c.sky, start).observeSlot(context.Background(), start)
			if !ok {
				t.Fatal("slot cut short")
			}
			if slot.Status != c.wantStatus || slot.Error != c.wantError || slot.Pixels != c.wantPixels || c.source.read != c.wantReads || c.source.cleared != 1 {
				t.Errorf("slot %+v after %d reads, %d clears", slot, c.source.read, c.source.cleared)
			}
			if len(slot.Arc) != len(c.wantArcMs) {
				t.Fatalf("arc %+v, want offsets %v", slot.Arc, c.wantArcMs)
			}
			for i, point := range slot.Arc {
				if point.OffsetMs != c.wantArcMs[i] {
					t.Errorf("arc[%d] at %d ms, want %d", i, point.OffsetMs, c.wantArcMs[i])
				}
			}
		})
	}
}

func TestSkObserveSlotStopsWithContext(t *testing.T) {
	start := time.Unix(1793488482, 0)
	sky := NewSkyTracker(Observer{LatitudeDeg: 60.2, LongitudeDeg: 12.1}, LocationFromSettings)

	source := &skMapSource{reads: []ObstructionMap{skArcMap(10)}}
	tracker := testServingTracker(source, sky, start)
	sleeps := 0
	tracker.sleep = func(context.Context, time.Duration) bool { sleeps++; return sleeps < 4 }
	if _, ok := tracker.observeSlot(context.Background(), start); ok {
		t.Error("slot reported complete after the sleep was cut short")
	}
	if source.read != 3 {
		t.Errorf("%d reads before stopping, want 3", source.read)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	refusing := &skMapSource{clearErr: context.Canceled, reads: []ObstructionMap{skArcMap(10)}}
	if slot, ok := testServingTracker(refusing, sky, start).observeSlot(cancelled, start); ok {
		t.Errorf("clear failed because ctx ended, but the slot counts: %+v", slot)
	}
}

func TestSkServingTrackerLatestAndPrevious(t *testing.T) {
	tracker := &ServingTracker{}
	if _, ok := tracker.Latest(); ok {
		t.Error("latest before any slot")
	}
	if _, ok := tracker.Previous(); ok {
		t.Error("previous before any slot")
	}
	base := time.Unix(1793488482, 0)
	for i := 0; i < 3; i++ {
		tracker.record(ServingSlot{Start: base.Add(time.Duration(i) * 15 * time.Second), Status: ServingFewPixels})
		latest, latestOK := tracker.Latest()
		previous, previousOK := tracker.Previous()
		if !latestOK || !latest.Start.Equal(base.Add(time.Duration(i)*15*time.Second)) {
			t.Errorf("after %d slots latest = %+v, %v", i+1, latest, latestOK)
		}
		if previousOK != (i > 0) || (i > 0 && !previous.Start.Equal(base.Add(time.Duration(i-1)*15*time.Second))) {
			t.Errorf("after %d slots previous = %+v, %v", i+1, previous, previousOK)
		}
	}
	latest, _ := tracker.Latest()
	latest.Status = "mutated"
	if again, _ := tracker.Latest(); again.Status != ServingFewPixels {
		t.Error("Latest hands out the tracker's own copy")
	}
}

func TestSkNewServingTrackerMeasuresFloorFromPriorSlots(t *testing.T) {
	recent := time.Now().Add(-time.Hour)
	matched := func(at time.Time, elevation float64) ServingSlot {
		return ServingSlot{Start: at, Status: ServingMatched, Best: &ServingCandidate{ElevationDeg: elevation}}
	}
	repeat := func(n int, slot ServingSlot) []ServingSlot {
		slots := make([]ServingSlot, n)
		for i := range slots {
			slots[i] = slot
		}
		return slots
	}
	cases := []struct {
		name         string
		prior        []ServingSlot
		wantFloor    float64
		wantMeasured bool
	}{
		{"no history", nil, ServiceFloorElevationDeg, false},
		{"one slot short", repeat(ServingFloorMinSlots-1, matched(recent, 40)), ServiceFloorElevationDeg, false},
		{"enough slots", repeat(ServingFloorMinSlots, matched(recent, 40)), 40, true},
		{"one bad match cannot drag it down", append(repeat(ServingFloorMinSlots-1, matched(recent, 40)), matched(recent, 3)), 40, true},
		{"unmatched slots do not count", append(repeat(ServingFloorMinSlots-1, matched(recent, 40)),
			ServingSlot{Start: recent, Status: ServingAmbiguous, Best: &ServingCandidate{ElevationDeg: 5}}), ServiceFloorElevationDeg, false},
		{"matched without a best does not count", append(repeat(ServingFloorMinSlots-1, matched(recent, 40)),
			ServingSlot{Start: recent, Status: ServingMatched}), ServiceFloorElevationDeg, false},
		{"history older than retention is ignored", repeat(ServingFloorMinSlots, matched(time.Now().Add(-LogRetention-time.Hour), 40)), ServiceFloorElevationDeg, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sky := NewSkyTracker(Observer{}, "")
			NewServingTracker(&skMapSource{}, sky, nil, time.Second, c.prior, nil)
			snapshot := sky.Snapshot(time.Now())
			if got := sky.ServiceFloor(); got != c.wantFloor || snapshot.ServiceFloorMeasured != c.wantMeasured {
				t.Errorf("floor %v measured %v, want %v measured %v", got, snapshot.ServiceFloorMeasured, c.wantFloor, c.wantMeasured)
			}
		})
	}
}

func TestSkServingTrackerRun(t *testing.T) {
	// Slots start 12 s past each 15 s Unix boundary; 1793488467 is one, so the next two are +15 and +30.
	clockStart := time.Unix(1793488467, 0)
	firstSlot, secondSlot := clockStart.Add(15*time.Second), clockStart.Add(30*time.Second)
	sleepsPerSlot := 1 + ServingReadsPerSlot

	cases := []struct {
		name        string
		source      *skMapSource
		sleepsAllow int
		cancelled   bool
		wantStarts  []time.Time
		wantStatus  string
	}{
		{name: "two slots then stop", source: &skMapSource{reads: []ObstructionMap{skArcMap(2)}}, sleepsAllow: 2 * sleepsPerSlot,
			wantStarts: []time.Time{firstSlot, secondSlot}, wantStatus: ServingFewPixels},
		{name: "stopped before the first slot", source: &skMapSource{reads: []ObstructionMap{skArcMap(2)}}, sleepsAllow: 0},
		{name: "stopped mid-slot", source: &skMapSource{reads: []ObstructionMap{skArcMap(2)}}, sleepsAllow: 5},
		{name: "clear errors are logged as slots", source: &skMapSource{clearErr: errors.New("busy")}, sleepsAllow: 2,
			wantStarts: []time.Time{firstSlot, secondSlot}, wantStatus: ServingError},
		{name: "clear fails because ctx ended", source: &skMapSource{clearErr: context.Canceled}, sleepsAllow: 100, cancelled: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			logPath := filepath.Join(t.TempDir(), "serving.jsonl")
			logFile, err := OpenLogFile[ServingSlot](logPath)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { logFile.Close() })
			sky := NewSkyTracker(Observer{LatitudeDeg: 60.2, LongitudeDeg: 12.1}, LocationFromSettings)
			tracker := NewServingTracker(c.source, sky, logFile, time.Second, nil, nil)

			clock, sleeps := clockStart, 0
			tracker.now = func() time.Time { return clock }
			tracker.sleep = func(_ context.Context, wait time.Duration) bool {
				if sleeps++; sleeps > c.sleepsAllow {
					return false
				}
				clock = clock.Add(max(wait, 0))
				return true
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if c.cancelled {
				cancel()
			}

			done := make(chan struct{})
			go func() { tracker.Run(ctx); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("Run did not return")
			}

			logged, err := LoadSamplesSince[ServingSlot](logPath, clockStart.Add(-time.Hour))
			if err != nil {
				t.Fatal(err)
			}
			if len(logged) != len(c.wantStarts) {
				t.Fatalf("logged %d slots, want %d: %+v", len(logged), len(c.wantStarts), logged)
			}
			for i, slot := range logged {
				if !slot.Start.Equal(c.wantStarts[i]) || slot.Status != c.wantStatus {
					t.Errorf("logged slot %d = %v %s, want %v %s", i, slot.Start, slot.Status, c.wantStarts[i], c.wantStatus)
				}
			}
			latest, latestOK := tracker.Latest()
			previous, previousOK := tracker.Previous()
			switch len(c.wantStarts) {
			case 0:
				if latestOK || previousOK {
					t.Errorf("nothing finished, but latest %+v, previous %+v", latest, previous)
				}
			default:
				n := len(c.wantStarts)
				if !latestOK || !latest.Start.Equal(c.wantStarts[n-1]) {
					t.Errorf("latest = %+v", latest)
				}
				if n > 1 && (!previousOK || !previous.Start.Equal(c.wantStarts[n-2])) {
					t.Errorf("previous = %+v", previous)
				}
			}
		})
	}
}
