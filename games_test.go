package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// gmRig is a GameTracker on a fake clock, with the running game and the hop log set by the test.
type gmRig struct {
	*GameTracker
	clock   time.Time
	game    string
	err     error
	hops    *svSource[HopSample]
	logPath string
}

func gmNewRig(t *testing.T, records ...GameSession) *gmRig {
	t.Helper()
	rig := &gmRig{clock: svT0, hops: &svSource[HopSample]{}, logPath: filepath.Join(t.TempDir(), "games.jsonl")}
	logFile, err := OpenLogFile[GameSession](rig.logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { logFile.Close() })
	rig.GameTracker = NewGameTracker(func() (string, error) { return rig.game, rig.err }, rig.hops, logFile, records)
	rig.now = func() time.Time { return rig.clock }
	return rig
}

// play runs the tracker for a while with game running; the first tick is at the current time.
func (rig *gmRig) play(game string, length time.Duration) {
	rig.game = game
	for end := rig.clock.Add(length); ; rig.clock = rig.clock.Add(GameDetectInterval) {
		rig.tick()
		if !rig.clock.Before(end) {
			return
		}
	}
}

func (rig *gmRig) saved(t *testing.T) []GameSession {
	t.Helper()
	records, err := LoadSamplesSince[GameSession](rig.logPath, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return latestGameRecords(records)
}

// gmHops is one good round a second from svT0, with some seconds replaced.
func gmHops(seconds int, replaced map[int]HopSample) []HopSample {
	samples := make([]HopSample, seconds)
	for second := range samples {
		samples[second] = svHop(svT0.Add(time.Duration(second)*time.Second), 40)
		if sample, ok := replaced[second]; ok {
			sample.Timestamp = samples[second].Timestamp
			samples[second] = sample
		}
	}
	return samples
}

func TestGameSessionCountsOnlyItsOwnTimeAndConnection(t *testing.T) {
	lostEverywhere := svHop(svT0, 40, HopEndTarget, HopControlTarget)
	rig := gmNewRig(t)
	rig.hops.samples = gmHops(200, map[int]HopSample{
		5:   lostEverywhere,                // before the game
		30:  lostEverywhere,                // one drop of two seconds
		31:  lostEverywhere,                //
		60:  svHop(svT0, 40, HopEndTarget), // Cloudflare's path only
		80:  svHop(svT0, 300),              // spike
		100: svHop(svT0, 250),              // spike
		190: lostEverywhere,                // after the game
	})

	rig.play("", 15*time.Second)
	rig.clock = svT0.Add(20 * time.Second)
	rig.play("Monster Hunter Wilds", 100*time.Second)
	rig.clock = rig.clock.Add(GameDetectInterval)
	rig.play("", 0)

	want := []GameSession{{
		Game: "Monster Hunter Wilds", Start: svT0.Add(20 * time.Second), End: svT0.Add(120 * time.Second),
		MeasuredS: 101, ConnectionDrops: 1, LagSpikes: 2,
	}}
	if got := rig.saved(t); !reflect.DeepEqual(got, want) {
		t.Errorf("saved %+v\nwant  %+v", got, want)
	}
}

func TestGameSessionsSplit(t *testing.T) {
	cases := []struct {
		name string
		run  func(*gmRig)
		want []string
	}{
		{"on another game", func(rig *gmRig) {
			rig.play("A", time.Minute)
			rig.play("B", time.Minute)
		}, []string{"A 1m0s", "B 1m0s"}},
		{"after the PC slept", func(rig *gmRig) {
			rig.play("A", time.Minute)
			rig.clock = rig.clock.Add(8 * time.Hour)
			rig.play("A", time.Minute)
		}, []string{"A 1m0s", "A 1m0s"}},
		{"not on a failed detection", func(rig *gmRig) {
			rig.play("A", 30*time.Second)
			rig.err = errors.New("no process list")
			rig.play("", 10*time.Second)
			rig.err = nil
			rig.play("A", 20*time.Second)
		}, []string{"A 1m0s"}},
		{"past the longest session", func(rig *gmRig) {
			rig.play("A", GameMaxSession+GameDetectInterval)
			rig.play("A", time.Minute)
		}, []string{"A 24h0m0s", "A 1m0s"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rig := gmNewRig(t)
			c.run(rig)
			rig.finish()
			var got []string
			for _, session := range rig.saved(t) {
				got = append(got, session.Game+" "+session.End.Sub(session.Start).String())
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("sessions %v, want %v", got, c.want)
			}
		})
	}
}

func TestGameSessionSurvivesACrash(t *testing.T) {
	rig := gmNewRig(t)
	rig.play("A", GameSaveInterval+time.Minute)
	saved := rig.saved(t)
	if len(saved) != 1 || saved[0].End.Sub(saved[0].Start) != GameSaveInterval {
		t.Fatalf("saved %+v, want one session of %v", saved, GameSaveInterval)
	}

	restarted := gmNewRig(t, saved...)
	restarted.clock = rig.clock.Add(time.Minute)
	restarted.play("A", time.Minute)
	if view := restarted.View(); len(view.Games) != 1 || view.Games[0].Sessions != 2 || view.Games[0].PlayedS != (GameSaveInterval+time.Minute).Seconds() {
		t.Errorf("after a restart: %+v", view.Games)
	}
}

func TestMarkAndUndoDisconnect(t *testing.T) {
	rig := gmNewRig(t)
	if err := rig.MarkDisconnect(); !errors.Is(err, errNoGame) {
		t.Errorf("mark without a game: %v", err)
	}
	if err := rig.UndoDisconnect(); !errors.Is(err, errNoGame) {
		t.Errorf("undo without a game: %v", err)
	}

	rig.play("A", 2*time.Minute)
	if err := rig.UndoDisconnect(); !errors.Is(err, errNoDisconnect) {
		t.Errorf("undo with none marked: %v", err)
	}
	rig.hops.samples = []HopSample{
		svHop(rig.clock.Add(-20*time.Second), 40),
		svHop(rig.clock.Add(-19*time.Second), 0, HopEndTarget),
		svHop(rig.clock.Add(-18*time.Second), 280),
	}
	for range 2 { // the second press is within the debounce
		if err := rig.MarkDisconnect(); err != nil {
			t.Fatal(err)
		}
		rig.clock = rig.clock.Add(GameDisconnectDebounce / 2)
	}
	want := []GameDisconnect{{Time: svT0.Add(2 * time.Minute), MeasuredS: 3, LostS: 1, PeakRTTMs: 280}}
	if saved := rig.saved(t); len(saved) != 1 || !reflect.DeepEqual(saved[0].Disconnects, want) {
		t.Fatalf("saved at once: %+v, want disconnects %+v", saved, want)
	}
	if since := rig.hops.queries[len(rig.hops.queries)-1].Since; !since.Equal(svT0.Add(2*time.Minute + GameDisconnectDebounce/2 - GameDisconnectLookback)) {
		t.Errorf("looked back to %v", since)
	}

	if err := rig.UndoDisconnect(); err != nil {
		t.Fatal(err)
	}
	if saved := rig.saved(t); len(saved) != 1 || len(saved[0].Disconnects) != 0 {
		t.Errorf("after undo: %+v", saved)
	}
}

func TestGamesViewSumsUpPerGame(t *testing.T) {
	at := func(minute int) time.Time { return svT0.Add(time.Duration(minute) * time.Minute) }
	rig := gmNewRig(t,
		GameSession{Game: "A", Start: at(-300), End: at(-240), MeasuredS: 3500, ConnectionDrops: 2, LagSpikes: 9, Disconnects: []GameDisconnect{{Time: at(-250)}}},
		GameSession{Game: "B", Start: at(-200), End: at(-170), MeasuredS: 1800, LagSpikes: 1},
		GameSession{Game: "A", Start: at(-100), End: at(-90), MeasuredS: 600, ConnectionDrops: 1, Disconnects: []GameDisconnect{{Time: at(-95)}, {Time: at(-91)}}},
	)
	view := rig.View()
	want := []GameTotals{
		{Game: "A", Sessions: 2, PlayedS: 4200, MeasuredS: 4100, Disconnects: 3, ConnectionDrops: 3, LagSpikes: 9, LastPlayed: at(-90)},
		{Game: "B", Sessions: 1, PlayedS: 1800, MeasuredS: 1800, LagSpikes: 1, LastPlayed: at(-170)},
	}
	if !reflect.DeepEqual(view.Games, want) {
		t.Errorf("games %+v\nwant  %+v", view.Games, want)
	}
	if view.Current != nil || len(view.Disconnects) != 3 || !view.Disconnects[0].Time.Equal(at(-91)) {
		t.Errorf("view %+v, want three disconnects, newest first, and nothing running", view)
	}

	rig.play("B", time.Minute)
	if view = rig.View(); view.Current == nil || view.Games[0].Game != "B" || view.Games[0].Sessions != 2 || view.Games[0].PlayedS != 1860 {
		t.Errorf("with B running: %+v", view)
	}
}

func TestGameRoutes(t *testing.T) {
	rig := gmNewRig(t)
	call := func(games *GameTracker, method, contentType string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, RouteGameDisconnect, strings.NewReader("{}"))
		request.Header.Set("Content-Type", contentType)
		recorder := httptest.NewRecorder()
		newGameDisconnectHandler(games)(recorder, request)
		return recorder
	}
	const asJSON = "application/json"

	if got := svGet(t, newGamesHandler(nil), RouteGames).Body.String(); got != `{"supported":false,"games":[],"disconnects":[]}`+"\n" {
		t.Errorf("without a tracker: %s", got)
	}
	for name, c := range map[string]struct {
		recorder *httptest.ResponseRecorder
		want     int
	}{
		"get":        {call(rig.GameTracker, http.MethodGet, asJSON), http.StatusMethodNotAllowed},
		"form post":  {call(rig.GameTracker, http.MethodPost, "text/plain"), http.StatusUnsupportedMediaType},
		"no tracker": {call(nil, http.MethodPost, asJSON), http.StatusConflict},
		"no game":    {call(rig.GameTracker, http.MethodPost, asJSON), http.StatusConflict},
	} {
		if c.recorder.Code != c.want {
			t.Errorf("%s: %d, want %d", name, c.recorder.Code, c.want)
		}
	}

	rig.play("A", time.Minute)
	for _, step := range []struct {
		method string
		want   int
	}{{http.MethodPost, 1}, {http.MethodDelete, 0}} {
		recorder := call(rig.GameTracker, step.method, asJSON)
		var view gamesView
		if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", step.method, recorder.Code, recorder.Body)
		}
		if !view.Supported || len(view.Disconnects) != step.want || view.Games[0].Disconnects != step.want {
			t.Errorf("%s: %+v, want %d disconnects", step.method, view, step.want)
		}
	}
}

