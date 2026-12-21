package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// svT0 is a fixed instant the deterministic cases are built around.
var svT0 = time.Date(2026, 10, 31, 11, 0, 0, 0, time.UTC)

// svStamp is a minimal Timestamped payload for driving the generic handlers.
type svStamp struct {
	At time.Time `json:"at"`
	V  int       `json:"v"`
}

func (stamp svStamp) SampleTime() time.Time { return stamp.At }

// svSource is a SampleSource that hands back fixed samples and records every query it was asked.
type svSource[T Timestamped] struct {
	mutex   sync.Mutex
	samples []T
	err     error
	queries []SampleQuery
}

func (source *svSource[T]) Samples(_ context.Context, query SampleQuery) ([]T, error) {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	source.queries = append(source.queries, query)
	return source.samples, source.err
}

func (source *svSource[T]) asked() []SampleQuery {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	return append([]SampleQuery(nil), source.queries...)
}

// svFlushRecorder is a ResponseWriter that hands each flushed chunk to the test, so an SSE
// handler can be read frame by frame without racing on a shared buffer.
type svFlushRecorder struct {
	header  http.Header
	mutex   sync.Mutex
	pending bytes.Buffer
	frames  chan string
}

func svNewFlushRecorder() *svFlushRecorder {
	return &svFlushRecorder{header: http.Header{}, frames: make(chan string, 1024)}
}

func (recorder *svFlushRecorder) Header() http.Header { return recorder.header }
func (recorder *svFlushRecorder) WriteHeader(int)     {}
func (recorder *svFlushRecorder) Write(chunk []byte) (int, error) {
	recorder.mutex.Lock()
	defer recorder.mutex.Unlock()
	return recorder.pending.Write(chunk)
}
func (recorder *svFlushRecorder) Flush() {
	recorder.mutex.Lock()
	chunk := recorder.pending.String()
	recorder.pending.Reset()
	recorder.mutex.Unlock()
	recorder.frames <- chunk
}

func (recorder *svFlushRecorder) next(t *testing.T) string {
	t.Helper()
	select {
	case frame := <-recorder.frames:
		return frame
	case <-time.After(2 * time.Second):
		t.Fatal("no frame flushed within 2s")
		return ""
	}
}

// svNoFlushWriter is a ResponseWriter that cannot stream.
type svNoFlushWriter struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (writer *svNoFlushWriter) Header() http.Header         { return writer.header }
func (writer *svNoFlushWriter) WriteHeader(code int)        { writer.code = code }
func (writer *svNoFlushWriter) Write(b []byte) (int, error) { return writer.body.Write(b) }

// svRunStream runs a streaming handler until the returned stop is called, which
// cancels the request and fails the test if the handler doesn't return.
func svRunStream(t *testing.T, handler http.HandlerFunc) (*svFlushRecorder, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	recorder := svNewFlushRecorder()
	request := httptest.NewRequest(http.MethodGet, "/stream", nil).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		handler(recorder, request)
		close(done)
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Error("stream handler did not return after its request was cancelled")
			}
		})
	}
	t.Cleanup(stop)
	return recorder, stop
}

// svPoint marshals as {"n":N}, or fails to marshal when Fail is set.
type svPoint struct {
	N    int
	Fail bool
}

func (point svPoint) MarshalJSON() ([]byte, error) {
	if point.Fail {
		return nil, errors.New("unmarshalable")
	}
	return []byte(fmt.Sprintf(`{"n":%d}`, point.N)), nil
}

func svAssertStreamHeaders(t *testing.T, header http.Header) {
	t.Helper()
	want := map[string]string{"Content-Type": "text/event-stream", "Cache-Control": "no-cache", "Connection": "keep-alive"}
	for key, value := range want {
		if got := header.Get(key); got != value {
			t.Errorf("header %s = %q, want %q", key, got, value)
		}
	}
}

func TestSampleStreamBackfillThenLiveFrames(t *testing.T) {
	hub := NewHub[svPoint](10)
	hub.SeedHistory([]svPoint{{N: 1}, {N: 2}})
	recorder, stop := svRunStream(t, newSampleStreamHandler(hub))

	if got, want := recorder.next(t), "event: backfill\ndata: [{\"n\":1},{\"n\":2}]\n\n"; got != want {
		t.Fatalf("first frame %q, want %q", got, want)
	}
	svAssertStreamHeaders(t, recorder.Header())

	hub.PublishSample(svPoint{N: 3})
	if got, want := recorder.next(t), "data: {\"n\":3}\n\n"; got != want {
		t.Errorf("live frame %q, want %q", got, want)
	}
	hub.PublishSample(svPoint{Fail: true}) // skipped, not fatal
	hub.PublishSample(svPoint{N: 4})
	if got, want := recorder.next(t), "data: {\"n\":4}\n\n"; got != want {
		t.Errorf("frame after an unmarshalable sample %q, want %q", got, want)
	}
	stop()
}

func TestSampleStreamWithoutHistorySendsNoBackfill(t *testing.T) {
	cases := []struct {
		name      string
		retention int
		seed      []svPoint
	}{
		// Retaining nothing, so samples published before the subscriber attaches can't become a backfill.
		{"empty history", 0, nil},
		// Any backfill starts with the unmarshalable sample, so it is never sent.
		{"history that won't marshal", 10, []svPoint{{Fail: true}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hub := NewHub[svPoint](c.retention)
			hub.SeedHistory(c.seed)
			recorder, stop := svRunStream(t, newSampleStreamHandler(hub))

			// Publish until the subscriber is attached; nothing before it may be a backfill.
			deadline := time.Now().Add(2 * time.Second)
			var frame string
			for frame == "" && time.Now().Before(deadline) {
				hub.PublishSample(svPoint{N: 7})
				select {
				case frame = <-recorder.frames:
				case <-time.After(5 * time.Millisecond):
				}
			}
			if frame != "data: {\"n\":7}\n\n" {
				t.Errorf("first frame %q, want a plain data frame", frame)
			}
			stop()
		})
	}
}

