package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	satellite "github.com/joshuaferrara/go-satellite"
)

// A real, published ISS element set (the Wikipedia TLE example), used as a known-good reference.
const (
	skISSLine1 = "1 25544U 98067A   08264.51782528 -.00002182  00000-0 -11606-4 0  2927"
	skISSLine2 = "2 25544  51.6416 247.4627 0006703 130.5360 325.0288 15.72125391563537"
)

// skISSRecord is the same ISS element set as OMM fields.
var skISSRecord = ommRecord{
	ObjectName: "ISS (ZARYA)", NoradCatID: 25544,
	Epoch:      "2008-09-20T12:25:40.104192", // day 264.51782528 of 2008
	MeanMotion: 15.72125391, Eccentricity: 0.0006703, Inclination: 51.6416,
	RAOfAscNode: 247.4627, ArgOfPericenter: 130.5360, MeanAnomaly: 325.0288,
	BStar: -0.000011606, MeanMotionDot: -0.00002182, MeanMotionDDot: 0,
}

var skMoment = time.Date(2026, 10, 24, 8, 0, 0, 0, time.UTC)

// skRoundTrip fakes Celestrak: every request goes to the func, nothing leaves the process.
type skRoundTrip func(*http.Request) (*http.Response, error)

func (fn skRoundTrip) RoundTrip(request *http.Request) (*http.Response, error) { return fn(request) }

func skResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

// skCelestrak records each request and answers with status and body.
type skCelestrak struct {
	mutex    sync.Mutex
	requests []*http.Request
	status   int
	body     string
	err      error
	onCall   func()
}

func (fake *skCelestrak) client() *http.Client {
	return &http.Client{Transport: skRoundTrip(func(request *http.Request) (*http.Response, error) {
		fake.mutex.Lock()
		fake.requests = append(fake.requests, request)
		fake.mutex.Unlock()
		if fake.onCall != nil {
			fake.onCall()
		}
		if fake.err != nil {
			return nil, fake.err
		}
		return skResponse(fake.status, fake.body), nil
	})}
}

func (fake *skCelestrak) calls() int {
	fake.mutex.Lock()
	defer fake.mutex.Unlock()
	return len(fake.requests)
}

// skInTempDir moves into an empty directory, so ElementCachePath (relative) lands there.
func skInTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	return dir
}

func skWriteCache(t *testing.T, body string, modTime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(ElementCachePath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ElementCachePath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ElementCachePath, modTime, modTime); err != nil {
		t.Fatal(err)
	}
}

func skTracked(t *testing.T) []trackedSatellite {
	t.Helper()
	tracked, _, err := parseElementStream(strings.NewReader(referenceOMM), 0)
	if err != nil || len(tracked) != 2 {
		t.Fatalf("parse reference elements: %v, %d tracked", err, len(tracked))
	}
	return tracked
}

func TestSkObserverValidate(t *testing.T) {
	cases := []struct {
		name      string
		latitude  float64
		longitude float64
		wantErr   bool
	}{
		{"origin", 0, 0, false},
		{"north pole", 90, 0, false},
		{"south pole", -90, 0, false},
		{"date line east", 0, 180, false},
		{"date line west", 0, -180, false},
		{"latitude just over", 90.0001, 0, true},
		{"latitude just under", -90.0001, 0, true},
		{"longitude just over", 0, 180.0001, true},
		{"longitude just under", 0, -180.0001, true},
		{"NaN latitude", math.NaN(), 0, true},
		{"NaN longitude", 0, math.NaN(), true},
		{"infinite latitude", math.Inf(1), 0, true},
		{"infinite longitude", 0, math.Inf(-1), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Observer{LatitudeDeg: c.latitude, LongitudeDeg: c.longitude}.Validate()
			if (err != nil) != c.wantErr {
				t.Errorf("Validate(%v, %v) = %v, want error %v", c.latitude, c.longitude, err, c.wantErr)
			}
		})
	}
}

func TestSkLoadEnvFile(t *testing.T) {
	keys := []string{"SK_PLAIN", "SK_SPACED", "SK_DOUBLE", "SK_SINGLE", "SK_EQUALS", "SK_EMPTY", "SK_PRESET", "SK_COMMENTED", "SK_NOEQUALS"}
	for _, key := range keys {
		t.Setenv(key, "") // restored after the test
		os.Unsetenv(key)
	}
	t.Setenv("SK_PRESET", "from the environment")

	path := filepath.Join(t.TempDir(), ".env")
	content := strings.Join([]string{
		"# a comment",
		"",
		"   ",
		"SK_PLAIN=1",
		"  SK_SPACED  =  two words  ",
		`SK_DOUBLE="quoted"`,
		`SK_SINGLE='single'`,
		"SK_EQUALS=a=b",
		"SK_EMPTY=",
		"SK_PRESET=from the file",
		"#SK_COMMENTED=yes",
		"SK_NOEQUALS",
	}, "\n")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	loadEnvFile(path)

	cases := []struct {
		key       string
		want      string
		wantFound bool
	}{
		{"SK_PLAIN", "1", true},
		{"SK_SPACED", "two words", true},
		{"SK_DOUBLE", "quoted", true},
		{"SK_SINGLE", "single", true},
		{"SK_EQUALS", "a=b", true},
		{"SK_EMPTY", "", true},
		{"SK_PRESET", "from the environment", true}, // a real env var wins
		{"SK_COMMENTED", "", false},
		{"SK_NOEQUALS", "", false},
	}
	for _, c := range cases {
		got, found := os.LookupEnv(c.key)
		if got != c.want || found != c.wantFound {
			t.Errorf("%s = %q (set %v), want %q (set %v)", c.key, got, found, c.want, c.wantFound)
		}
	}

	loadEnvFile(filepath.Join(t.TempDir(), "missing.env")) // must not panic or set anything
}

