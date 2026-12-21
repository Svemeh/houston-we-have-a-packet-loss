package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// lpInTempDir moves into an empty directory, so every relative default
// (data/settings.json, data/starlink.json, .env) lands there and never in the
// real data folder. It also clears the location variables a real shell may set.
func lpInTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv(envLatitude, "")
	t.Setenv(envLongitude, "")
	return dir
}

// lpNoNetwork counts the requests the default transport refused while a test
// watched, so a Celestrak fetch can't leave the process and the test can tell.
type lpNoNetwork struct {
	mutex    sync.Mutex
	requests []string
}

var (
	lpInstallBlock sync.Once
	lpWatching     atomic.Pointer[lpNoNetwork]
)

// lpBlockNetwork swaps the default transport once and never back: run can
// return while its sky tracker is still fetching, and restoring the variable
// under that goroutine is a data race. Loopback still works for every test.
func lpBlockNetwork(t *testing.T) *lpNoNetwork {
	t.Helper()
	lpInstallBlock.Do(func() {
		loopback := http.DefaultTransport
		http.DefaultTransport = skRoundTrip(func(request *http.Request) (*http.Response, error) {
			host := request.URL.Hostname()
			if ip := net.ParseIP(host); host == "localhost" || ip != nil && ip.IsLoopback() {
				return loopback.RoundTrip(request)
			}
			if blocked := lpWatching.Load(); blocked != nil {
				blocked.mutex.Lock()
				blocked.requests = append(blocked.requests, request.URL.String())
				blocked.mutex.Unlock()
			}
			return nil, errors.New("network blocked in tests")
		})
	})
	blocked := &lpNoNetwork{}
	lpWatching.Store(blocked)
	t.Cleanup(func() { lpWatching.CompareAndSwap(blocked, nil) })
	return blocked
}

func (blocked *lpNoNetwork) seen() []string {
	blocked.mutex.Lock()
	defer blocked.mutex.Unlock()
	return slices.Clone(blocked.requests)
}

// lpLogFlags names every log file under dir and turns satellite tracking off:
// it is on by default, and with a real dish client it would read the dish's
// obstruction map and run the serving tracker.
func lpLogFlags(dir string) []string {
	return []string{
		"-track-satellite=false",
		"-log", filepath.Join(dir, "dish.jsonl"),
		"-hops-log", filepath.Join(dir, "hops.jsonl"),
		"-handover-log", filepath.Join(dir, "handovers.jsonl"),
		"-serving-log", filepath.Join(dir, "serving.jsonl"),
		"-outage-log", filepath.Join(dir, "outages.jsonl"),
		"-rollup-log", filepath.Join(dir, "rollup.jsonl"),
		"-obstruction-map", filepath.Join(dir, "map.json"),
	}
}

// lpSeedStale writes one record older than LogRetention into each log
// pruneLoop trims, so its first pass logs one line per file.
func lpSeedStale(t *testing.T, dir string, skip ...string) {
	t.Helper()
	stale := time.Now().Add(-LogRetention - time.Hour)
	seed := map[string]func(){
		"dish.jsonl":      func() { prWriteLog(t, dir, "dish.jsonl", TelemetrySample{Timestamp: stale}) },
		"hops.jsonl":      func() { prWriteLog(t, dir, "hops.jsonl", HopSample{Timestamp: stale}) },
		"handovers.jsonl": func() { prWriteLog(t, dir, "handovers.jsonl", HandoverSample{Boundary: stale}) },
		"serving.jsonl":   func() { prWriteLog(t, dir, "serving.jsonl", ServingSlot{Start: stale}) },
		"outages.jsonl":   func() { prWriteLog(t, dir, "outages.jsonl", DishOutage{Start: stale}) },
	}
	for name, write := range seed {
		if !slices.Contains(skip, name) {
			write()
		}
	}
}

// lpWaitForStartupPrune waits for pruneLoop's first pass: pruned stale lines
// from that many logs in dir, and an over-long line in failed others. Cancelling run
// while a prune is mid-swap leaves the log reopened after its Close, and
// Windows then cannot delete the temp dir.
func lpWaitForStartupPrune(t *testing.T, logged *prLogBuffer, dir string, pruned, failed int) {
	t.Helper()
	lpWaitFor(t, 5*time.Second, "the startup prune", func() bool {
		text := logged.String()
		return strings.Count(text, "pruned 1 samples from "+dir) >= pruned && strings.Count(text, "log prune failed: "+bufio.ErrTooLong.Error()) >= failed
	})
}

