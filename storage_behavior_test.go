package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// svWriteLines writes raw lines, each followed by a newline.
func svWriteLines(t *testing.T, path string, lines ...string) {
	t.Helper()
	content := ""
	for _, line := range lines {
		content += line + "\n"
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func svStampLine(second, value int) string {
	return fmt.Sprintf(`{"at":"%s","v":%d}`, svSecond(second).Format(time.RFC3339), value)
}

func svValues(stamps []svStamp) []int {
	values := []int{}
	for _, stamp := range stamps {
		values = append(values, stamp.V)
	}
	return values
}

func TestLogFileSourceSamplesRange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	svWriteLines(t, path, svStampLine(0, 0), svStampLine(10, 10), "{broken", svStampLine(20, 20), svStampLine(30, 30))
	source := NewLogFileSource[svStamp](path)

	cases := []struct {
		name  string
		query SampleQuery
		want  []int
	}{
		{"everything", SampleQuery{}, []int{0, 10, 20, 30}},
		{"since is inclusive", SampleQuery{Since: svSecond(10)}, []int{10, 20, 30}},
		{"since between records", SampleQuery{Since: svSecond(11)}, []int{20, 30}},
		{"until is exclusive", SampleQuery{Until: svSecond(20)}, []int{0, 10}},
		{"until between records", SampleQuery{Until: svSecond(21)}, []int{0, 10, 20}},
		{"since and until", SampleQuery{Since: svSecond(10), Until: svSecond(30)}, []int{10, 20}},
		{"until past everything", SampleQuery{Until: svSecond(99)}, []int{0, 10, 20, 30}},
		{"until before everything", SampleQuery{Until: svSecond(-1)}, []int{}},
		{"since past everything", SampleQuery{Since: svSecond(31)}, []int{}},
		{"empty half-open range", SampleQuery{Since: svSecond(10), Until: svSecond(10)}, []int{}},
	}
	for _, c := range cases {
		samples, err := source.Samples(context.Background(), c.query)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := svValues(samples); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestLogFileSourceMissingAndUnreadable(t *testing.T) {
	dir := t.TempDir()
	samples, err := NewLogFileSource[svStamp](filepath.Join(dir, "none.jsonl")).Samples(context.Background(), SampleQuery{Until: svSecond(5)})
	if err != nil || samples != nil {
		t.Errorf("missing log: %v, %v; want nil, nil", samples, err)
	}
	for _, path := range []string{filepath.Join(dir, "bad\x00name"), dir} {
		if _, err := NewLogFileSource[svStamp](path).Samples(context.Background(), SampleQuery{}); err == nil {
			t.Errorf("%q: want an error", path)
		}
	}
}

func TestOpenLogFileErrors(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "a-file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for name, path := range map[string]string{
		"parent is a file": filepath.Join(blocker, "log.jsonl"),
		"path is a folder": dir,
	} {
		if logFile, err := OpenLogFile[svStamp](path); err == nil || logFile != nil {
			t.Errorf("%s: got %v, %v; want nil and an error", name, logFile, err)
		}
	}
}

func TestLogFileAppendWritesOneLinePerSample(t *testing.T) {
	path := filepath.Join(t.TempDir(), "deep", "er", "log.jsonl")
	logFile, err := OpenLogFile[svStamp](path)
	if err != nil {
		t.Fatal(err)
	}
	for _, value := range []int{1, 2} {
		if err := logFile.Append(svStamp{At: svSecond(value), V: value}); err != nil {
			t.Fatal(err)
		}
	}
	// Flushed on every append: readable before Close.
	want := svStampLine(1, 1) + "\n" + svStampLine(2, 2) + "\n"
	if got := svReadFile(t, path); got != want {
		t.Errorf("before close: %q, want %q", got, want)
	}
	if err := logFile.Close(); err != nil {
		t.Fatal(err)
	}
	if err := logFile.Close(); err == nil {
		t.Error("second Close returned nil, want the already-closed error")
	}

	// Reopening appends rather than truncating.
	reopened, err := OpenLogFile[svStamp](path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if err := reopened.Append(svStamp{At: svSecond(3), V: 3}); err != nil {
		t.Fatal(err)
	}
	if got := svReadFile(t, path); got != want+svStampLine(3, 3)+"\n" {
		t.Errorf("after reopen: %q", got)
	}
}

// svFailing fails to marshal.
type svFailing struct{ At time.Time }

func (failing svFailing) SampleTime() time.Time        { return failing.At }
func (failing svFailing) MarshalJSON() ([]byte, error) { return nil, errors.New("no") }

func TestLogFileAppendMarshalErrorWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	logFile, err := OpenLogFile[svFailing](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	if err := logFile.Append(svFailing{}); err == nil {
		t.Error("want the marshal error")
	}
	if got := svReadFile(t, path); got != "" {
		t.Errorf("file %q, want empty", got)
	}
}

func TestLogFileAppendAfterCloseFails(t *testing.T) {
	logFile, err := OpenLogFile[svStamp](filepath.Join(t.TempDir(), "log.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	logFile.Close()
	if err := logFile.Append(svStamp{At: svT0}); err == nil {
		t.Error("append to a closed log returned nil")
	}
}

func TestPruneRewritesKeptLinesVerbatim(t *testing.T) {
	cases := []struct {
		name   string
		cutoff time.Time
		want   []string
	}{
		{"cutoff before everything drops only corrupt lines", svSecond(-1),
			[]string{`{"at":"2026-10-31T11:00:00Z",   "v":0, "extra":"kept as written"}`, svStampLine(10, 10), svStampLine(20, 20)}},
		{"cutoff is inclusive", svSecond(10), []string{svStampLine(10, 10), svStampLine(20, 20)}},
		{"cutoff after everything empties the log", svSecond(21), nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "log.jsonl")
			svWriteLines(t, path, `{"at":"2026-10-31T11:00:00Z",   "v":0, "extra":"kept as written"}`, "not json", svStampLine(10, 10), `{"at":"2026-10-31T11:00:15Z"`, svStampLine(20, 20))
			logFile, err := OpenLogFile[svStamp](path)
			if err != nil {
				t.Fatal(err)
			}
			defer logFile.Close()
			if err := logFile.Prune(c.cutoff); err != nil {
				t.Fatal(err)
			}
			want := ""
			for _, line := range c.want {
				want += line + "\n"
			}
			if got := svReadFile(t, path); got != want {
				t.Errorf("after prune:\n%q\nwant\n%q", got, want)
			}
			if err := logFile.Append(svStamp{At: svSecond(30), V: 30}); err != nil {
				t.Fatal(err)
			}
			if got := svReadFile(t, path); got != want+svStampLine(30, 30)+"\n" {
				t.Errorf("append after prune: %q", got)
			}
			svAssertNoStrays(t, filepath.Dir(path), "log.jsonl")
		})
	}
}

// svAssertNoStrays fails if dir holds anything but the named files.
func svAssertNoStrays(t *testing.T, dir string, keep ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	if !reflect.DeepEqual(names, keep) {
		t.Errorf("%s holds %v, want only %v", dir, names, keep)
	}
}

func TestPruneFailsCleanlyWhenTheTempFileCannotBeCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	svWriteLines(t, path, svStampLine(0, 0), svStampLine(10, 10))
	logFile, err := OpenLogFile[svStamp](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	// A folder where the temp file goes, with something in it so it can't be removed.
	if err := os.MkdirAll(filepath.Join(path+".tmp", "occupied"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := logFile.Prune(svSecond(5)); err == nil {
		t.Fatal("want an error")
	}
	if got := svReadFile(t, path); got != svStampLine(0, 0)+"\n"+svStampLine(10, 10)+"\n" {
		t.Errorf("a failed prune changed the log: %q", got)
	}
	if err := logFile.Append(svStamp{At: svSecond(20), V: 20}); err != nil {
		t.Errorf("append after a failed prune: %v", err)
	}
}

func TestPruneFailsCleanlyWhenTheTempFileVanishes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	svWriteLines(t, path, svStampLine(0, 0), svStampLine(10, 10))
	logFile, err := OpenLogFile[svStamp](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	logFile.afterPruneCopy = func() {
		if err := os.Remove(path + ".tmp"); err != nil {
			t.Error(err)
		}
	}
	if err := logFile.Prune(svSecond(5)); err == nil {
		t.Fatal("want an error")
	}
	if err := logFile.Append(svStamp{At: svSecond(20), V: 20}); err != nil {
		t.Fatal(err)
	}
	want := svStampLine(0, 0) + "\n" + svStampLine(10, 10) + "\n" + svStampLine(20, 20) + "\n"
	if got := svReadFile(t, path); got != want {
		t.Errorf("log after a failed swap %q, want the original plus the append", got)
	}
	svAssertNoStrays(t, filepath.Dir(path), "log.jsonl")
}

func TestOverlongLineIsAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "log.jsonl")
	svWriteLines(t, path, svStampLine(0, 0), `{"pad":"`+strings.Repeat("x", scannerMaxLineBytes)+`"}`, svStampLine(10, 10))
	original := svReadFile(t, path)

	samples, err := LoadSamplesSince[svStamp](path, time.Time{})
	if !errors.Is(err, bufio.ErrTooLong) || samples != nil {
		t.Errorf("load: %v, %v; want nil and bufio.ErrTooLong", samples, err)
	}

	logFile, err := OpenLogFile[svStamp](path)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	if err := logFile.Prune(time.Time{}); !errors.Is(err, bufio.ErrTooLong) {
		t.Errorf("prune: %v, want bufio.ErrTooLong", err)
	}
	if svReadFile(t, path) != original {
		t.Error("a failed prune changed the log")
	}
	svAssertNoStrays(t, filepath.Dir(path), "log.jsonl")
}

// svBigLog writes count ~300-byte lines one millisecond apart, ending at last,
// so the file is well past the 1 MB minimum tail read.
func svBigLog(t *testing.T, path string, count int, last time.Time) time.Time {
	t.Helper()
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	writer := bufio.NewWriter(file)
	first := last.Add(-time.Duration(count-1) * time.Millisecond)
	padding := strings.Repeat("p", 260)
	for i := range count {
		line, _ := json.Marshal(PingSample{Timestamp: first.Add(time.Duration(i) * time.Millisecond), Target: "1.1.1.1", Error: padding})
		writer.Write(line)
		writer.WriteByte('\n')
	}
	if err := writer.Flush(); err != nil {
		t.Fatal(err)
	}
	file.Close()
	return first
}

func TestLoadSamplesSinceOnALargeLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.jsonl")
	const count = 8000 // ~2.4 MB
	last := time.Now().Truncate(time.Millisecond)
	first := svBigLog(t, path, count, last)
	if info, err := os.Stat(path); err != nil || info.Size() < 2*minTailBytes {
		t.Fatalf("log is %v bytes, want over %d", info.Size(), 2*minTailBytes)
	}

	cases := []struct {
		name  string
		since time.Time
		want  int
	}{
		{"recent records sit in the tail", last.Add(-99 * time.Millisecond), 100},
		{"a since before the tail re-reads the whole file", first.Add(-time.Minute), count},
		{"a since exactly at the first record", first, count},
		{"zero reads everything", time.Time{}, count},
		{"a since in the future", last.Add(time.Hour), 0},
	}
	for _, c := range cases {
		samples, err := LoadSamplesSince[PingSample](path, c.since)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if len(samples) != c.want {
			t.Errorf("%s: %d samples, want %d", c.name, len(samples), c.want)
			continue
		}
		if c.want > 0 && (!samples[len(samples)-1].Timestamp.Equal(last) || samples[0].Timestamp.Before(c.since)) {
			t.Errorf("%s: range %v..%v", c.name, samples[0].Timestamp, samples[len(samples)-1].Timestamp)
		}
		for i := 1; i < len(samples); i++ {
			if !samples[i].Timestamp.After(samples[i-1].Timestamp) {
				t.Fatalf("%s: out of order at %d", c.name, i)
			}
		}
	}
}

func TestDownsampleWorstCaseLinkStateSeverity(t *testing.T) {
	cases := []struct {
		first, second string
		want          string
	}{
		{LinkStateOnline, LinkStateDegraded, LinkStateDegraded},
		{LinkStateDegraded, LinkStateOnline, LinkStateDegraded},
		{LinkStateDegraded, LinkStateObstructed, LinkStateObstructed},
		{LinkStateNoSignal, LinkStateObstructed, LinkStateNoSignal},
		{LinkStateObstructed, LinkStateNoSignal, LinkStateNoSignal},
		{LinkStateOffline, LinkStateOnline, LinkStateOnline},
		{LinkStateOnline, LinkStateOffline, LinkStateOnline},
		{LinkStateOffline, LinkStateOffline, LinkStateOffline},
		{"SOMETHING NEW", LinkStateOffline, "SOMETHING NEW"}, // unknown ranks with OFFLINE; the first stays
		{LinkStateOffline, "SOMETHING NEW", LinkStateOffline},
		{"SOMETHING NEW", LinkStateOnline, LinkStateOnline},
	}
	for _, c := range cases {
		samples := []TelemetrySample{
			{Timestamp: svSecond(0), LinkState: c.first, PollError: "first failed"},
			{Timestamp: svSecond(1), LinkState: c.second, PollError: "second failed"},
		}
		buckets, width := DownsampleWorstCase(samples, svSecond(0), svSecond(10), 1)
		if len(buckets) != 1 || width != 10*time.Second {
			t.Fatalf("%v: %d buckets of %v, want one of 10s", c, len(buckets), width)
		}
		if buckets[0].LinkState != c.want {
			t.Errorf("%s then %s: %s, want %s", c.first, c.second, buckets[0].LinkState, c.want)
		}
		wantError := ""
		if c.want == LinkStateOffline {
			wantError = "first failed"
		}
		if buckets[0].PollError != wantError {
			t.Errorf("%s then %s: poll error %q, want %q", c.first, c.second, buckets[0].PollError, wantError)
		}
	}
}

func TestTelemetrySampleWireShape(t *testing.T) {
	cases := []struct {
		sample TelemetrySample
		want   string
	}{
		{TelemetrySample{Timestamp: svT0, LinkState: LinkStateOffline, PollError: "dial timeout"},
			`{"timestamp":"2026-10-31T11:00:00Z","link_state":"OFFLINE","latency_ms":0,"download_mbps":0,"upload_mbps":0,"drop_rate_fraction":0,` +
				`"obstructed":false,"obstruction_fraction":null,"boresight_az_deg":0,"boresight_el_deg":0,"boresight_valid":false,` +
				`"uptime_seconds":0,"hardware_version":"","software_version":"","poll_error":"dial timeout"}`},
		{TelemetrySample{Timestamp: svT0, LinkState: LinkStateOnline, ObstructionSource: "houston", MapCoverage: 0.75, DishObstructed: true},
			`{"timestamp":"2026-10-31T11:00:00Z","link_state":"ONLINE","latency_ms":0,"download_mbps":0,"upload_mbps":0,"drop_rate_fraction":0,` +
				`"obstructed":false,"obstruction_fraction":null,"obstruction_source":"houston","map_coverage":0.75,"dish_obstructed":true,` +
				`"boresight_az_deg":0,"boresight_el_deg":0,"boresight_valid":false,"uptime_seconds":0,"hardware_version":"","software_version":""}`},
	}
	for _, c := range cases {
		raw, err := json.Marshal(c.sample)
		if err != nil || string(raw) != c.want {
			t.Errorf("got\n%s\nwant\n%s", raw, c.want)
		}
		if !c.sample.SampleTime().Equal(svT0) {
			t.Errorf("SampleTime %v", c.sample.SampleTime())
		}
	}
}

func TestSettingsLoad(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	var syntaxError *json.SyntaxError
	var typeError *json.UnmarshalTypeError
	cases := []struct {
		name    string
		path    string
		want    Settings
		wantErr any // nil, or a pointer to the error type wanted
	}{
		{"missing file", filepath.Join(dir, "none.json"), Settings{}, nil},
		{"empty object", write("empty.json", "{}"), Settings{}, nil},
		{"a location", write("location.json", `{"location":{"latitude_deg":59.91,"longitude_deg":10.76},"unknown":1}`), Settings{Location: &Observer{LatitudeDeg: 59.91, LongitudeDeg: 10.76}}, nil},
		{"corrupt", write("corrupt.json", "{nope"), Settings{}, &syntaxError},
		// encoding/json allocates the pointer before it finds the mismatch, so a failed load isn't zero.
		{"wrong type", write("typed.json", `{"location":"here"}`), Settings{Location: &Observer{}}, &typeError},
	}
	for _, c := range cases {
		settings, err := LoadSettings(c.path)
		switch target := c.wantErr.(type) {
		case nil:
			if err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		case **json.SyntaxError:
			if !errors.As(err, target) {
				t.Errorf("%s: %v, want a syntax error", c.name, err)
			}
		case **json.UnmarshalTypeError:
			if !errors.As(err, target) {
				t.Errorf("%s: %v, want a type error", c.name, err)
			}
		}
		if !reflect.DeepEqual(settings, c.want) {
			t.Errorf("%s: %+v, want %+v", c.name, settings, c.want)
		}
	}
	if _, err := LoadSettings(dir); err == nil {
		t.Error("reading a folder: want an error")
	}
}

func TestSettingsSave(t *testing.T) {
	cases := []struct {
		name     string
		settings Settings
		want     string
	}{
		{"empty", Settings{}, "{}\n"},
		{"location", Settings{Location: &Observer{LatitudeDeg: -33.86, LongitudeDeg: 151.21}},
			"{\n  \"location\": {\n    \"latitude_deg\": -33.86,\n    \"longitude_deg\": 151.21\n  }\n}\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "made", "for", "it")
			path := filepath.Join(dir, "settings.json")
			if err := SaveSettings(path, Settings{Location: &Observer{LatitudeDeg: 1}}); err != nil {
				t.Fatal(err)
			}
			if err := SaveSettings(path, c.settings); err != nil {
				t.Fatal(err)
			}
			if got := svReadFile(t, path); got != c.want {
				t.Errorf("file %q, want %q", got, c.want)
			}
			loaded, err := LoadSettings(path)
			if err != nil || !reflect.DeepEqual(loaded, c.settings) {
				t.Errorf("read back %+v (%v), want %+v", loaded, err, c.settings)
			}
			svAssertNoStrays(t, dir, "settings.json")
		})
	}
}

func TestSettingsSaveFailures(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "a-file")
	if err := os.WriteFile(blocker, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveSettings(filepath.Join(blocker, "settings.json"), Settings{}); err == nil {
		t.Error("parent is a file: want an error")
	}

	// The target is a folder: the rename fails and the temp file is cleaned up.
	target := filepath.Join(dir, "settings.json")
	if err := os.MkdirAll(filepath.Join(target, "inside"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := SaveSettings(target, Settings{}); err == nil {
		t.Error("target is a folder: want an error")
	}
	svAssertNoStrays(t, dir, "a-file", "settings.json")
	if svReadFile(t, blocker) != "keep" {
		t.Error("a failed save touched an unrelated file")
	}
}

func TestHubEdgeCases(t *testing.T) {
	t.Run("seeding replaces history and keeps the newest", func(t *testing.T) {
		hub := NewHub[int](3)
		hub.SeedHistory([]int{1, 2})
		hub.SeedHistory([]int{4, 5, 6, 7, 8})
		_, backfill, unsubscribe := hub.Subscribe()
		defer unsubscribe()
		if !reflect.DeepEqual(backfill, []int{6, 7, 8}) {
			t.Errorf("backfill %v, want [6 7 8]", backfill)
		}
	})
	t.Run("seeding with nothing clears history", func(t *testing.T) {
		hub := NewHub[int](3)
		hub.PublishSample(1)
		hub.SeedHistory(nil)
		_, backfill, unsubscribe := hub.Subscribe()
		defer unsubscribe()
		if len(backfill) != 0 {
			t.Errorf("backfill %v, want empty", backfill)
		}
	})
	t.Run("seeding doesn't alias the caller's slice", func(t *testing.T) {
		hub := NewHub[int](3)
		seed := []int{1, 2, 3}
		hub.SeedHistory(seed)
		seed[0] = 99
		_, backfill, unsubscribe := hub.Subscribe()
		defer unsubscribe()
		if !reflect.DeepEqual(backfill, []int{1, 2, 3}) {
			t.Errorf("backfill %v, want [1 2 3]", backfill)
		}
	})
	t.Run("backfill is a copy", func(t *testing.T) {
		hub := NewHub[int](3)
		hub.SeedHistory([]int{1, 2})
		_, backfill, unsubscribe := hub.Subscribe()
		defer unsubscribe()
		backfill[0] = 99
		_, again, unsubscribeAgain := hub.Subscribe()
		defer unsubscribeAgain()
		if !reflect.DeepEqual(again, []int{1, 2}) {
			t.Errorf("second backfill %v, want [1 2]", again)
		}
	})
	t.Run("zero retention keeps nothing", func(t *testing.T) {
		hub := NewHub[int](0)
		hub.SeedHistory([]int{1})
		hub.PublishSample(2)
		_, backfill, unsubscribe := hub.Subscribe()
		defer unsubscribe()
		if len(backfill) != 0 {
			t.Errorf("backfill %v, want empty", backfill)
		}
	})
	t.Run("every subscriber gets every sample in order, until it leaves", func(t *testing.T) {
		hub := NewHub[int](10)
		first, _, unsubscribeFirst := hub.Subscribe()
		second, _, unsubscribeSecond := hub.Subscribe()
		defer unsubscribeSecond()
		hub.PublishSample(1)
		hub.PublishSample(2)
		unsubscribeFirst()
		hub.PublishSample(3)

		var fromFirst []int
		for value := range first { // closed by unsubscribe
			fromFirst = append(fromFirst, value)
		}
		if !reflect.DeepEqual(fromFirst, []int{1, 2}) {
			t.Errorf("first got %v, want [1 2]", fromFirst)
		}
		var fromSecond []int
		for range 3 {
			fromSecond = append(fromSecond, <-second)
		}
		if !reflect.DeepEqual(fromSecond, []int{1, 2, 3}) {
			t.Errorf("second got %v, want [1 2 3]", fromSecond)
		}
		_, backfill, unsubscribeLate := hub.Subscribe()
		defer unsubscribeLate()
		if !reflect.DeepEqual(backfill, []int{1, 2, 3}) {
			t.Errorf("late backfill %v, want [1 2 3]", backfill)
		}
	})
}

func TestDownsampleWorstCaseMergesEveryField(t *testing.T) {
	low, high := 0.01, 0.3
	first := TelemetrySample{
		Timestamp: svSecond(0), LinkState: LinkStateOnline, LatencyMs: 90, DownloadMbps: 50, UploadMbps: 20,
		DropRateFraction: 0.1, Obstructed: true, ObstructionFraction: &high, ObstructionSource: "houston", MapCoverage: 0.5,
		BoresightAzimuthDeg: 10, BoresightElevationDeg: 70, BoresightValid: true, PowerWatts: 30, UptimeSeconds: 100,
		HardwareVersion: "hw1", SoftwareVersion: "sw1",
	}
	second := TelemetrySample{
		Timestamp: svSecond(1), LinkState: LinkStateDegraded, LatencyMs: 40, DownloadMbps: 150, UploadMbps: 5,
		DropRateFraction: 0.05, DishObstructed: true, ObstructionFraction: &low, MapCoverage: 0.75,
		BoresightAzimuthDeg: 20, BoresightElevationDeg: 60, PowerWatts: 45, UptimeSeconds: 101,
		SoftwareVersion: "sw2",
	}
	buckets, _ := DownsampleWorstCase([]TelemetrySample{first, second}, svSecond(0), svSecond(10), 1)
	if len(buckets) != 1 {
		t.Fatalf("%d buckets, want 1", len(buckets))
	}
	got := buckets[0]
	want := TelemetrySample{
		Timestamp: svSecond(0), LinkState: LinkStateDegraded, LatencyMs: 90,
		DownloadMbps: 150, UploadMbps: 20, // the highest throughput is kept, like every other field
		DropRateFraction: 0.1, Obstructed: true, DishObstructed: true, ObstructionFraction: &high,
		ObstructionSource: "", MapCoverage: 0.75, // the newest reading, even when empty
		BoresightAzimuthDeg: 10, BoresightElevationDeg: 70, BoresightValid: true, // the bucket's first
		PowerWatts: 45, UptimeSeconds: 101, HardwareVersion: "hw1", SoftwareVersion: "sw2",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged\n%+v\nwant\n%+v", got, want)
	}
	if *first.ObstructionFraction != 0.3 || *second.ObstructionFraction != 0.01 {
		t.Error("merging changed its inputs")
	}
}

func TestSaveSettingsRefusesUnencodableValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	var unsupported *json.UnsupportedValueError
	if err := SaveSettings(path, Settings{Location: &Observer{LatitudeDeg: math.NaN()}}); !errors.As(err, &unsupported) {
		t.Errorf("NaN latitude: %v, want *json.UnsupportedValueError", err)
	}
	svAssertNoStrays(t, dir)
}