func TestSkLoadObserverEdgeCases(t *testing.T) {
	type env struct{ latitude, longitude *string }
	str := func(value string) *string { return &value }
	cases := []struct {
		name       string
		env        env    // nil: unset
		dotEnv     string // written to .env when not ""
		settings   string // raw settings.json when not ""
		want       Observer
		wantSource string
		wantErr    bool
	}{
		{name: "nothing anywhere", wantSource: ""},
		{name: "env with whitespace", env: env{str(" 60.5 "), str("\t11.25 ")}, want: Observer{60.5, 11.25}, wantSource: LocationFromEnv},
		{name: "latitude not a number", env: env{str("north"), str("11")}, wantErr: true},
		{name: "longitude not a number", env: env{str("60"), str("east")}, wantErr: true},
		{name: "longitude out of range", env: env{str("60"), str("181")}, wantErr: true},
		{name: "only longitude", env: env{nil, str("11")}, wantErr: true},
		{name: "blank values count as unset", env: env{str("  "), str("")}, settings: `{"location":{"latitude_deg":1,"longitude_deg":2}}`, want: Observer{1, 2}, wantSource: LocationFromSettings},
		{name: "dotenv supplies both", dotEnv: "HOUSTON_LAT=59.5\nHOUSTON_LON=-3.25\n", want: Observer{59.5, -3.25}, wantSource: LocationFromEnv},
		{name: "dotenv beats settings", dotEnv: "HOUSTON_LAT=10\nHOUSTON_LON=20\n", settings: `{"location":{"latitude_deg":1,"longitude_deg":2}}`, want: Observer{10, 20}, wantSource: LocationFromEnv},
		{name: "env beats dotenv", env: env{str("1"), str("2")}, dotEnv: "HOUSTON_LAT=10\nHOUSTON_LON=20\n", want: Observer{1, 2}, wantSource: LocationFromEnv},
		{name: "dotenv with only one half", dotEnv: "HOUSTON_LAT=10\n", wantErr: true},
		{name: "corrupt settings are ignored", settings: `{not json`, wantSource: ""},
		{name: "settings without a location", settings: `{}`, wantSource: ""},
		{name: "settings location out of range is ignored", settings: `{"location":{"latitude_deg":95,"longitude_deg":2}}`, wantSource: ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := skInTempDir(t)
			for key, value := range map[string]*string{envLatitude: c.env.latitude, envLongitude: c.env.longitude} {
				t.Setenv(key, "")
				if value == nil {
					os.Unsetenv(key)
				} else {
					os.Setenv(key, *value)
				}
			}
			if c.dotEnv != "" {
				if err := os.WriteFile(filepath.Join(dir, envFilePath), []byte(c.dotEnv), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			settingsPath := filepath.Join(dir, "settings.json")
			if c.settings != "" {
				if err := os.WriteFile(settingsPath, []byte(c.settings), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			observer, source, err := LoadObserver(settingsPath)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if c.wantErr {
				if observer != (Observer{}) || source != "" {
					t.Errorf("on error got %+v from %q, want zero values", observer, source)
				}
				return
			}
			if observer != c.want || source != c.wantSource {
				t.Errorf("got %+v from %q, want %+v from %q", observer, source, c.want, c.wantSource)
			}
		})
	}
}

func TestSkBoresightAndCone(t *testing.T) {
	sky := NewSkyTracker(Observer{LatitudeDeg: 60, LongitudeDeg: 10}, LocationFromSettings)
	before := sky.Snapshot(skMoment)
	if !before.ConeIsAssumed || before.ConeElevationDeg != 90 || before.ConeAzimuthDeg != 0 {
		t.Errorf("before the dish reports: cone %.1f/%.1f assumed %v, want 0/90 assumed", before.ConeAzimuthDeg, before.ConeElevationDeg, before.ConeIsAssumed)
	}
	sky.SetBoresight(123.4, 65.2)
	after := sky.Snapshot(skMoment)
	if after.ConeIsAssumed || after.ConeAzimuthDeg != 123.4 || after.ConeElevationDeg != 65.2 {
		t.Errorf("after SetBoresight: cone %.1f/%.1f assumed %v, want 123.4/65.2 measured", after.ConeAzimuthDeg, after.ConeElevationDeg, after.ConeIsAssumed)
	}
	sky.SetBoresight(0, 90) // a dish really aimed at zenith is still a measured aim
	if snapshot := sky.Snapshot(skMoment); snapshot.ConeIsAssumed {
		t.Error("a reported zenith boresight should not read as assumed")
	}
}

func TestSkServiceFloor(t *testing.T) {
	cases := []struct {
		name         string
		set          []float64
		want         float64
		wantMeasured bool
		wantSnapshot float64
	}{
		{"default", nil, ServiceFloorElevationDeg, false, ServiceFloorElevationDeg},
		{"measured", []float64{26.4}, 26.4, true, 26.4},
		{"snapshot rounds to 0.1", []float64{26.44}, 26.44, true, 26.4},
		{"latest wins", []float64{30, 27.5}, 27.5, true, 27.5},
		{"zero falls back to default", []float64{30, 0}, ServiceFloorElevationDeg, false, ServiceFloorElevationDeg},
		{"negative falls back to default", []float64{-5}, ServiceFloorElevationDeg, false, ServiceFloorElevationDeg},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sky := NewSkyTracker(Observer{}, "")
			for _, floor := range c.set {
				sky.SetServiceFloor(floor)
			}
			if got := sky.ServiceFloor(); got != c.want {
				t.Errorf("ServiceFloor() = %v, want %v", got, c.want)
			}
			snapshot := sky.Snapshot(skMoment)
			if snapshot.ServiceFloorDeg != c.wantSnapshot || snapshot.ServiceFloorMeasured != c.wantMeasured {
				t.Errorf("snapshot floor %v measured %v, want %v measured %v", snapshot.ServiceFloorDeg, snapshot.ServiceFloorMeasured, c.wantSnapshot, c.wantMeasured)
			}
		})
	}
}

func TestSkLocationAndSetObserver(t *testing.T) {
	skInTempDir(t)
	sky := NewSkyTracker(Observer{}, "")
	if observer, source := sky.Location(); observer != (Observer{}) || source != "" {
		t.Fatalf("fresh tracker: %+v from %q", observer, source)
	}
	if sky.Snapshot(skMoment).LocationSet {
		t.Error("no location yet, but snapshot says it is set")
	}

	// No cache on disk: the observer still moves.
	sky.SetObserver(Observer{LatitudeDeg: 59.9, LongitudeDeg: 10.7}, LocationFromSettings)
	if observer, source := sky.Location(); observer != (Observer{59.9, 10.7}) || source != LocationFromSettings {
		t.Errorf("after SetObserver: %+v from %q", observer, source)
	}
	if snapshot := sky.Snapshot(skMoment); !snapshot.LocationSet || snapshot.TrackedCount != 0 {
		t.Errorf("after SetObserver without a cache: set %v, tracked %d", snapshot.LocationSet, snapshot.TrackedCount)
	}

	// The reference cache holds inclinations 53.05° and 43° (and one broken record).
	fetched := skMoment.Add(-time.Hour)
	skWriteCache(t, referenceOMM, fetched)
	cases := []struct {
		name        string
		latitude    float64
		wantTracked int
	}{
		{"equator keeps both", 0, 2},
		{"70N drops the 43 degree shell", 70, 1},
		{"70S drops it too", -70, 1},
		{"80N reaches nothing, previous set stays", 80, 1},
		{"back to 60N", 60, 2},
	}
	for _, c := range cases {
		sky.SetObserver(Observer{LatitudeDeg: c.latitude}, LocationFromEnv)
		snapshot := sky.Snapshot(skMoment)
		if snapshot.TrackedCount != c.wantTracked || snapshot.CatalogCount != 3 {
			t.Errorf("%s: tracked %d of %d, want %d of 3", c.name, snapshot.TrackedCount, snapshot.CatalogCount, c.wantTracked)
		}
		if snapshot.ElementsAgeS != 3600 {
			t.Errorf("%s: elements age %ds, want the cache file's age 3600s", c.name, snapshot.ElementsAgeS)
		}
		if _, source := sky.Location(); source != LocationFromEnv {
			t.Errorf("%s: source %q", c.name, source)
		}
	}
}

func TestSkAngularSeparation(t *testing.T) {
	cases := []struct {
		name               string
		azA, elA, azB, elB float64
		want               float64
	}{
		{"same point", 123.4, 45.6, 123.4, 45.6, 0},
		{"same point on the horizon", 10, 0, 10, 0, 0},
		{"quarter turn on the horizon", 0, 0, 90, 0, 90},
		{"horizon to zenith", 0, 0, 0, 90, 90},
		{"opposite horizons", 0, 0, 180, 0, 180},
		{"azimuth is meaningless at zenith", 0, 90, 180, 90, 0},
		{"wraps through north", 350, 0, 10, 0, 20},
		{"straight over the top", 0, 60, 180, 60, 60},
		{"elevation only", 45, 10, 45, 40, 30},
		{"below the horizon counts", 0, -10, 0, 10, 20},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := angularSeparation(c.azA, c.elA, c.azB, c.elB)
			if math.IsNaN(got) || math.Abs(got-c.want) > 1e-5 { // acos loses ~1e-6° next to 0
				t.Errorf("angularSeparation(%v,%v,%v,%v) = %v, want %v", c.azA, c.elA, c.azB, c.elB, got, c.want)
			}
			if back := angularSeparation(c.azB, c.elB, c.azA, c.elA); math.Abs(back-got) > 1e-9 {
				t.Errorf("not symmetric: %v vs %v", got, back)
			}
		})
	}
}