func TestStreamHandlersRefuseWritersThatCannotFlush(t *testing.T) {
	handlers := map[string]http.HandlerFunc{
		"samples": newSampleStreamHandler(NewHub[svPoint](1)),
		"sky":     newSkyStreamHandler(NewSkyTracker(Observer{}, "")),
	}
	for name, handler := range handlers {
		t.Run(name, func(t *testing.T) {
			writer := &svNoFlushWriter{header: http.Header{}}
			handler(writer, httptest.NewRequest(http.MethodGet, "/stream", nil))
			if writer.code != http.StatusInternalServerError || writer.body.String() != "streaming unsupported\n" {
				t.Errorf("got %d %q, want 500 \"streaming unsupported\\n\"", writer.code, writer.body.String())
			}
			if got := writer.header.Get("Content-Type"); got == "text/event-stream" {
				t.Error("refused stream still claims to be an event stream")
			}
		})
	}
}

func TestSkyStreamSendsEachSnapshot(t *testing.T) {
	tracker := NewSkyTracker(Observer{}, "")
	recorder, stop := svRunStream(t, newSkyStreamHandler(tracker))

	snapshot := SkySnapshot{
		Timestamp:        svT0,
		LocationSet:      true,
		Objects:          []SkyObject{{Name: "STARLINK-1", AzimuthDeg: 10.5, ElevationDeg: 45, RangeKm: 700, InCone: true}},
		InConeCount:      1,
		TrackedCount:     3,
		CatalogCount:     9,
		ElementsAgeS:     60,
		ConeElevationDeg: 90,
		ServiceFloorDeg:  25,
		ConeIsAssumed:    true,
	}
	want := `data: {"timestamp":"2026-10-31T11:00:00Z","location_set":true,` +
		`"objects":[{"name":"STARLINK-1","az":10.5,"el":45,"range_km":700,"in_cone":true}],` +
		`"in_cone_count":1,"tracked_count":3,"catalog_count":9,"elements_age_s":60,"elements_are_stale":false,` +
		`"cone_azimuth_deg":0,"cone_elevation_deg":90,"service_floor_deg":25,"service_floor_measured":false,` +
		`"cone_is_assumed":true}` + "\n\n"

	deadline := time.Now().Add(2 * time.Second)
	var frame string
	for frame == "" && time.Now().Before(deadline) {
		tracker.broadcast(snapshot)
		select {
		case frame = <-recorder.frames:
		case <-time.After(5 * time.Millisecond):
		}
	}
	if frame != want {
		t.Errorf("frame\n %q\nwant\n %q", frame, want)
	}
	svAssertStreamHeaders(t, recorder.Header())
	stop()
	if tracker.hasSubscribers() {
		t.Error("the sky stream stayed subscribed after its request ended")
	}
}

func TestRawLogHandler(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "dishToPop.jsonl")
	content := "{\"a\":1}\nnot json at all\n{\"b\":2}" // served verbatim, corrupt line and missing newline included
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		path     string
		wantCode int
		wantBody string
		prefix   bool
	}{
		{"existing log is streamed verbatim", logPath, 200, content, false},
		{"missing log says so", filepath.Join(dir, "missing.jsonl"), 200, "# no telemetry recorded yet\n", false},
		{"unopenable log is a 500", filepath.Join(dir, "bad\x00name"), 500, "log unavailable: ", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			newRawLogHandler(c.path)(recorder, httptest.NewRequest(http.MethodGet, RouteLog, nil))
			if recorder.Code != c.wantCode {
				t.Errorf("status %d, want %d", recorder.Code, c.wantCode)
			}
			body := recorder.Body.String()
			if (c.prefix && !strings.HasPrefix(body, c.wantBody)) || (!c.prefix && body != c.wantBody) {
				t.Errorf("body %q, want %q (prefix=%v)", body, c.wantBody, c.prefix)
			}
			if got := recorder.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
				t.Errorf("Content-Type %q", got)
			}
			if c.wantCode == 200 && recorder.Header().Get("Cache-Control") != "no-cache" {
				t.Errorf("Cache-Control %q, want no-cache", recorder.Header().Get("Cache-Control"))
			}
		})
	}
}

func svGet(t *testing.T, handler http.HandlerFunc, target string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler(recorder, httptest.NewRequest(http.MethodGet, target, nil))
	return recorder
}

func svAssertJSONHeaders(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type %q, want application/json", got)
	}
	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control %q, want no-store", got)
	}
}

func TestHistoryHandlerAllRangeExactBody(t *testing.T) {
	source := &svSource[svStamp]{samples: []svStamp{
		{At: svT0, V: 1}, {At: svT0.Add(time.Minute), V: 2}, {At: svT0.Add(2 * time.Minute), V: 3},
	}}
	handler := newHistoryHandler(source, keepNewest[svStamp](15*time.Second), time.Hour, 2)

	for _, target := range []string{"/h", "/h?range=all", "/h?range=%20all%20"} {
		recorder := svGet(t, handler, target)
		requested := "all"
		if target == "/h" {
			requested = ""
		}
		want := `{"requested_range":"` + requested + `","window_start":"2026-10-31T11:00:00Z","bucket_width_ms":15000,` +
			`"raw_count":3,"kept_count":2,"samples":[{"at":"2026-10-31T11:01:00Z","v":2},{"at":"2026-10-31T11:02:00Z","v":3}]}` + "\n"
		if recorder.Code != 200 || recorder.Body.String() != want {
			t.Errorf("%s: %d %s\nwant %s", target, recorder.Code, recorder.Body.String(), want)
		}
		svAssertJSONHeaders(t, recorder)
	}
	for _, query := range source.asked() {
		if !query.Since.IsZero() || !query.Until.IsZero() {
			t.Errorf("an unbounded request queried %+v, want everything", query)
		}
	}
}