func TestGameTrackerRunSavesTheOpenSessionOnShutdown(t *testing.T) {
	rig := gmNewRig(t)
	rig.game = "A"
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); rig.Run(ctx) }()
	prEventually(t, "the session to start", func() bool { return rig.View().Current != nil })
	cancel()
	<-done
	if saved := rig.saved(t); len(saved) != 1 || saved[0].Game != "A" {
		t.Errorf("saved %+v, want the open session", saved)
	}
}

func TestGameByProcess(t *testing.T) {
	games := map[string]string{"League of Legends.exe": "League of Legends"}
	for _, c := range []struct {
		running []string
		want    string
	}{
		{[]string{"explorer.exe", "LEAGUE OF LEGENDS.EXE"}, "League of Legends"},
		{[]string{"LeagueClient.exe", "LeagueClientUx.exe"}, ""}, // the client alone isn't a match
		{nil, ""},
	} {
		if got := gameByProcess(c.running, games); got != c.want {
			t.Errorf("%v: %q, want %q", c.running, got, c.want)
		}
	}
}

func TestSteamFiles(t *testing.T) {
	manifest := "\"AppState\"\r\n{\r\n\t\"appid\"\t\t\"2246340\"\r\n\t\"LauncherPath\"\t\t\"C:\\\\Steam\\\\steam.exe\"\r\n\t\"name\"\t\t\"Monster Hunter Wilds \\\"Demo\\\"\"\r\n\t\"installdir\"\t\t\"MonsterHunterWilds\"\r\n}\r\n"
	if got := steamAppName(manifest); got != `Monster Hunter Wilds "Demo"` {
		t.Errorf("name %q", got)
	}
	if got := steamAppName(`"AppState" {}`); got != "" {
		t.Errorf("name without one: %q", got)
	}
	libraries := "\"libraryfolders\"\n{\n\t\"0\"\n\t{\n\t\t\"path\"\t\t\"C:\\\\Program Files (x86)\\\\Steam\"\n\t\t\"label\"\t\t\"\"\n\t}\n\t\"1\"\n\t{\n\t\t\"path\"\t\t\"D:\\\\SteamLibrary\"\n\t}\n}\n"
	if got, want := steamLibraryPaths(libraries), []string{`C:\Program Files (x86)\Steam`, `D:\SteamLibrary`}; !reflect.DeepEqual(got, want) {
		t.Errorf("libraries %q, want %q", got, want)
	}
}