func TestSkLoadCachedElements(t *testing.T) {
	cases := []struct {
		name        string
		cache       *string // nil: no file
		latitude    float64
		wantErr     bool
		wantTracked int
	}{
		{name: "no cache file", wantErr: true},
		{name: "not JSON", cache: skPtr("{truncated"), wantErr: true},
		{name: "empty catalog", cache: skPtr("[]"), wantErr: true},
		{name: "nothing reaches the latitude", cache: skPtr(referenceOMM), latitude: 85, wantErr: true},
		{name: "usable cache", cache: skPtr(referenceOMM), wantTracked: 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			skInTempDir(t)
			fetched := skMoment.Add(-90 * time.Minute)
			if c.cache != nil {
				skWriteCache(t, *c.cache, fetched)
			}
			sky := NewSkyTracker(Observer{LatitudeDeg: c.latitude}, LocationFromSettings)
			err := sky.loadCachedElements()
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			snapshot := sky.Snapshot(skMoment)
			if c.wantErr {
				if snapshot.TrackedCount != 0 || snapshot.ElementsAgeS != -1 {
					t.Errorf("failed load still stored elements: %+v", snapshot)
				}
				return
			}
			if snapshot.TrackedCount != c.wantTracked || snapshot.CatalogCount != 3 || snapshot.ElementsAgeS != 5400 {
				t.Errorf("tracked %d of %d, age %d; want %d of 3, age 5400", snapshot.TrackedCount, snapshot.CatalogCount, snapshot.ElementsAgeS, c.wantTracked)
			}
		})
	}
}