func TestHistoryHandlerRangeSetsWindow(t *testing.T) {
	cases := []struct {
		rangeParam string
		wantSpan   time.Duration
		maxRange   time.Duration
	}{
		{"15m", 15 * time.Minute, 24 * time.Hour},
		{"%2015m%20", 15 * time.Minute, 24 * time.Hour},
		{"1h30m", 90 * time.Minute, 24 * time.Hour},
		{"2d", 48 * time.Hour, 365 * 24 * time.Hour},
		{"0.5d", 12 * time.Hour, 24 * time.Hour},
		{"30d", 24 * time.Hour, 24 * time.Hour}, // clamped to maxRange
		{"25h", 24 * time.Hour, 24 * time.Hour},
		{"1e1d", 2 * time.Hour, 2 * time.Hour},
	}
	for _, c := range cases {
		t.Run(c.rangeParam, func(t *testing.T) {
			source := &svSource[svStamp]{samples: []svStamp{{At: svT0, V: 1}}}
			var gotStart, gotEnd time.Time
			var gotMax int
			downsample := func(samples []svStamp, windowStart, windowEnd time.Time, maxPoints int) ([]svStamp, time.Duration) {
				gotStart, gotEnd, gotMax = windowStart, windowEnd, maxPoints
				return samples, 1234 * time.Millisecond
			}
			before := time.Now()
			recorder := svGet(t, newHistoryHandler(source, downsample, c.maxRange, 77), "/h?range="+c.rangeParam)
			after := time.Now()
			if recorder.Code != 200 {
				t.Fatalf("status %d: %s", recorder.Code, recorder.Body)
			}

			queries := source.asked()
			if len(queries) != 1 {
				t.Fatalf("%d queries, want 1", len(queries))
			}
			since := queries[0].Since
			if since.Before(before.Add(-c.wantSpan)) || since.After(after.Add(-c.wantSpan)) {
				t.Errorf("queried since %v, want now-%v (%v..%v)", since, c.wantSpan, before.Add(-c.wantSpan), after.Add(-c.wantSpan))
			}
			if !queries[0].Until.IsZero() {
				t.Errorf("until %v, want open-ended", queries[0].Until)
			}
			if !gotStart.Equal(since) || gotEnd.Before(before) || gotEnd.After(after) || gotMax != 77 {
				t.Errorf("downsampler got window %v..%v max %d", gotStart, gotEnd, gotMax)
			}

			var body map[string]any
			if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			wantRange := strings.TrimSpace(strings.ReplaceAll(c.rangeParam, "%20", " "))
			if body["requested_range"] != wantRange || body["bucket_width_ms"] != float64(1234) || body["raw_count"] != float64(1) || body["kept_count"] != float64(1) {
				t.Errorf("body %s", recorder.Body)
			}
			windowStart, err := time.Parse(time.RFC3339Nano, body["window_start"].(string))
			if err != nil || !windowStart.Equal(since) {
				t.Errorf("window_start %v, want the queried since %v", body["window_start"], since)
			}
		})
	}
}

func TestHistoryHandlerRejectsBadRanges(t *testing.T) {
	for _, rangeParam := range []string{"abc", "5", "-5m", "0s", "0", "0d", "-1d", "d", "xd", "1.5.5d", "15%20m", "ALL"} {
		t.Run(rangeParam, func(t *testing.T) {
			source := &svSource[svStamp]{}
			recorder := svGet(t, newHistoryHandler(source, keepNewest[svStamp](time.Second), time.Hour, 10), "/h?range="+rangeParam)
			if recorder.Code != http.StatusBadRequest || recorder.Body.String() != "range must be a duration like 15m or 30d, or all\n" {
				t.Errorf("got %d %q", recorder.Code, recorder.Body)
			}
			if len(source.asked()) != 0 {
				t.Error("a rejected range still read the source")
			}
		})
	}
}

func TestHistoryHandlerSourceError(t *testing.T) {
	source := &svSource[svStamp]{err: errors.New("disk on fire")}
	recorder := svGet(t, newHistoryHandler(source, keepNewest[svStamp](time.Second), time.Hour, 10), "/h?range=5m")
	if recorder.Code != 500 || recorder.Body.String() != "history unavailable: disk on fire\n" {
		t.Errorf("got %d %q", recorder.Code, recorder.Body)
	}
}