// lpRun calls run and returns its exit code and what it wrote.
func lpRun(ctx context.Context, args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(ctx, args, &out, &errOut)
	return code, out.String(), errOut.String()
}

// lpResult is what one call to run returned.
type lpResult struct {
	code           int
	stdout, stderr string
}

// lpStartRun runs run in the background; stop cancels it and returns its result.
func lpStartRun(t *testing.T, args ...string) (stop func() lpResult) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan lpResult, 1)
	go func() {
		code, stdout, stderr := lpRun(ctx, args...)
		finished <- lpResult{code, stdout, stderr}
	}()
	return func() lpResult {
		t.Helper()
		cancel()
		select {
		case got := <-finished:
			return got
		case <-time.After(5 * time.Second):
			t.Fatal("run did not return after cancel")
			return lpResult{}
		}
	}
}

// lpFreeAddress returns a loopback address with a port nothing listens on.
func lpFreeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()
	return address
}

// lpDirEntries lists the names in dir.
func lpDirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

func TestRunFlagsAndOneShot(t *testing.T) {
	cases := []struct {
		name       string
		args       []string
		wantCode   int
		wantStdout []string // substrings
		wantStderr []string // substrings
		exactOut   *string
	}{
		{name: "-version prints the version", args: []string{"-version"}, exactOut: skPtr(version + "\n")},
		{
			name: "an unknown flag is exit 2 with the usage", args: []string{"-bogus"}, wantCode: 2,
			wantStderr: []string{
				"flag provided but not defined: -bogus\n",
				"Usage of " + os.Args[0] + ":\n",
				"  -addr string\n    \tStarlink dish gRPC address (default \"" + DefaultDishAddress + "\")\n",
				"  -no-hops\n    \tdon't ping the hops along the path\n",
				"  -timeout duration\n    \tper-request timeout (default " + DefaultRequestTimeout.String() + ")\n",
			},
		},
		{
			name: "a bad value is exit 2", args: []string{"-timeout", "soon"}, wantCode: 2,
			wantStderr: []string{`invalid value "soon" for flag -timeout`, "Usage of "},
		},
		{name: "-h is the usage and exit 0", args: []string{"-h"}, wantStderr: []string{"Usage of ", "  -version\n"}},
		{
			name: "-oneshot against the fake dish", args: []string{"-oneshot", "-fake", "-no-hops"},
			wantStdout: []string{"✓ Connected to Starlink dish (received live telemetry)\n", "  hardware:  rev3_proto2 (fake)\n"},
		},
		{
			// Loopback port 1: refused at once, nothing leaves the machine.
			name: "-oneshot against no dish is exit 1", args: []string{"-oneshot", "-no-hops", "-addr", "127.0.0.1:1", "-timeout", "300ms"},
			wantCode: 1, wantStderr: []string{"✗ could not reach Starlink dish at 127.0.0.1:1: "},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prCaptureLog(t)
			dir := lpInTempDir(t)
			blocked := lpBlockNetwork(t)

			code, stdout, stderr := lpRun(context.Background(), c.args...)
			if code != c.wantCode {
				t.Errorf("exit code %d, want %d (stderr %q)", code, c.wantCode, stderr)
			}
			if c.exactOut != nil && stdout != *c.exactOut {
				t.Errorf("stdout = %q, want %q", stdout, *c.exactOut)
			}
			for _, want := range c.wantStdout {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout = %q, want it to contain %q", stdout, want)
				}
			}
			for _, want := range c.wantStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", stderr, want)
				}
			}
			if len(c.wantStderr) == 0 && stderr != "" {
				t.Errorf("stderr = %q, want nothing", stderr)
			}
			if names := lpDirEntries(t, dir); len(names) != 0 {
				t.Errorf("run left %v in the working directory, want nothing", names)
			}
			if seen := blocked.seen(); len(seen) != 0 {
				t.Errorf("run made HTTP requests %v, want none", seen)
			}
		})
	}
}