func skPtr[T any](value T) *T { return &value }

func TestSkParseElementStream(t *testing.T) {
	oneRecord := func(inclination float64) string {
		return `[{"OBJECT_NAME":"X","NORAD_CAT_ID":1,"EPOCH":"2026-10-24T05:46:12.000288","MEAN_MOTION":15.06,"ECCENTRICITY":0.0001,` +
			`"INCLINATION":` + strconv.FormatFloat(inclination, 'f', -1, 64) + `,"RA_OF_ASC_NODE":0,"ARG_OF_PERICENTER":0,"MEAN_ANOMALY":0,"BSTAR":0,"MEAN_MOTION_DOT":0,"MEAN_MOTION_DDOT":0}]`
	}
	cases := []struct {
		name        string
		body        string
		latitude    float64
		wantErr     bool
		wantTracked int
		wantCatalog int
	}{
		{name: "not JSON", body: "nope", wantErr: true},
		{name: "object, not array", body: `{"OBJECT_NAME":"X"}`, wantErr: true},
		{name: "empty array", body: "[]", wantTracked: 0, wantCatalog: 0},
		{name: "reference set at the equator", body: referenceOMM, wantTracked: 2, wantCatalog: 3},
		{name: "reference set at 70S", body: referenceOMM, latitude: -70, wantTracked: 1, wantCatalog: 3},
		{name: "reference set at 80N", body: referenceOMM, latitude: 80, wantTracked: 0, wantCatalog: 3},
		{name: "unparsable epoch is skipped", body: strings.Replace(oneRecord(53), "2026-10-24T05:46:12.000288", "yesterday", 1), wantTracked: 0, wantCatalog: 1},
		{name: "retrograde sun-synchronous orbit reaches 80N", body: oneRecord(97.6), latitude: 80, wantTracked: 1, wantCatalog: 1},
		{name: "53 degree shell reaches exactly 76N", body: oneRecord(53), latitude: 76, wantTracked: 1, wantCatalog: 1},
		{name: "53 degree shell misses 76.1N", body: oneRecord(53), latitude: 76.1, wantTracked: 0, wantCatalog: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tracked, catalog, err := parseElementStream(strings.NewReader(c.body), c.latitude)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if len(tracked) != c.wantTracked || catalog != c.wantCatalog {
				t.Errorf("tracked %d of %d, want %d of %d", len(tracked), catalog, c.wantTracked, c.wantCatalog)
			}
		})
	}
}

func TestSkTLEChecksumOnRealTLE(t *testing.T) {
	for _, line := range []string{skISSLine1, skISSLine2} {
		if got := tleChecksum(line[:68]); got != line[68:] {
			t.Errorf("tleChecksum(%q) = %s, want %s", line[:68], got, line[68:])
		}
	}
	cases := []struct {
		line string
		want string
	}{
		{"", "0"},
		{"abc", "0"},
		{"-", "1"},
		{"+", "0"},
		{"99", "8"},
		{"1-2-3", "8"},
	}
	for _, c := range cases {
		if got := tleChecksum(c.line); got != c.want {
			t.Errorf("tleChecksum(%q) = %s, want %s", c.line, got, c.want)
		}
	}
}