// An empty log starts the "all" window now and serves "samples":null, because the
// log reader hands back a nil slice. The dashboard JS has to accept null here.
func TestHistoryHandlerEmptyLog(t *testing.T) {
	handler := newHistoryHandler(NewLogFileSource[svStamp](filepath.Join(t.TempDir(), "none.jsonl")), keepNewest[svStamp](time.Second), time.Hour, 10)
	before := time.Now()
	recorder := svGet(t, handler, "/h?range=all")
	after := time.Now()
	if recorder.Code != 200 {
		t.Fatalf("status %d", recorder.Code)
	}
	var body struct {
		WindowStart time.Time       `json:"window_start"`
		RawCount    int             `json:"raw_count"`
		KeptCount   int             `json:"kept_count"`
		Samples     json.RawMessage `json:"samples"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.WindowStart.Before(before) || body.WindowStart.After(after) {
		t.Errorf("window_start %v, want now", body.WindowStart)
	}
	if body.RawCount != 0 || body.KeptCount != 0 || string(body.Samples) != "null" {
		t.Errorf("body %s", recorder.Body)
	}
}

// The telemetry history route returns TelemetrySample as-is; this pins its wire shape.
func TestHistoryHandlerTelemetryWireShape(t *testing.T) {
	fraction := 0.25
	source := &svSource[TelemetrySample]{samples: []TelemetrySample{{
		Timestamp: svT0, LinkState: LinkStateDegraded, LatencyMs: 41.5, DownloadMbps: 120, UploadMbps: 12,
		DropRateFraction: 0.05, Obstructed: true, ObstructionFraction: &fraction, BoresightAzimuthDeg: 10,
		BoresightElevationDeg: 70, BoresightValid: true, PowerWatts: 40, UptimeSeconds: 99,
		HardwareVersion: "rev3", SoftwareVersion: "sw1",
	}}}
	recorder := svGet(t, newHistoryHandler(source, DownsampleWorstCase, MaxHistoryRange, MaxHistoryPoints), RouteHistory)
	want := `{"requested_range":"","window_start":"2026-10-31T11:00:00Z","bucket_width_ms":1000,"raw_count":1,"kept_count":1,"samples":[` +
		`{"timestamp":"2026-10-31T11:00:00Z","link_state":"DEGRADED","latency_ms":41.5,"download_mbps":120,"upload_mbps":12,` +
		`"drop_rate_fraction":0.05,"obstructed":true,"obstruction_fraction":0.25,"boresight_az_deg":10,"boresight_el_deg":70,` +
		`"boresight_valid":true,"power_w":40,"uptime_seconds":99,"hardware_version":"rev3","software_version":"sw1"}]}` + "\n"
	if recorder.Body.String() != want {
		t.Errorf("body\n%s\nwant\n%s", recorder.Body, want)
	}
}

func TestParseRange(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"15m", 15 * time.Minute, false},
		{"1h30m", 90 * time.Minute, false},
		{"500ms", 500 * time.Millisecond, false},
		{"30d", 30 * 24 * time.Hour, false},
		{"0.5d", 12 * time.Hour, false},
		{"1e1d", 10 * 24 * time.Hour, false},
		{"-1d", -24 * time.Hour, false},
		{"0d", 0, false},
		{"d", 0, true},
		{"xd", 0, true},
		{"1h1d", 0, true},
		{"", 0, true},
		{"5", 0, true},
		{"5 m", 0, true},
	}
	for _, c := range cases {
		got, err := parseRange(c.in)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("parseRange(%q) = %v, %v; want %v, error=%v", c.in, got, err, c.want, c.wantErr)
		}
	}
}

func TestKeepNewest(t *testing.T) {
	stamps := []svStamp{{V: 1}, {V: 2}, {V: 3}}
	cases := []struct {
		maxPoints int
		want      []int
	}{
		{0, []int{1, 2, 3}},
		{-1, []int{1, 2, 3}},
		{3, []int{1, 2, 3}},
		{5, []int{1, 2, 3}},
		{2, []int{2, 3}},
		{1, []int{3}},
	}
	for _, c := range cases {
		kept, interval := keepNewest[svStamp](42*time.Second)(stamps, svT0, svT0.Add(time.Hour), c.maxPoints)
		var got []int
		for _, stamp := range kept {
			got = append(got, stamp.V)
		}
		if !reflect.DeepEqual(got, c.want) || interval != 42*time.Second {
			t.Errorf("max %d: kept %v interval %v, want %v 42s", c.maxPoints, got, interval, c.want)
		}
	}
}

// svHop is a round where every listed target answered in rttMs except the lost ones.
func svHop(at time.Time, rttMs float64, lost ...string) HopSample {
	hops := map[string]HopResult{}
	for _, target := range []string{DishHopTarget, HopEndTarget, HopControlTarget} {
		hops[target] = HopResult{RTTMs: rttMs}
	}
	for _, target := range lost {
		hops[target] = HopResult{Lost: true}
	}
	return HopSample{Timestamp: at, Hops: hops}
}

func TestIncidentHandlerExactBody(t *testing.T) {
	hops := &svSource[HopSample]{samples: []HopSample{svHop(svT0.Add(3*time.Second), 0, HopEndTarget), svHop(svT0.Add(4*time.Second), 40)}}
	outages := &svSource[DishOutage]{samples: []DishOutage{{Start: svT0.Add(30 * time.Second), DurationS: 4.5, Cause: "OBSTRUCTED"}}}
	handler := newIncidentHandler(hops, outages)

	outage := `{"start":"2026-10-31T11:00:30Z","duration_s":4.5,"kind":"outage","slot_second":0,"cause":"OBSTRUCTED"}`
	loss := `{"start":"2026-10-31T11:00:03Z","duration_s":1,"kind":"loss","slot_second":3,"scope":"cloudflare","lost_count":1}`
	cases := []struct {
		target string
		want   string
	}{
		{RouteIncidents, `{"requested_range":"","window_start":"2026-10-31T11:00:03Z","count":2,"incidents":[` + outage + "," + loss + "]}\n"},
		{RouteIncidents + "?range=all&kind=loss", `{"requested_range":"all","window_start":"2026-10-31T11:00:03Z","count":1,"incidents":[` + loss + "]}\n"},
		{RouteIncidents + "?kind=%20outage%20", `{"requested_range":"","window_start":"2026-10-31T11:00:03Z","count":1,"incidents":[` + outage + "]}\n"},
		{RouteIncidents + "?kind=latency", `{"requested_range":"","window_start":"2026-10-31T11:00:03Z","count":0,"incidents":[]}` + "\n"},
		{RouteIncidents + "?kind=bogus", `{"requested_range":"","window_start":"2026-10-31T11:00:03Z","count":0,"incidents":[]}` + "\n"},
	}
	for _, c := range cases {
		recorder := svGet(t, handler, c.target)
		if recorder.Code != 200 || recorder.Body.String() != c.want {
			t.Errorf("%s: %d\n%s\nwant\n%s", c.target, recorder.Code, recorder.Body, c.want)
		}
		svAssertJSONHeaders(t, recorder)
	}
}

// With nothing at all to report, the list is null rather than [] (DetectIncidents returns a nil slice).
func TestIncidentHandlerNothingRecorded(t *testing.T) {
	recorder := svGet(t, newIncidentHandler(&svSource[HopSample]{}, &svSource[DishOutage]{}), RouteIncidents+"?kind=loss")
	want := `{"requested_range":"","window_start":"0001-01-01T00:00:00Z","count":0,"incidents":null}` + "\n"
	if recorder.Body.String() != want {
		t.Errorf("body %s, want %s", recorder.Body, want)
	}
}

func TestIncidentHandlerErrors(t *testing.T) {
	recorder := svGet(t, newIncidentHandler(&svSource[HopSample]{err: errors.New("gone")}, &svSource[DishOutage]{}), RouteIncidents)
	if recorder.Code != 500 || recorder.Body.String() != "incidents unavailable: gone\n" {
		t.Errorf("hop log error: %d %q", recorder.Code, recorder.Body)
	}

	// A broken outage log only loses the outage incidents.
	hops := &svSource[HopSample]{samples: []HopSample{svHop(svT0, 0, HopEndTarget)}}
	recorder = svGet(t, newIncidentHandler(hops, &svSource[DishOutage]{err: errors.New("gone")}), RouteIncidents)
	var body incidentResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != 200 || body.Count != 1 || body.Incidents[0].Kind != IncidentLoss {
		t.Errorf("outage log error: %d %s", recorder.Code, recorder.Body)
	}

	for _, rangeParam := range []string{"nope", "-1h", "0d"} {
		hops := &svSource[HopSample]{}
		recorder := svGet(t, newIncidentHandler(hops, &svSource[DishOutage]{}), RouteIncidents+"?range="+rangeParam)
		if recorder.Code != 400 || recorder.Body.String() != "range must be a duration like 15m or 30d, or all\n" || len(hops.asked()) != 0 {
			t.Errorf("range %q: %d %q", rangeParam, recorder.Code, recorder.Body)
		}
	}
}

func TestIncidentHandlerRangeQueriesBothLogs(t *testing.T) {
	cases := []struct {
		rangeParam string
		wantSpan   time.Duration
	}{
		{"2h", 2 * time.Hour},
		{"48h", MaxHistoryRange},
		{"7d", MaxHistoryRange},
	}
	for _, c := range cases {
		hops, outages := &svSource[HopSample]{}, &svSource[DishOutage]{}
		before := time.Now()
		recorder := svGet(t, newIncidentHandler(hops, outages), RouteIncidents+"?range="+c.rangeParam)
		after := time.Now()
		hopQueries, outageQueries := hops.asked(), outages.asked()
		if len(hopQueries) != 1 || len(outageQueries) != 1 || hopQueries[0] != outageQueries[0] {
			t.Fatalf("%s: queries %v and %v, want one identical query each", c.rangeParam, hopQueries, outageQueries)
		}
		since := hopQueries[0].Since
		if since.Before(before.Add(-c.wantSpan)) || since.After(after.Add(-c.wantSpan)) {
			t.Errorf("%s: since %v, want now-%v", c.rangeParam, since, c.wantSpan)
		}
		var body incidentResponse
		if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil || !body.WindowStart.Equal(since) || body.RequestedRange != c.rangeParam {
			t.Errorf("%s: body %s (err %v)", c.rangeParam, recorder.Body, err)
		}
	}
}

func TestIncidentHandlerCapsAtMaxIncidents(t *testing.T) {
	var dishOutages []DishOutage
	for i := range MaxIncidents + 20 {
		dishOutages = append(dishOutages, DishOutage{Start: svT0.Add(time.Duration(i) * time.Minute), DurationS: 1, Cause: "NO_SCHEDULE"})
	}
	recorder := svGet(t, newIncidentHandler(&svSource[HopSample]{}, &svSource[DishOutage]{samples: dishOutages}), RouteIncidents)
	var body incidentResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Count != MaxIncidents || len(body.Incidents) != MaxIncidents {
		t.Fatalf("count %d, %d incidents; want %d", body.Count, len(body.Incidents), MaxIncidents)
	}
	newest := svT0.Add(time.Duration(MaxIncidents+19) * time.Minute)
	if !body.Incidents[0].Start.Equal(newest) || !body.Incidents[MaxIncidents-1].Start.Equal(svT0.Add(20*time.Minute)) {
		t.Errorf("kept %v..%v, want the newest %d", body.Incidents[0].Start, body.Incidents[MaxIncidents-1].Start, MaxIncidents)
	}
	if !body.WindowStart.IsZero() {
		t.Errorf("window_start %v: with no hop samples it stays zero even though outages exist", body.WindowStart)
	}
}

func svLocationRequest(method, contentType, body string) *http.Request {
	request := httptest.NewRequest(method, RouteLocation, strings.NewReader(body))
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	return request
}

func TestLocationHandlerGet(t *testing.T) {
	cases := []struct {
		name    string
		tracker *SkyTracker
		want    string
	}{
		{"no location", NewSkyTracker(Observer{}, ""), `{"location_set":false}`},
		{"from env", NewSkyTracker(Observer{LatitudeDeg: 59.9, LongitudeDeg: -10.25}, LocationFromEnv), `{"location_set":true,"source":"env","latitude_deg":59.9,"longitude_deg":-10.25}`},
		{"from settings", NewSkyTracker(Observer{LatitudeDeg: 1, LongitudeDeg: 2}, LocationFromSettings), `{"location_set":true,"source":"settings","latitude_deg":1,"longitude_deg":2}`},
		// omitempty drops a real 0° coordinate; the client must read a missing one as 0.
		{"null island", NewSkyTracker(Observer{}, LocationFromSettings), `{"location_set":true,"source":"settings"}`},
		{"stale coordinates without a source", NewSkyTracker(Observer{LatitudeDeg: 5, LongitudeDeg: 6}, ""), `{"location_set":false}`},
	}
	for _, c := range cases {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			recorder := httptest.NewRecorder()
			newLocationHandler(c.tracker, filepath.Join(t.TempDir(), "settings.json"))(recorder, svLocationRequest(method, "", ""))
			if recorder.Code != 200 || recorder.Body.String() != c.want+"\n" {
				t.Errorf("%s %s: %d %s, want %s", c.name, method, recorder.Code, recorder.Body, c.want)
			}
			svAssertJSONHeaders(t, recorder)
		}
	}
}

func TestLocationHandlerRejects(t *testing.T) {
	t.Chdir(t.TempDir()) // SetObserver reads the element cache relative to the working directory
	cases := []struct {
		name        string
		method      string
		contentType string
		body        string
		source      string
		wantCode    int
		wantBody    string // exact unless wantPrefix
		wantPrefix  bool
	}{
		{"PUT", http.MethodPut, "application/json", `{}`, "", 405, "method not allowed\n", false},
		{"DELETE", http.MethodDelete, "", "", "", 405, "method not allowed\n", false},
		{"form post", http.MethodPost, "application/x-www-form-urlencoded", "latitude_deg=1", "", 415, "send JSON\n", false},
		{"no content type", http.MethodPost, "", `{"latitude_deg":1,"longitude_deg":2}`, "", 415, "send JSON\n", false},
		{"env wins", http.MethodPost, "application/json", `{"latitude_deg":1,"longitude_deg":2}`, LocationFromEnv, 409, "location is set by HOUSTON_LAT/HOUSTON_LON; change it there\n", false},
		{"env wins before parsing", http.MethodPost, "application/json", `garbage`, LocationFromEnv, 409, "location is set by HOUSTON_LAT/HOUSTON_LON; change it there\n", false},
		{"not JSON", http.MethodPost, "application/json", `garbage`, "", 400, "bad location: ", true},
		{"unknown field", http.MethodPost, "application/json", `{"latitude_deg":1,"longitude_deg":2,"altitude_m":5}`, "", 400, "bad location: ", true},
		{"wrong type", http.MethodPost, "application/json", `{"latitude_deg":"north"}`, "", 400, "bad location: ", true},
		{"over the size cap", http.MethodPost, "application/json", `{"latitude_deg":1,` + strings.Repeat(" ", maxLocationBodyBytes) + `"longitude_deg":2}`, "", 400, "bad location: ", true},
		{"latitude out of range", http.MethodPost, "application/json", `{"latitude_deg":91,"longitude_deg":2}`, "", 400, "position out of range: 91.0000, 2.0000\n", false},
		{"longitude out of range", http.MethodPost, "application/json", `{"latitude_deg":1,"longitude_deg":-180.01}`, "", 400, "position out of range: 1.0000, -180.0100\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			settingsPath := filepath.Join(t.TempDir(), "settings.json")
			tracker := NewSkyTracker(Observer{LatitudeDeg: 7, LongitudeDeg: 8}, c.source)
			recorder := httptest.NewRecorder()
			newLocationHandler(tracker, settingsPath)(recorder, svLocationRequest(c.method, c.contentType, c.body))
			body := recorder.Body.String()
			if recorder.Code != c.wantCode || (c.wantPrefix && !strings.HasPrefix(body, c.wantBody)) || (!c.wantPrefix && body != c.wantBody) {
				t.Errorf("got %d %q, want %d %q", recorder.Code, body, c.wantCode, c.wantBody)
			}
			if c.wantCode == 405 && recorder.Header().Get("Allow") != "GET, POST" {
				t.Errorf("Allow %q, want \"GET, POST\"", recorder.Header().Get("Allow"))
			}
			if observer, source := tracker.Location(); source != c.source || observer != (Observer{LatitudeDeg: 7, LongitudeDeg: 8}) {
				t.Errorf("rejected request moved the tracker to %+v from %q", observer, source)
			}
			if _, err := os.Stat(settingsPath); !errors.Is(err, os.ErrNotExist) {
				t.Error("rejected request wrote the settings file")
			}
		})
	}
}

func TestLocationHandlerSavesAndApplies(t *testing.T) {
	t.Chdir(t.TempDir())
	cases := []struct {
		name         string
		contentType  string
		body         string
		existing     string // prior settings file content, "" for none
		wantResponse string
		wantFile     string
	}{
		{
			name: "rounds to two decimals", contentType: "application/json",
			body:         `{"latitude_deg":59.91234,"longitude_deg":10.75678}`,
			wantResponse: `{"location_set":true,"source":"settings","latitude_deg":59.91,"longitude_deg":10.76}`,
			wantFile:     "{\n  \"location\": {\n    \"latitude_deg\": 59.91,\n    \"longitude_deg\": 10.76\n  }\n}\n",
		},
		{
			name: "charset suffix is still JSON", contentType: "application/json; charset=utf-8",
			body:         `{"latitude_deg":-33.5,"longitude_deg":151.25}`,
			wantResponse: `{"location_set":true,"source":"settings","latitude_deg":-33.5,"longitude_deg":151.25}`,
			wantFile:     "{\n  \"location\": {\n    \"latitude_deg\": -33.5,\n    \"longitude_deg\": 151.25\n  }\n}\n",
		},
		{
			// Rounding happens before validation, so a hair past the pole rounds onto it and is accepted.
			name: "rounded onto the limit", contentType: "application/json",
			body:         `{"latitude_deg":90.004,"longitude_deg":-180.004}`,
			wantResponse: `{"location_set":true,"source":"settings","latitude_deg":90,"longitude_deg":-180}`,
			wantFile:     "{\n  \"location\": {\n    \"latitude_deg\": 90,\n    \"longitude_deg\": -180\n  }\n}\n",
		},
		{
			name: "replaces an unreadable settings file", contentType: "application/json",
			body: `{"latitude_deg":1,"longitude_deg":2}`, existing: "{not json",
			wantResponse: `{"location_set":true,"source":"settings","latitude_deg":1,"longitude_deg":2}`,
			wantFile:     "{\n  \"location\": {\n    \"latitude_deg\": 1,\n    \"longitude_deg\": 2\n  }\n}\n",
		},
		{
			// Keys Settings doesn't know are dropped on save.
			name: "overwrites a previous location", contentType: "application/json",
			body: `{"latitude_deg":3,"longitude_deg":4}`, existing: `{"location":{"latitude_deg":1,"longitude_deg":2},"theme":"dark"}`,
			wantResponse: `{"location_set":true,"source":"settings","latitude_deg":3,"longitude_deg":4}`,
			wantFile:     "{\n  \"location\": {\n    \"latitude_deg\": 3,\n    \"longitude_deg\": 4\n  }\n}\n",
		},
		{
			name: "missing fields are zero", contentType: "application/json",
			body: `{}`, wantResponse: `{"location_set":true,"source":"settings"}`,
			wantFile: "{\n  \"location\": {\n    \"latitude_deg\": 0,\n    \"longitude_deg\": 0\n  }\n}\n",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			settingsPath := filepath.Join(t.TempDir(), "nested", "settings.json")
			if c.existing != "" {
				if err := os.MkdirAll(filepath.Dir(settingsPath), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(settingsPath, []byte(c.existing), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			tracker := NewSkyTracker(Observer{}, "")
			handler := newLocationHandler(tracker, settingsPath)
			recorder := httptest.NewRecorder()
			handler(recorder, svLocationRequest(http.MethodPost, c.contentType, c.body))
			if recorder.Code != 200 || recorder.Body.String() != c.wantResponse+"\n" {
				t.Errorf("POST: %d %s, want %s", recorder.Code, recorder.Body, c.wantResponse)
			}
			svAssertJSONHeaders(t, recorder)
			if got := svGet(t, handler, RouteLocation).Body.String(); got != c.wantResponse+"\n" {
				t.Errorf("GET after POST: %s, want %s", got, c.wantResponse)
			}
			raw, err := os.ReadFile(settingsPath)
			if err != nil || string(raw) != c.wantFile {
				t.Errorf("settings file %q (err %v), want %q", raw, err, c.wantFile)
			}
		})
	}
}

func TestLocationHandlerSaveFailure(t *testing.T) {
	t.Chdir(t.TempDir())
	blocker := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	tracker := NewSkyTracker(Observer{}, "")
	recorder := httptest.NewRecorder()
	newLocationHandler(tracker, filepath.Join(blocker, "settings.json"))(recorder, svLocationRequest(http.MethodPost, "application/json", `{"latitude_deg":1,"longitude_deg":2}`))
	if recorder.Code != 500 || recorder.Body.String() != "could not save location\n" {
		t.Errorf("got %d %q", recorder.Code, recorder.Body)
	}
	if _, source := tracker.Location(); source != "" {
		t.Error("an unsaved location was still applied")
	}
}

func TestServingHandlerWireShape(t *testing.T) {
	cases := []struct {
		name  string
		slots []ServingSlot
		nilOK bool
		want  string
	}{
		{"tracking off", nil, true, `{"enabled":false}`},
		{"no slot yet", nil, false, `{"enabled":true}`},
		{
			"one slot", []ServingSlot{{Start: svT0, Status: ServingMatched, Pixels: 12, Best: &ServingCandidate{Satellite: "STARLINK-1", NoradID: 44714, FitDeg: 0.5, TimeOffsetS: -1, AzimuthDeg: 180, ElevationDeg: 60.5, RangeKm: 640}}}, false,
			`{"enabled":true,"slot":{"slot_start":"2026-10-31T11:00:00Z","status":"matched","pixels":12,"best":{"satellite":"STARLINK-1","norad_id":44714,"fit_deg":0.5,"time_offset_s":-1,"az":180,"el":60.5,"range_km":640}}}`,
		},
		{
			"three slots keep the last two", []ServingSlot{
				{Start: svT0, Status: ServingFewPixels},
				{Start: svT0.Add(15 * time.Second), Status: ServingError, Error: "refused"},
				{Start: svT0.Add(30 * time.Second), Status: ServingNoElements, Pixels: 6, Arc: []ArcPoint{{OffsetMs: 800, AzimuthDeg: 1.5, ElevationDeg: 40}}, ElementsAgeH: 3},
			}, false,
			`{"enabled":true,"slot":{"slot_start":"2026-10-31T11:00:30Z","status":"` + ServingNoElements + `","pixels":6,"arc":[{"ms":800,"az":1.5,"el":40}],"elements_age_h":3},` +
				`"previous":{"slot_start":"2026-10-31T11:00:15Z","status":"error","pixels":0,"error":"refused"}}`,
		},
	}
	for _, c := range cases {
		var tracker *ServingTracker
		if !c.nilOK {
			tracker = &ServingTracker{}
			for _, slot := range c.slots {
				tracker.record(slot)
			}
		}
		recorder := svGet(t, newServingHandler(tracker), RouteServing)
		if recorder.Body.String() != c.want+"\n" {
			t.Errorf("%s:\n%s\nwant\n%s", c.name, recorder.Body, c.want)
		}
		svAssertJSONHeaders(t, recorder)
	}
}

// svMapSource is an ObstructionMapSource whose read is scripted; it never expects to be cleared.
type svMapSource struct {
	mutex   sync.Mutex
	reading ObstructionMap
	err     error
	block   bool // wait for the context instead of answering
	reads   int
	cleared int
	hadDue  bool
}

func (source *svMapSource) ObstructionMap(ctx context.Context) (ObstructionMap, error) {
	source.mutex.Lock()
	source.reads++
	_, source.hadDue = ctx.Deadline()
	source.mutex.Unlock()
	if source.block {
		<-ctx.Done()
		return ObstructionMap{}, ctx.Err()
	}
	return source.reading, source.err
}

func (source *svMapSource) ClearObstructionMap(context.Context) error {
	source.mutex.Lock()
	defer source.mutex.Unlock()
	source.cleared++
	return nil
}

func TestObstructionMapHandlerWireShape(t *testing.T) {
	disabled := `{"enabled":false,"coverage":0,"min_coverage":0,"obstruction_fraction":null,"obstructed_now":null}`
	earth := ObstructionMap{Rows: 2, Cols: 2, SNR: []float32{-1, 0.5, 0.75, 1}, MaxThetaDeg: 80, Frame: obstructionFrameEarth}
	userFrame := earth
	userFrame.Frame = obstructionFrameEarth + 1

	cases := []struct {
		name   string
		mapper bool
		dish   *svMapSource
		want   string
	}{
		{"no map at all", false, nil, disabled},
		{"dish map in the earth frame", false, &svMapSource{reading: earth},
			`{"enabled":true,"rows":2,"cols":2,"max_theta_deg":80,"coverage":0,"min_coverage":0.6,"obstruction_fraction":null,"obstructed_now":null,"cells":"0211"}`},
		{"dish map in another frame", false, &svMapSource{reading: userFrame}, disabled},
		{"dish read fails", false, &svMapSource{err: errors.New("offline")}, disabled},
		{"dish read times out", false, &svMapSource{block: true}, disabled},
		{"houston's own map wins over the dish", true, &svMapSource{reading: earth},
			`{"enabled":true,"floor_deg":25,"coverage":0,"min_coverage":0.6,"obstruction_fraction":null,"obstructed_now":null}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var mapper *ObstructionMapper
			if c.mapper {
				mapper = LoadObstructionMapper(filepath.Join(t.TempDir(), "obstructionMap.json"), func() float64 { return 25 })
			}
			var dish ObstructionMapSource
			if c.dish != nil {
				dish = c.dish
			}
			started := time.Now()
			recorder := svGet(t, newObstructionMapHandler(mapper, dish, 20*time.Millisecond), RouteObstructionMap)
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Errorf("took %v, want the dish timeout to bound it", elapsed)
			}
			if recorder.Code != 200 || recorder.Body.String() != c.want+"\n" {
				t.Errorf("got %d\n%s\nwant\n%s", recorder.Code, recorder.Body, c.want)
			}
			svAssertJSONHeaders(t, recorder)
			if c.dish != nil {
				wantReads := 1
				if c.mapper {
					wantReads = 0
				}
				if c.dish.reads != wantReads || c.dish.cleared != 0 {
					t.Errorf("dish read %d times, cleared %d; want %d reads and no clear", c.dish.reads, c.dish.cleared, wantReads)
				}
				if wantReads == 1 && !c.dish.hadDue {
					t.Error("dish read had no deadline")
				}
			}
		})
	}
}

func svConstellationBody(t *testing.T, recorder *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var reader io.Reader = recorder.Body
	if recorder.Header().Get("Content-Encoding") == "gzip" {
		unzipped, err := gzip.NewReader(recorder.Body)
		if err != nil {
			t.Fatal(err)
		}
		reader = unzipped
	}
	var body map[string]any
	if err := json.NewDecoder(reader).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return body
}

func TestConstellationHandler(t *testing.T) {
	tracked, _, err := parseElementStream(strings.NewReader(referenceOMM), 0)
	if err != nil || len(tracked) == 0 {
		t.Fatalf("parse: %v", err)
	}
	loaded := NewSkyTracker(Observer{}, "")
	loaded.storeElements(tracked, 3, time.Now())

	cases := []struct {
		name           string
		tracker        *SkyTracker
		acceptEncoding string
		wantGzip       bool
		wantNames      []string
	}{
		{"empty, plain", NewSkyTracker(Observer{}, ""), "", false, []string{}},
		{"empty, gzip", NewSkyTracker(Observer{}, ""), "gzip, deflate, br", true, []string{}},
		{"loaded, plain", loaded, "deflate", false, []string{"STARLINK-1008", "STARLINK-40001"}},
		{"loaded, gzip", loaded, "gzip", true, []string{"STARLINK-1008", "STARLINK-40001"}},
		// A substring match: even an explicit refusal of gzip gets gzip.
		{"gzip refused with q=0", loaded, "gzip;q=0", true, []string{"STARLINK-1008", "STARLINK-40001"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, RouteConstellation, nil)
			if c.acceptEncoding != "" {
				request.Header.Set("Accept-Encoding", c.acceptEncoding)
			}
			recorder := httptest.NewRecorder()
			before := time.Now().Truncate(time.Second)
			newConstellationHandler(c.tracker)(recorder, request)
			after := time.Now()

			svAssertJSONHeaders(t, recorder)
			if recorder.Header().Get("Vary") != "Accept-Encoding" {
				t.Errorf("Vary %q", recorder.Header().Get("Vary"))
			}
			if gotGzip := recorder.Header().Get("Content-Encoding") == "gzip"; gotGzip != c.wantGzip {
				t.Errorf("gzip %v, want %v", gotGzip, c.wantGzip)
			}
			body := svConstellationBody(t, recorder)
			var keys []string
			for key := range body {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			if !reflect.DeepEqual(keys, []string{"satellites", "theta_g_rad", "timestamp"}) {
				t.Errorf("keys %v", keys)
			}
			stamp, err := time.Parse(time.RFC3339Nano, body["timestamp"].(string))
			if err != nil || stamp.Before(before) || stamp.After(after) || stamp.Nanosecond() != 0 {
				t.Errorf("timestamp %v, want now in whole seconds", body["timestamp"])
			}
			if _, isNumber := body["theta_g_rad"].(float64); !isNumber {
				t.Errorf("theta_g_rad %v", body["theta_g_rad"])
			}
			rows, isList := body["satellites"].([]any)
			if !isList {
				t.Fatalf("satellites %v, want a list", body["satellites"])
			}
			names := []string{}
			for _, row := range rows {
				fields := row.([]any)
				if len(fields) != 8 {
					t.Errorf("row %v, want [name, norad_id, x, y, z, vx, vy, vz]", fields)
				}
				names = append(names, fields[0].(string))
			}
			if !reflect.DeepEqual(names, c.wantNames) {
				t.Errorf("satellites %v, want %v", names, c.wantNames)
			}
		})
	}
}