func TestRunStartupFailures(t *testing.T) {
	logFlags := []struct{ flag, label string }{
		{"-log", "log file"},
		{"-hops-log", "hops log file"},
		{"-handover-log", "handover log file"},
		{"-serving-log", "serving log file"},
		{"-outage-log", "outage log file"},
		{"-rollup-log", "rollup log file"},
	}
	for _, logFlag := range logFlags {
		t.Run("unopenable "+logFlag.flag, func(t *testing.T) {
			prCaptureLog(t)
			dir := lpInTempDir(t)
			blocked := filepath.Join(dir, "a-directory")
			if err := os.Mkdir(blocked, 0o755); err != nil {
				t.Fatal(err)
			}
			_, openErr := OpenLogFile[TelemetrySample](blocked)
			if openErr == nil {
				t.Fatal("opening a directory as a log should fail")
			}

			args := append([]string{"-fake", "-no-hops"}, lpLogFlags(dir)...)
			args = append(args, logFlag.flag, blocked) // the later flag wins
			code, stdout, stderr := lpRun(context.Background(), args...)

			want := fmt.Sprintf("✗ opening %s %q: %v\n", logFlag.label, blocked, openErr)
			if code != 1 || stderr != want || stdout != "" {
				t.Errorf("got code %d, stderr %q, stdout %q; want 1 and %q", code, stderr, stdout, want)
			}
		})
	}

	t.Run("an unparseable dish address", func(t *testing.T) {
		prCaptureLog(t)
		lpInTempDir(t)
		const address = "dns://%zz/x"
		_, clientErr := newCollector(false, address)
		if clientErr == nil {
			t.Fatal("want the address rejected")
		}
		code, _, stderr := lpRun(context.Background(), "-addr", address)
		if want := fmt.Sprintf("✗ %v\n", clientErr); code != 1 || stderr != want {
			t.Errorf("got code %d, stderr %q; want 1 and %q", code, stderr, want)
		}
	})

	t.Run("half a location in the environment", func(t *testing.T) {
		prCaptureLog(t)
		dir := lpInTempDir(t)
		t.Setenv(envLatitude, "59.9")
		code, _, stderr := lpRun(context.Background(), append([]string{"-fake", "-no-hops"}, lpLogFlags(dir)...)...)
		want := "✗ set both HOUSTON_LAT and HOUSTON_LON, or neither\n"
		if code != 1 || stderr != want {
			t.Errorf("got code %d, stderr %q; want 1 and %q", code, stderr, want)
		}
	})

	t.Run("the dashboard port is taken", func(t *testing.T) {
		prCaptureLog(t)
		lpInTempDir(t)
		lpBlockNetwork(t)
		// run returns at once, racing its startup prune, which can leave a log
		// reopened until the process exits. Windows can't delete an open file,
		// so these logs live outside t.TempDir and are removed best effort.
		dir, err := os.MkdirTemp("", "lp-port-taken-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()

		args := append([]string{"-fake", "-no-hops", "-web", listener.Addr().String()}, lpLogFlags(dir)...)
		code, _, stderr := lpRun(context.Background(), args...)
		if code != 1 || !strings.HasPrefix(stderr, "✗ server error: listen tcp "+listener.Addr().String()) {
			t.Errorf("got code %d, stderr %q; want 1 and the listen error", code, stderr)
		}
	})
}

func TestRunServesTheDashboardUntilCancelled(t *testing.T) {
	logged := prCaptureLog(t)
	dir := lpInTempDir(t)
	blocked := lpBlockNetwork(t)
	// A fresh element cache, so the sky tracker has no reason to fetch.
	skWriteCache(t, referenceOMM, time.Now())

	logs := filepath.Join(dir, "logs")
	prior := time.Now().Add(-time.Minute)
	lpSeedStale(t, logs, "dish.jsonl", "hops.jsonl")
	prWriteLog(t, logs, "dish.jsonl", TelemetrySample{Timestamp: prior.Add(-LogRetention - time.Hour)}, TelemetrySample{Timestamp: prior, LinkState: LinkStateOnline})
	prWriteLog(t, logs, "hops.jsonl", HopSample{Timestamp: prior.Add(-LogRetention - time.Hour)}, HopSample{Timestamp: prior, Hops: map[string]HopResult{HopEndTarget: {RTTMs: 30}}})

	address := lpFreeAddress(t)
	stop := lpStartRun(t, append([]string{"-fake", "-no-hops", "-web", address}, lpLogFlags(logs)...)...)

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: time.Second}
	var page *http.Response
	lpWaitFor(t, 5*time.Second, "the dashboard to answer", func() bool {
		response, err := client.Get("http://" + address + RouteIndex)
		if err != nil {
			return false
		}
		page = response
		return true
	})
	page.Body.Close()
	if page.StatusCode != http.StatusOK {
		t.Errorf("GET / = %d, want 200", page.StatusCode)
	}
	lpWaitForStartupPrune(t, logged, logs, 5, 0)

	got := stop()
	if got.code != 0 || got.stdout != "" || got.stderr != "" {
		t.Errorf("run = %d, stdout %q, stderr %q; want 0 and no output", got.code, got.stdout, got.stderr)
	}

	text := logged.String()
	for _, want := range []string{
		"dashboard live at http://" + address,
		"loaded 1 prior samples from " + filepath.Join(logs, "dish.jsonl"),
		"loaded 1 prior hop samples from " + filepath.Join(logs, "hops.jsonl"),
		"sky: no location set yet",
		"dish outages: not available from this collector",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("log = %q, want it to contain %q", text, want)
		}
	}
	samples := prReadLog[TelemetrySample](t, filepath.Join(logs, "dish.jsonl"))
	if len(samples) < 2 || !samples[0].Timestamp.Equal(prior) {
		t.Errorf("dish log = %+v, want the prior sample (the stale one pruned) and then the polls", samples)
	}
	if names := lpDirEntries(t, filepath.Join(dir, DataDir)); !slices.Equal(names, []string{filepath.Base(ElementCachePath)}) {
		t.Errorf("data folder holds %v, want only the seeded element cache", names)
	}
	if seen := blocked.seen(); len(seen) != 0 {
		t.Errorf("run made HTTP requests %v, want none", seen)
	}
}