func TestSkOMMToTLEMatchesRealTLE(t *testing.T) {
	line1, line2, err := ommToTLE(skISSRecord)
	if err != nil {
		t.Fatal(err)
	}
	if len(line1) != 69 || len(line2) != 69 {
		t.Fatalf("line lengths %d/%d, want 69/69:\n%s\n%s", len(line1), len(line2), line1, line2)
	}
	fields := []struct {
		name      string
		got, want string
	}{
		{"line number", line1[0:2], "1 "},
		{"catalog number", line1[2:7], "00000"},
		{"classification", line1[7:8], "U"},
		{"epoch", line1[18:32], skISSLine1[18:32]},
		{"mean motion dot", line1[33:43], skISSLine1[33:43]},
		{"mean motion ddot (zero)", line1[44:52], " 00000+0"},
		{"bstar", line1[53:61], skISSLine1[53:61]},
		{"line 2 elements", line2[7:63], skISSLine2[7:63]},
		{"line 1 checksum", line1[68:], tleChecksum(line1[:68])},
		{"line 2 checksum", line2[68:], tleChecksum(line2[:68])},
	}
	for _, field := range fields {
		if field.got != field.want {
			t.Errorf("%s = %q, want %q\n%s\n%s", field.name, field.got, field.want, line1, line2)
		}
	}

	reference := satellite.TLEToSat(skISSLine1, skISSLine2, satellite.GravityWGS84)
	converted := satellite.TLEToSat(line1, line2, satellite.GravityWGS84)
	for _, hours := range []int{0, 1, 12, 36} {
		at := time.Date(2008, 9, 20, 12, 25, 40, 0, time.UTC).Add(time.Duration(hours) * time.Hour)
		want, _ := satellite.Propagate(reference, at.Year(), int(at.Month()), at.Day(), at.Hour(), at.Minute(), at.Second())
		got, _ := satellite.Propagate(converted, at.Year(), int(at.Month()), at.Day(), at.Hour(), at.Minute(), at.Second())
		if math.Abs(got.X-want.X) > 1e-6 || math.Abs(got.Y-want.Y) > 1e-6 || math.Abs(got.Z-want.Z) > 1e-6 {
			t.Errorf("+%dh: converted %+v, real TLE %+v", hours, got, want)
		}
	}
}

func TestSkOMMToTLERejectsWhatATLECannotHold(t *testing.T) {
	cases := []struct {
		name   string
		modify func(*ommRecord)
	}{
		{"unparsable epoch", func(r *ommRecord) { r.Epoch = "2008-09-20 12:25:40" }},
		{"NaN mean motion", func(r *ommRecord) { r.MeanMotion = math.NaN() }},
		{"infinite bstar", func(r *ommRecord) { r.BStar = math.Inf(1) }},
		{"NaN ddot", func(r *ommRecord) { r.MeanMotionDDot = math.NaN() }},
		{"zero mean motion", func(r *ommRecord) { r.MeanMotion = 0 }},
		{"mean motion of 100", func(r *ommRecord) { r.MeanMotion = 100 }},
		{"negative eccentricity", func(r *ommRecord) { r.Eccentricity = -0.001 }},
		{"eccentricity of 1", func(r *ommRecord) { r.Eccentricity = 1 }},
		{"negative inclination", func(r *ommRecord) { r.Inclination = -0.1 }},
		{"inclination over 180", func(r *ommRecord) { r.Inclination = 180.1 }},
		{"mean motion dot too wide", func(r *ommRecord) { r.MeanMotionDot = 1.5 }},
		{"ddot too large", func(r *ommRecord) { r.MeanMotionDDot = 1e12 }},
		{"bstar too large", func(r *ommRecord) { r.BStar = -1e10 }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			record := skISSRecord
			c.modify(&record)
			if line1, line2, err := ommToTLE(record); err == nil {
				t.Errorf("accepted:\n%s\n%s", line1, line2)
			}
		})
	}

	accepted := []struct {
		name   string
		modify func(*ommRecord)
	}{
		{"epoch without fractional seconds", func(r *ommRecord) { r.Epoch = "2008-09-20T12:25:40" }},
		{"inclination of exactly 180", func(r *ommRecord) { r.Inclination = 180 }},
		{"circular orbit", func(r *ommRecord) { r.Eccentricity = 0 }},
		{"negative angles are wrapped", func(r *ommRecord) { r.RAOfAscNode, r.ArgOfPericenter, r.MeanAnomaly = -10, -720, -0.5 }},
	}
	for _, c := range accepted {
		t.Run(c.name, func(t *testing.T) {
			record := skISSRecord
			c.modify(&record)
			line1, line2, err := ommToTLE(record)
			if err != nil {
				t.Fatalf("rejected: %v", err)
			}
			if len(line1) != 69 || len(line2) != 69 {
				t.Errorf("line lengths %d/%d", len(line1), len(line2))
			}
		})
	}

	record := skISSRecord
	record.RAOfAscNode, record.ArgOfPericenter, record.MeanAnomaly = -10, -720, -0.5
	_, line2, _ := ommToTLE(record)
	// BUG? normaliseDegrees(-720) returns negative zero, so the TLE column reads " -0.0000" (and the
	// checksum counts the '-'). go-satellite still parses it as 0, so propagation is unaffected.
	if got := line2[17:25] + "|" + line2[34:42] + "|" + line2[43:51]; got != "350.0000| -0.0000|359.5000" {
		t.Errorf("wrapped angles = %q, want 350.0000| -0.0000|359.5000", got)
	}
}

