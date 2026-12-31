package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// svAppend writes samples to a fresh log at path.
func svAppend[T Timestamped](t *testing.T, path string, samples ...T) {
	t.Helper()
	logFile, err := OpenLogFile[T](path)
	if err != nil {
		t.Fatal(err)
	}
	for _, sample := range samples {
		if err := logFile.Append(sample); err != nil {
			t.Fatal(err)
		}
	}
	if err := logFile.Close(); err != nil {
		t.Fatal(err)
	}
}

// svFreeAddress finds a loopback port nothing is listening on. serveDashboard
// binds the address itself, so the port is released before it is handed over.
func svFreeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback listener: %v", err)
	}
	address := listener.Addr().String()
	listener.Close()
	return address
}

type svDashboard struct {
	base    string
	dir     string
	errors  chan error
	cancel  context.CancelFunc
	sources dashboardSources
}

func svStartDashboard(t *testing.T) *svDashboard {
	t.Helper()
	t.Chdir(t.TempDir()) // nothing in here may reach the repo's data folder
	dir := t.TempDir()
	recent := time.Now().Add(-5 * time.Minute).Truncate(time.Second)

	paths := map[string]string{}
	for _, name := range []string{"telemetry", "hops", "rollup", "outages", "handovers", "serving"} {
		paths[name] = filepath.Join(dir, name+".jsonl")
	}
	svAppend(t, paths["telemetry"], TelemetrySample{Timestamp: recent, LinkState: LinkStateOnline})
	svAppend(t, paths["hops"], svHop(recent, 40, HopEndTarget), svHop(recent.Add(time.Second), 40))
	svAppend(t, paths["rollup"], HopRollup{HourStart: recent}, HopRollup{HourStart: recent.Add(time.Second)}, HopRollup{HourStart: recent.Add(2 * time.Second)})
	svAppend(t, paths["outages"], DishOutage{Start: recent.Add(30 * time.Second), DurationS: 2, Cause: "OBSTRUCTED"})
	var handovers []HandoverSample
	for i := range 4 {
		handovers = append(handovers, HandoverSample{Boundary: recent.Add(time.Duration(i) * 15 * time.Second), Target: HopEndTarget})
	}
	svAppend(t, paths["handovers"], handovers...)
	var slots []ServingSlot
	for i := range 5 {
		slots = append(slots, ServingSlot{Start: recent.Add(time.Duration(i) * 15 * time.Second), Status: ServingFewPixels})
	}
	svAppend(t, paths["serving"], slots...)

	telemetryHub := NewHub[TelemetrySample](10)
	telemetryHub.SeedHistory([]TelemetrySample{{Timestamp: recent, LinkState: LinkStateOnline}})
	sources := dashboardSources{
		telemetryHub:     telemetryHub,
		pingHub:          NewHub[PingSample](10),
		hopsHub:          NewHub[HopSample](10),
		tracker:          NewSkyTracker(Observer{}, ""),
		dishTimeout:      time.Second,
		telemetryLogPath: paths["telemetry"],
		hopsLogPath:      paths["hops"],
		rollupLogPath:    paths["rollup"],
		outageLogPath:    paths["outages"],
		handoverLogPath:  paths["handovers"],
		servingLogPath:   paths["serving"],
		settingsPath:     filepath.Join(dir, "settings.json"),
	}

	address := svFreeAddress(t)
	ctx, cancel := context.WithCancel(context.Background())
	dashboard := &svDashboard{base: "http://" + address, dir: dir, errors: make(chan error, 1), cancel: cancel, sources: sources}
	go func() { dashboard.errors <- serveDashboard(ctx, address, sources) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-dashboard.errors:
			if err != nil {
				t.Errorf("serveDashboard returned %v after cancel, want nil", err)
			}
		case <-time.After(shutdownGracePeriod + 2*time.Second):
			t.Error("serveDashboard did not return after cancel")
		}
	})

	deadline := time.Now().Add(3 * time.Second)
	for {
		connection, err := net.DialTimeout("tcp", address, 100*time.Millisecond)
		if err == nil {
			connection.Close()
			return dashboard
		}
		select {
		case err := <-dashboard.errors:
			t.Fatalf("serveDashboard exited early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("dashboard never listened on %s: %v", address, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (dashboard *svDashboard) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	response, err := http.Get(dashboard.base + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s body: %v", path, err)
	}
	return response, string(body)
}

func svStaticFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := fs.ReadFile(embeddedStaticFS, "static/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestDashboardRouteTable(t *testing.T) {
	dashboard := svStartDashboard(t)

	t.Run("pages and static files", func(t *testing.T) {
		cases := []struct {
			path       string
			wantCode   int
			wantType   string
			wantBodyOf string // static file whose content is served, "" to skip
		}{
			{"/", 200, "text/html; charset=utf-8", "index.html"},
			{"/sky", 200, "text/html; charset=utf-8", "sky.html"},
			{"/diagnostics", 200, "text/html; charset=utf-8", "diagnostics.html"},
			{"/styles.css", 200, "text/css; charset=utf-8", "styles.css"},
			{"/dashboard.js", 200, "text/javascript; charset=utf-8", "dashboard.js"},
			{"/no-such-file.js", 404, "", ""},
		}
		for _, c := range cases {
			response, body := dashboard.get(t, c.path)
			if response.StatusCode != c.wantCode {
				t.Errorf("%s: status %d, want %d", c.path, response.StatusCode, c.wantCode)
			}
			if c.wantType != "" && response.Header.Get("Content-Type") != c.wantType {
				t.Errorf("%s: Content-Type %q, want %q", c.path, response.Header.Get("Content-Type"), c.wantType)
			}
			if c.wantBodyOf != "" && body != svStaticFile(t, c.wantBodyOf) {
				t.Errorf("%s: body is not static/%s", c.path, c.wantBodyOf)
			}
		}
	})

	t.Run("raw logs", func(t *testing.T) {
		for path, file := range map[string]string{"/log": "telemetry.jsonl", "/hopslog": "hops.jsonl"} {
			raw := svReadFile(t, filepath.Join(dashboard.dir, file))
			response, body := dashboard.get(t, path)
			if response.StatusCode != 200 || body != raw || response.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("%s: %d %q, want the %s file verbatim", path, response.StatusCode, body, file)
			}
		}
	})

	t.Run("history routes read their own log", func(t *testing.T) {
		day, year := 24*time.Hour, 365*24*time.Hour
		cases := []struct {
			path           string
			wantRaw        int
			wantBucketMs   int64
			wantMaxRange   time.Duration
			wantSampleKeys []string // keys of the first sample
		}{
			{"/history", 1, 1000, day, []string{"timestamp", "link_state", "latency_ms"}},
			{"/pinghistory", 2, 1000, day, []string{"timestamp", "rtt_ms", "sent", "lost"}},
			{"/hopshistory", 2, 1000, day, []string{"timestamp", "hops"}},
			{"/rollup", 3, 600000, year, []string{"hour_start", "samples", "hops"}},
			{"/handovers", 4, 15000, day, []string{"boundary", "target", "step_ms"}},
			{"/servinghistory", 5, 15000, day, []string{"slot_start", "status", "pixels"}},
		}
		for _, c := range cases {
			response, raw := dashboard.get(t, c.path+"?range=all")
			var body struct {
				BucketWidthMs int64            `json:"bucket_width_ms"`
				RawCount      int              `json:"raw_count"`
				KeptCount     int              `json:"kept_count"`
				Samples       []map[string]any `json:"samples"`
			}
			if err := json.Unmarshal([]byte(raw), &body); err != nil || response.StatusCode != 200 {
				t.Errorf("%s: %d %s (%v)", c.path, response.StatusCode, raw, err)
				continue
			}
			if response.Header.Get("Content-Type") != "application/json" {
				t.Errorf("%s: Content-Type %q", c.path, response.Header.Get("Content-Type"))
			}
			if body.RawCount != c.wantRaw || body.BucketWidthMs != c.wantBucketMs || len(body.Samples) == 0 {
				t.Errorf("%s: raw %d bucket %d, want raw %d bucket %d", c.path, body.RawCount, body.BucketWidthMs, c.wantRaw, c.wantBucketMs)
				continue
			}
			for _, key := range c.wantSampleKeys {
				if _, ok := body.Samples[0][key]; !ok {
					t.Errorf("%s: sample %v has no %q", c.path, body.Samples[0], key)
				}
			}

			before := time.Now()
			_, raw = dashboard.get(t, c.path+"?range=400d")
			after := time.Now()
			var ranged struct {
				WindowStart time.Time `json:"window_start"`
			}
			if err := json.Unmarshal([]byte(raw), &ranged); err != nil {
				t.Fatal(err)
			}
			if ranged.WindowStart.Before(before.Add(-c.wantMaxRange)) || ranged.WindowStart.After(after.Add(-c.wantMaxRange)) {
				t.Errorf("%s?range=400d: window starts %v, want clamped to now-%v", c.path, ranged.WindowStart, c.wantMaxRange)
			}
		}
	})

	t.Run("json routes", func(t *testing.T) {
		cases := []struct {
			path string
			want string // exact body, or a prefix ending in "…" checked as a prefix
		}{
			{"/location", `{"location_set":false}` + "\n"},
			{"/serving", `{"enabled":false}` + "\n"},
			{"/obstructionmap", `{"enabled":false,"coverage":0,"min_coverage":0,"obstruction_fraction":null,"obstructed_now":null}` + "\n"},
			{"/constellation", `{"timestamp":"…`},
		}
		for _, c := range cases {
			response, body := dashboard.get(t, c.path)
			prefix, isPrefix := strings.CutSuffix(c.want, "…")
			if response.StatusCode != 200 || (isPrefix && !strings.HasPrefix(body, prefix)) || (!isPrefix && body != c.want) {
				t.Errorf("%s: %d %q, want %q", c.path, response.StatusCode, body, c.want)
			}
		}

		response, raw := dashboard.get(t, "/incidents?range=all")
		var incidents incidentResponse
		if err := json.Unmarshal([]byte(raw), &incidents); err != nil || response.StatusCode != 200 {
			t.Fatalf("/incidents: %d %s", response.StatusCode, raw)
		}
		var kinds []string
		for _, incident := range incidents.Incidents {
			kinds = append(kinds, incident.Kind)
		}
		if strings.Join(kinds, ",") != "outage,loss" {
			t.Errorf("/incidents kinds %v, want the outage log's outage then the hop log's loss", kinds)
		}
	})

	t.Run("event streams", func(t *testing.T) {
		// A stream with nothing to send flushes nothing, headers included, so each
		// case keeps publishing until its first frame arrives.
		recent := time.Now().Truncate(time.Second)
		cases := []struct {
			path      string
			publish   func()
			wantFirst string // a hub sample published before the subscriber attached arrives as backfill
		}{
			{"/events", func() {}, "event: backfill"},
			{"/pingevents", func() {
				dashboard.sources.pingHub.PublishSample(PingSample{Timestamp: recent, Target: HopEndTarget, RTTMs: 9})
			}, "event: backfill|data: "},
			{"/hopsevents", func() { dashboard.sources.hopsHub.PublishSample(svHop(recent, 9)) }, "event: backfill|data: "},
			{"/skyevents", func() { dashboard.sources.tracker.broadcast(SkySnapshot{Timestamp: recent}) }, "data: "},
		}
		for _, c := range cases {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			request, _ := http.NewRequestWithContext(ctx, http.MethodGet, dashboard.base+c.path, nil)
			responses := make(chan *http.Response, 1)
			go func() {
				response, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Errorf("%s: %v", c.path, err)
					close(responses)
					return
				}
				responses <- response
			}()
			var response *http.Response
			for waiting := true; waiting; {
				c.publish()
				select {
				case response = <-responses:
					waiting = false
				case <-time.After(5 * time.Millisecond):
				}
			}
			if response == nil {
				cancel()
				continue
			}
			if response.StatusCode != 200 || response.Header.Get("Content-Type") != "text/event-stream" {
				t.Errorf("%s: %d %q", c.path, response.StatusCode, response.Header.Get("Content-Type"))
			}
			line, err := bufio.NewReader(response.Body).ReadString('\n')
			matched := false
			for _, want := range strings.Split(c.wantFirst, "|") {
				matched = matched || strings.HasPrefix(line, want)
			}
			if err != nil || !matched {
				t.Errorf("%s: first line %q (%v), want it to start %q", c.path, line, err, c.wantFirst)
			}
			cancel()
			response.Body.Close()
		}
	})
}

func TestServeDashboardRejectsBadAddress(t *testing.T) {
	t.Chdir(t.TempDir())
	sources := dashboardSources{
		telemetryHub: NewHub[TelemetrySample](1), pingHub: NewHub[PingSample](1), hopsHub: NewHub[HopSample](1),
		tracker: NewSkyTracker(Observer{}, ""),
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := serveDashboard(ctx, "127.0.0.1:99999", sources); err == nil {
		t.Error("an unusable listen address returned nil, want an error")
	}
}

func TestServeDashboardReturnsNilWhenCancelledFirst(t *testing.T) {
	t.Chdir(t.TempDir())
	sources := dashboardSources{
		telemetryHub: NewHub[TelemetrySample](1), pingHub: NewHub[PingSample](1), hopsHub: NewHub[HopSample](1),
		tracker: NewSkyTracker(Observer{}, ""),
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- serveDashboard(ctx, svFreeAddress(t), sources) }()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("got %v, want nil", err)
		}
	case <-time.After(shutdownGracePeriod + 2*time.Second):
		t.Fatal("serveDashboard kept running with a cancelled context")
	}
}

func svReadFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