// The real dish client against a closed loopback port: polls fail at once and
// nothing leaves the machine.
func TestRunWithUnreadablePriorLogsAndNoDishStillStarts(t *testing.T) {
	logged := prCaptureLog(t)
	dir := lpInTempDir(t)
	lpBlockNetwork(t)
	skWriteCache(t, referenceOMM, time.Now())
	lpSeedStale(t, dir, "dish.jsonl", "hops.jsonl")
	// A line over the scanner's limit makes the backfill read fail.
	tooLong := []byte(strings.Repeat("x", scannerMaxLineBytes+1) + "\n")
	for _, name := range []string{"dish.jsonl", "hops.jsonl"} {
		if err := os.WriteFile(filepath.Join(dir, name), tooLong, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stop := lpStartRun(t, append([]string{"-addr", "127.0.0.1:1", "-timeout", "300ms", "-no-hops", "-web", "127.0.0.1:0"}, lpLogFlags(dir)...)...)
	lpWaitForStartupPrune(t, logged, dir, 3, 2)
	lpWaitFor(t, 5*time.Second, "the outage poll to fail", func() bool { return strings.Contains(logged.String(), "dish outages: ") })
	got := stop()
	if got.code != 0 || got.stdout != "" || got.stderr != "" {
		t.Errorf("run = %d, stdout %q, stderr %q; want 0 and no output", got.code, got.stdout, got.stderr)
	}
	if strings.Contains(logged.String(), "dish outages: not available") {
		t.Error("the dish client offers outages; run should poll them")
	}
	if strings.Contains(logged.String(), "serving satellite") {
		t.Errorf("log = %q, want satellite tracking left off", logged.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "map.json")); !os.IsNotExist(err) {
		t.Errorf("obstruction map written (%v), want tracking off", err)
	}
	for _, want := range []string{"warning: could not load prior telemetry", "warning: could not load prior hop samples"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log = %q, want it to contain %q", logged.String(), want)
		}
	}
}