func TestSkTLEExponent(t *testing.T) {
	cases := []struct {
		value   float64
		want    string
		wantErr bool
	}{
		{0, " 00000+0", false},
		{math.Copysign(0, -1), " 00000+0", false}, // a real negative zero
		{1e-11, " 00000+0", false},                // below 1e-10 is zero
		{-5e-11, " 00000+0", false},               // so is a tiny negative
		{2e-10, " 20000-9", false},                // smallest exponent that fits
		{-0.000011606, "-11606-4", false},
		{0.5, " 50000+0", false},
		{-1.5, "-15000+1", false},
		{0.999999, " 10000+1", false}, // mantissa rounds up a digit
		{9.9e8, " 99000+9", false},    // largest exponent that fits
		{1e9, "", true},
		{-2e10, "", true},
	}
	for _, c := range cases {
		got, err := tleExponent(c.value)
		if (err != nil) != c.wantErr || got != c.want {
			t.Errorf("tleExponent(%g) = %q, %v; want %q, error %v", c.value, got, err, c.want, c.wantErr)
		}
	}
}

func TestSkNormaliseDegrees(t *testing.T) {
	cases := []struct{ in, want float64 }{
		{0, 0},
		{359.9, 359.9},
		{360, 0},
		{725, 5},
		{-10, 350},
		{-360, 0},
		{-725, 355},
		{-0.5, 359.5},
	}
	for _, c := range cases {
		if got := normaliseDegrees(c.in); math.Abs(got-c.want) > 1e-9 || got < 0 && got != 0 {
			t.Errorf("normaliseDegrees(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestSkSnapshotWithoutElementsOrLocation(t *testing.T) {
	cases := []struct {
		name          string
		source        string
		storeElements bool
		fetchedAgo    time.Duration
		wantLocation  bool
		wantTracked   int
		wantAge       int64
		wantStale     bool
	}{
		{name: "nothing yet", wantAge: -1},
		{name: "location but no elements", source: LocationFromSettings, wantLocation: true, wantAge: -1},
		{name: "elements but no location", storeElements: true, fetchedAgo: time.Hour, wantTracked: 2, wantAge: 3600},
		{name: "exactly at the stale limit", storeElements: true, fetchedAgo: TLEStaleAfter, wantTracked: 2, wantAge: int64(TLEStaleAfter.Seconds())},
		{name: "past the stale limit", storeElements: true, fetchedAgo: TLEStaleAfter + time.Second, wantTracked: 2, wantAge: int64(TLEStaleAfter.Seconds()) + 1, wantStale: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sky := NewSkyTracker(Observer{LatitudeDeg: 60, LongitudeDeg: 10}, c.source)
			if c.storeElements {
				sky.storeElements(skTracked(t), 3, skMoment.Add(-c.fetchedAgo))
			}
			snapshot := sky.Snapshot(skMoment)
			if !snapshot.Timestamp.Equal(skMoment) || snapshot.LocationSet != c.wantLocation || snapshot.TrackedCount != c.wantTracked ||
				snapshot.ElementsAgeS != c.wantAge || snapshot.ElementsAreStale != c.wantStale {
				t.Errorf("got %+v", snapshot)
			}
			if len(snapshot.Objects) != 0 || snapshot.InConeCount != 0 {
				t.Errorf("objects without both elements and a location: %+v", snapshot.Objects)
			}
			raw, err := json.Marshal(snapshot)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), `"objects":[]`) {
				t.Errorf("objects should encode as [], not null: %s", raw)
			}
		})
	}
}

func TestSkSnapshotSky(t *testing.T) {
	tracked := skTracked(t)
	observer := observerUnder(tracked[0].propagator, skMoment) // STARLINK-1008 passes high
	sky := NewSkyTracker(observer, LocationFromSettings)
	sky.storeElements(tracked, 3, skMoment.Add(-time.Hour))

	for _, floor := range []float64{0, 85, 89.9} { // 0: the default 25° floor
		sky.SetServiceFloor(floor)
		snapshot := sky.Snapshot(skMoment)
		if len(snapshot.Objects) == 0 || snapshot.Objects[0].Name != "STARLINK-1008" {
			t.Fatalf("floor %v: objects %+v, want STARLINK-1008 first", floor, snapshot.Objects)
		}
		top := snapshot.Objects[0]
		if top.ElevationDeg < 50 || top.RangeKm < 500 || top.RangeKm > 1000 {
			t.Errorf("floor %v: high pass reads el %.1f, range %.0f", floor, top.ElevationDeg, top.RangeKm)
		}
		inCone := 0
		for i, object := range snapshot.Objects {
			if object.ElevationDeg < 0 {
				t.Errorf("below the horizon: %+v", object)
			}
			if i > 0 && object.ElevationDeg > snapshot.Objects[i-1].ElevationDeg {
				t.Errorf("not sorted by elevation: %+v", snapshot.Objects)
			}
			if object.InCone != (object.ElevationDeg >= sky.ServiceFloor()) {
				t.Errorf("floor %v: %+v has the wrong in-cone flag", floor, object)
			}
			if object.InCone {
				inCone++
			}
			if object.AzimuthDeg != math.Round(object.AzimuthDeg*10)/10 || object.ElevationDeg != math.Round(object.ElevationDeg*10)/10 || object.RangeKm != math.Round(object.RangeKm) {
				t.Errorf("not rounded for the wire: %+v", object)
			}
		}
		if snapshot.InConeCount != inCone {
			t.Errorf("floor %v: in-cone count %d, flagged %d", floor, snapshot.InConeCount, inCone)
		}
		if floor == 89.9 && (top.InCone || inCone != 0) {
			t.Errorf("nothing sits above an 89.9° floor here: %+v", snapshot.Objects)
		}
		if floor == 0 && !top.InCone {
			t.Errorf("a %.1f° pass is above the default floor", top.ElevationDeg)
		}
	}
}

func TestSkConstellationEmpty(t *testing.T) {
	sky := NewSkyTracker(Observer{}, "")
	constellation := sky.Constellation(skMoment.Add(300 * time.Millisecond))
	if !constellation.Timestamp.Equal(skMoment) || constellation.Satellites == nil || len(constellation.Satellites) != 0 {
		t.Errorf("no elements: %+v", constellation)
	}
	raw, _ := json.Marshal(constellation)
	if !strings.Contains(string(raw), `"satellites":[]`) {
		t.Errorf("satellites should encode as []: %s", raw)
	}
	local := time.FixedZone("UTC+2", 2*3600)
	if got := sky.Constellation(skMoment.In(local)).Timestamp; got.Location() != time.UTC || !got.Equal(skMoment) {
		t.Errorf("timestamp %v, want UTC", got)
	}
}

func TestSkSubscribeAndBroadcast(t *testing.T) {
	sky := NewSkyTracker(Observer{}, "")
	if sky.hasSubscribers() {
		t.Fatal("fresh tracker has subscribers")
	}
	first, unsubscribeFirst := sky.Subscribe()
	second, unsubscribeSecond := sky.Subscribe()
	if !sky.hasSubscribers() {
		t.Fatal("no subscribers after Subscribe")
	}

	stamp := func(i int) SkySnapshot { return SkySnapshot{InConeCount: i} }
	sky.broadcast(stamp(1))
	for name, stream := range map[string]<-chan SkySnapshot{"first": first, "second": second} {
		select {
		case got := <-stream:
			if got.InConeCount != 1 {
				t.Errorf("%s got %+v", name, got)
			}
		default:
			t.Errorf("%s got nothing", name)
		}
	}

	// A subscriber that never reads holds skySubscriberQueueDepth snapshots and drops the rest without blocking.
	for i := 0; i < skySubscriberQueueDepth+3; i++ {
		sky.broadcast(stamp(10 + i))
	}
	for i := 0; i < skySubscriberQueueDepth; i++ {
		if got := <-first; got.InConeCount != 10+i {
			t.Errorf("queued snapshot %d = %d, want %d", i, got.InConeCount, 10+i)
		}
	}
	select {
	case got := <-first:
		t.Errorf("expected the overflow to be dropped, got %+v", got)
	default:
	}

	unsubscribeFirst()
	unsubscribeFirst() // twice is harmless
	if !sky.hasSubscribers() {
		t.Error("second subscriber should still count")
	}
	for range skySubscriberQueueDepth {
		<-first // drain what was queued before the close
	}
	if _, open := <-first; open {
		t.Error("stream still open after unsubscribe")
	}
	sky.broadcast(stamp(99)) // must not send on the closed stream
	unsubscribeSecond()
	if sky.hasSubscribers() {
		t.Error("subscribers left after both unsubscribed")
	}
}

func TestSkElementsAgeAndRevalidation(t *testing.T) {
	sky := NewSkyTracker(Observer{}, "")
	if age := sky.elementsAge(); age != -1 {
		t.Errorf("no elements: age %v, want -1", age)
	}
	sky.markElementsRevalidated()
	if age := sky.elementsAge(); age != -1 {
		t.Errorf("revalidating nothing must not invent an age: %v", age)
	}

	sky.storeElements(skTracked(t), 3, time.Now().Add(-5*time.Hour))
	if age := sky.elementsAge(); age < 5*time.Hour || age > 5*time.Hour+time.Minute {
		t.Errorf("age %v, want about 5h", age)
	}
	sky.markElementsRevalidated()
	if age := sky.elementsAge(); age < 0 || age > time.Minute {
		t.Errorf("after revalidation age %v, want about 0", age)
	}
	if snapshot := sky.Snapshot(time.Now()); snapshot.TrackedCount != 2 || snapshot.CatalogCount != 3 {
		t.Errorf("revalidation changed the elements: %+v", snapshot)
	}
}

func TestSkRefreshElements(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		transport   error
		latitude    float64
		preloaded   bool // elements stored 5 h ago before the fetch
		wantErr     bool
		wantTracked int
		wantCatalog int
		wantFresh   bool // elements age reset to about 0
		wantCache   bool // response written to ElementCachePath
	}{
		{name: "fresh download", status: 200, body: referenceOMM, wantTracked: 2, wantCatalog: 3, wantFresh: true, wantCache: true},
		{name: "fresh download replaces old set", status: 200, body: referenceOMM, latitude: 70, preloaded: true, wantTracked: 1, wantCatalog: 3, wantFresh: true, wantCache: true},
		{name: "not updated, nothing loaded", status: 403, body: "Data has not updated since your last request", wantErr: true},
		{name: "not updated, set revalidated", status: 403, body: "Data has not updated since your last request", preloaded: true, wantTracked: 2, wantCatalog: 3, wantFresh: true},
		{name: "other refusal", status: 403, body: "  go away  ", preloaded: true, wantErr: true, wantTracked: 2, wantCatalog: 3},
		{name: "server error keeps old set", status: 500, body: "oops", preloaded: true, wantErr: true, wantTracked: 2, wantCatalog: 3},
		{name: "truncated JSON is not cached", status: 200, body: referenceOMM[:200], wantErr: true},
		{name: "empty catalog is not cached", status: 200, body: "[]", wantErr: true},
		{name: "nothing reaches the latitude", status: 200, body: referenceOMM, latitude: 85, wantErr: true},
		{name: "transport failure", transport: errors.New("no route"), preloaded: true, wantErr: true, wantTracked: 2, wantCatalog: 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			skInTempDir(t)
			fake := &skCelestrak{status: c.status, body: c.body, err: c.transport}
			sky := NewSkyTracker(Observer{LatitudeDeg: c.latitude}, LocationFromSettings)
			sky.httpClient = fake.client()
			if c.preloaded {
				sky.storeElements(skTracked(t), 3, time.Now().Add(-5*time.Hour))
			}

			err := sky.RefreshElements(context.Background())
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v, want error %v", err, c.wantErr)
			}
			if fake.calls() != 1 {
				t.Fatalf("%d requests, want 1", fake.calls())
			}
			request := fake.requests[0]
			if request.Method != http.MethodGet || request.URL.String() != CelestrakStarlinkURL || request.Header.Get("User-Agent") != CelestrakUserAgent {
				t.Errorf("request %s %s UA %q", request.Method, request.URL, request.Header.Get("User-Agent"))
			}

			snapshot := sky.Snapshot(time.Now())
			if snapshot.TrackedCount != c.wantTracked || snapshot.CatalogCount != c.wantCatalog {
				t.Errorf("tracked %d of %d, want %d of %d", snapshot.TrackedCount, snapshot.CatalogCount, c.wantTracked, c.wantCatalog)
			}
			age := sky.elementsAge()
			if fresh := age >= 0 && age < time.Minute; fresh != c.wantFresh {
				t.Errorf("elements age %v, want fresh %v", age, c.wantFresh)
			}
			cached, readErr := os.ReadFile(ElementCachePath)
			if c.wantCache && (readErr != nil || string(cached) != c.body) {
				t.Errorf("cache = %q, %v; want the response body", cached, readErr)
			}
			if !c.wantCache && readErr == nil {
				t.Errorf("cache written when it should not be: %q", cached)
			}
		})
	}
}

func TestSkRefreshLoopHonoursTheCache(t *testing.T) {
	oneSatellite := `[{"OBJECT_NAME":"STARLINK-9","NORAD_CAT_ID":9,"EPOCH":"2026-10-24T05:46:12","MEAN_MOTION":15.06,"ECCENTRICITY":0.0001,"INCLINATION":53,` +
		`"RA_OF_ASC_NODE":0,"ARG_OF_PERICENTER":0,"MEAN_ANOMALY":0,"BSTAR":0,"MEAN_MOTION_DOT":0,"MEAN_MOTION_DDOT":0}]`
	cases := []struct {
		name         string
		cacheAge     *time.Duration // nil: no cache file
		wantRequests int
		wantCatalog  int
	}{
		{name: "fresh cache, no download", cacheAge: skPtr(time.Hour), wantRequests: 0, wantCatalog: 3},
		{name: "old cache, download", cacheAge: skPtr(TLERefreshInterval + time.Minute), wantRequests: 1, wantCatalog: 1},
		{name: "no cache, download", wantRequests: 1, wantCatalog: 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			skInTempDir(t)
			if c.cacheAge != nil {
				skWriteCache(t, referenceOMM, time.Now().Add(-*c.cacheAge))
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			fake := &skCelestrak{status: 200, body: oneSatellite, onCall: cancel}
			sky := NewSkyTracker(Observer{}, "")
			sky.httpClient = fake.client()
			if c.wantRequests == 0 {
				cancel() // the loop then returns from its first wait
			}

			done := make(chan struct{})
			go func() { sky.refreshLoop(ctx); close(done) }()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("refreshLoop did not return after cancel")
			}
			if fake.calls() != c.wantRequests {
				t.Errorf("%d requests to Celestrak, want %d", fake.calls(), c.wantRequests)
			}
			if got := sky.Snapshot(time.Now()).CatalogCount; got != c.wantCatalog {
				t.Errorf("catalog %d, want %d", got, c.wantCatalog)
			}
		})
	}
}

func TestSkRunStopsWithContext(t *testing.T) {
	skInTempDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{}, 1)
	fake := &skCelestrak{err: errors.New("offline"), onCall: func() { cancel(); called <- struct{}{} }}
	sky := NewSkyTracker(Observer{}, "")
	sky.httpClient = fake.client()
	stream, unsubscribe := sky.Subscribe()
	defer unsubscribe()

	done := make(chan struct{})
	go func() { sky.Run(ctx); close(done) }()
	select {
	case <-called:
	case <-time.After(5 * time.Second):
		t.Fatal("Run never asked for elements")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after cancel")
	}
	select {
	case snapshot := <-stream:
		t.Errorf("no tick should have fired yet: %+v", snapshot)
	default:
	}
}
