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

// gmRig is a GameTracker on a fake clock, with the running game and the logs it copies from set by the test.
type gmRig struct {
	*GameTracker
	clock      time.Time
	game       string
	err        error
	pingLog    *svSource[GamePingSecond]
	hops       *svSource[HopSample]
	handovers  *svSource[HandoverSample]
	logPath    string
	momentPath string
}

func gmNewRig(t *testing.T, records ...GameSession) *gmRig {
	t.Helper()
	dir := t.TempDir()
	rig := &gmRig{
		clock:      svT0,
		pingLog:    &svSource[GamePingSecond]{},
		hops:       &svSource[HopSample]{},
		handovers:  &svSource[HandoverSample]{},
		logPath:    filepath.Join(dir, "games.jsonl"),
		momentPath: filepath.Join(dir, "marks.jsonl"),
	}
	sessions, err := OpenLogFile[GameSession](rig.logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sessions.Close() })
	moments, err := OpenLogFile[GameMoment](rig.momentPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { moments.Close() })
	logs := gameLogs{sessions: sessions, moments: moments, pings: rig.pingLog, hops: rig.hops, handovers: rig.handovers}
	rig.GameTracker = NewGameTracker(func() (string, error) { return rig.game, rig.err }, logs, records)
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

func (rig *gmRig) moments(t *testing.T) []GameMoment {
	t.Helper()
	moments, err := LoadSamplesSince[GameMoment](rig.momentPath, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return moments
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

func TestMarksFindTheWorstSpikeBefore(t *testing.T) {
	quiet := svT0.Truncate(15 * time.Second).Add(5 * time.Second) // away from handovers
	rig := gmNewRig(t)
	rig.clock = quiet
	rig.play("A", 4*time.Minute)
	pings := gmPings(quiet, 4*time.Minute, 40)
	gmSlow(pings, quiet.Add(20*time.Second), 300*time.Millisecond, 120)  // double
	gmSlow(pings, quiet.Add(130*time.Second), 300*time.Millisecond, 260) // big, before the disconnect
	gmSlow(pings, quiet.Add(160*time.Second), 300*time.Millisecond, 210) // smaller, also before it
	gmLose(pings, quiet.Add(200*time.Second), 2*time.Second)             // dropout, before the lag
	rig.addPings(pings)

	rig.clock = quiet.Add(3 * time.Minute)
	if err := rig.Mark(MarkDisconnect); err != nil {
		t.Fatal(err)
	}
	rig.clock = quiet.Add(210 * time.Second)
	if err := rig.Mark(MarkLag); err != nil {
		t.Fatal(err)
	}
	rig.clock = quiet.Add(235 * time.Second)
	if err := rig.Mark(MarkLag); err != nil { // nothing in the 20 s before it
		t.Fatal(err)
	}

	session := rig.saved(t)[0]
	want := GameSpikeCounts{
		Double:   GameSpikeCount{Count: 1},
		Big:      GameSpikeCount{Count: 2, Disconnects: 1},
		Dropouts: GameSpikeCount{Count: 1, Lags: 1},
	}
	if session.Spikes != want || session.NormalMs != 40 || session.PingedS != 240 || len(session.BigSpikes) != 3 {
		t.Errorf("session %+v, want spikes %+v", session, want)
	}
	if cause := session.Disconnects[0].Cause; cause == nil || cause.DelayMs != 260 {
		t.Errorf("disconnect blamed on %+v, want the 260 ms spike", cause)
	}
	if cause := session.Lags[0].Cause; cause == nil || cause.Lost != 40 || cause.DelayMs != 2040 {
		t.Errorf("lag blamed on %+v, want the 2 s without answers", cause)
	}
	if mark := session.Lags[1]; !mark.Pinged || mark.Cause != nil {
		t.Errorf("second lag %+v, want pings but no cause", mark)
	}
}

func TestMarkDebounceAndUndo(t *testing.T) {
	rig := gmNewRig(t)
	for name, err := range map[string]error{"mark": rig.Mark(MarkLag), "undo": rig.UndoMark()} {
		if !errors.Is(err, errNoGame) {
			t.Errorf("%s without a game: %v", name, err)
		}
	}
	rig.play("A", time.Minute)
	if err := rig.UndoMark(); !errors.Is(err, errNoMark) {
		t.Errorf("undo with none marked: %v", err)
	}
	if err := rig.Mark("nap"); !errors.Is(err, errMarkKind) {
		t.Errorf("unknown kind: %v", err)
	}

	counts := func() [2]int {
		session := rig.saved(t)[0]
		return [2]int{len(session.Disconnects), len(session.Lags)}
	}
	for _, step := range []struct {
		name string
		do   func() error
		want [2]int
	}{
		{"disconnect", func() error { return rig.Mark(MarkDisconnect) }, [2]int{1, 0}},
		{"pressed twice", func() error { return rig.Mark(MarkDisconnect) }, [2]int{1, 0}},
		{"lag right after is its own mark", func() error { return rig.Mark(MarkLag) }, [2]int{1, 1}},
		{"undo takes the latest", rig.UndoMark, [2]int{1, 0}},
		{"then the one before", rig.UndoMark, [2]int{0, 0}},
	} {
		rig.clock = rig.clock.Add(time.Second)
		if err := step.do(); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if got := counts(); got != step.want {
			t.Errorf("%s: %v disconnects and lags, want %v", step.name, got, step.want)
		}
	}
}

func TestMomentsAreSavedOnceAndSurviveARestart(t *testing.T) {
	rig := gmNewRig(t)
	rig.play("A", 10*time.Minute)
	marked := rig.clock
	if err := rig.Mark(MarkDisconnect); err != nil {
		t.Fatal(err)
	}
	at := func(seconds int) time.Time { return marked.Add(time.Duration(seconds) * time.Second) }
	load := func(rig *gmRig) {
		rig.pingLog.samples = []GamePingSecond{{Timestamp: at(-1)}, {Timestamp: at(40)}}
		rig.hops.samples = []HopSample{svHop(at(-2), 40), svHop(at(29), 40), svHop(at(31), 40)}
		rig.handovers.samples = []HandoverSample{{Boundary: at(-3)}}
	}
	load(rig)

	rig.clock = at(20)
	rig.saveMoments()
	if moments := rig.moments(t); len(moments) != 0 {
		t.Fatalf("saved too early: %+v", moments)
	}

	restarted := gmNewRig(t, rig.saved(t)...)
	load(restarted)
	restarted.clock = at(3600)
	restarted.saveMoments()
	restarted.saveMoments()
	moments := restarted.moments(t)
	if len(moments) != 1 {
		t.Fatalf("%d moments, want 1", len(moments))
	}
	moment := moments[0]
	if moment.Game != "A" || moment.Kind != MarkDisconnect || !moment.Time.Equal(marked) ||
		len(moment.Pings) != 1 || len(moment.Hops) != 2 || len(moment.Handovers) != 1 {
		t.Errorf("moment %+v", moment)
	}
	if since := restarted.hops.asked()[0].Since; !since.Equal(marked.Add(-GameMomentBefore)) {
		t.Errorf("read from %v", since)
	}
	if session := restarted.saved(t)[0]; !session.Disconnects[0].Recorded {
		t.Errorf("not remembered as saved: %+v", session)
	}

	tooOld := gmNewRig(t, rig.saved(t)...)
	tooOld.clock = marked.Add(LogRetention)
	tooOld.saveMoments()
	if moments := tooOld.moments(t); len(moments) != 0 {
		t.Errorf("saved %d moments after the logs were pruned", len(moments))
	}
}

func TestGamesViewSumsUpPerGame(t *testing.T) {
	at := func(minute int) time.Time { return svT0.Add(time.Duration(minute) * time.Minute) }
	rig := gmNewRig(t,
		GameSession{
			Game: "A", Start: at(-300), End: at(-240), PingedS: 3500,
			Spikes:      GameSpikeCounts{Big: GameSpikeCount{Count: 2, Handover: 1, Disconnects: 1}},
			BigSpikes:   []GameSpike{{Start: at(-280)}, {Start: at(-251)}},
			Disconnects: []GameMark{{Time: at(-250)}},
		},
		GameSession{Game: "B", Start: at(-200), End: at(-170), PingedS: 1800, Lags: []GameMark{{Time: at(-180)}}},
		GameSession{
			Game: "A", Start: at(-100), End: at(-90), PingedS: 600,
			Spikes:      GameSpikeCounts{Double: GameSpikeCount{Count: 4, Local: 1}, Big: GameSpikeCount{Count: 1, Lags: 1}},
			BigSpikes:   []GameSpike{{Start: at(-95)}},
			Disconnects: []GameMark{{Time: at(-91)}},
			Lags:        []GameMark{{Time: at(-94)}},
		},
	)
	view := rig.View()
	want := []GameTotals{
		{
			Game: "A", Sessions: 2, PlayedS: 4200, PingedS: 4100, Disconnects: 2, Lags: 1, LastPlayed: at(-90),
			Spikes: GameSpikeCounts{Double: GameSpikeCount{Count: 4, Local: 1}, Big: GameSpikeCount{Count: 3, Handover: 1, Disconnects: 1, Lags: 1}},
		},
		{Game: "B", Sessions: 1, PlayedS: 1800, PingedS: 1800, Lags: 1, LastPlayed: at(-170)},
	}
	if !reflect.DeepEqual(view.Games, want) {
		t.Errorf("games %+v\nwant  %+v", view.Games, want)
	}
	var marks []string
	for _, mark := range view.Marks {
		marks = append(marks, mark.Game+" "+mark.Kind)
	}
	if want := []string{"A disconnect", "A lag", "B lag", "A disconnect"}; view.Current != nil || !reflect.DeepEqual(marks, want) {
		t.Errorf("marks %v, want %v and nothing running", marks, want)
	}
	if len(view.BigSpikes) != 3 || !view.BigSpikes[0].Start.Equal(at(-95)) {
		t.Errorf("big spikes %+v, want three, newest first", view.BigSpikes)
	}

	rig.play("B", time.Minute)
	if view = rig.View(); view.Current == nil || view.Games[0].Game != "B" || view.Games[0].Sessions != 2 || view.Games[0].PlayedS != 1860 {
		t.Errorf("with B running: %+v", view)
	}
}

func TestGameSessionReadsTheFirstFormat(t *testing.T) {
	const line = `{"game":"A","start":"2026-12-31T18:00:00Z","end":"2026-12-31T19:00:00Z","measured_s":3600,"connection_drops":2,"lag_spikes":5,"disconnects":[{"time":"2026-12-31T18:30:00Z","measured_s":60,"lost_s":1,"peak_rtt_ms":90}]}`
	var session GameSession
	if err := json.Unmarshal([]byte(line), &session); err != nil {
		t.Fatal(err)
	}
	if session.Game != "A" || session.PingedS != 0 || len(session.Disconnects) != 1 || session.Disconnects[0].Pinged {
		t.Errorf("read %+v", session)
	}
}

func TestGameRoutes(t *testing.T) {
	rig := gmNewRig(t)
	call := func(games *GameTracker, method, contentType, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, RouteGameMark, strings.NewReader(body))
		request.Header.Set("Content-Type", contentType)
		recorder := httptest.NewRecorder()
		newGameMarkHandler(games)(recorder, request)
		return recorder
	}
	const asJSON, lag = "application/json", `{"kind":"lag"}`

	if got := svGet(t, newGamesHandler(nil), RouteGames).Body.String(); got != `{"supported":false,"games":[],"marks":[],"big_spikes":[]}`+"\n" {
		t.Errorf("without a tracker: %s", got)
	}
	if got := call(rig.GameTracker, http.MethodPost, asJSON, lag).Code; got != http.StatusConflict {
		t.Errorf("without a game: %d", got)
	}
	rig.play("A", time.Minute)
	for name, c := range map[string]struct {
		recorder *httptest.ResponseRecorder
		want     int
	}{
		"get":          {call(rig.GameTracker, http.MethodGet, asJSON, ""), http.StatusMethodNotAllowed},
		"form post":    {call(rig.GameTracker, http.MethodPost, "text/plain", lag), http.StatusUnsupportedMediaType},
		"no tracker":   {call(nil, http.MethodPost, asJSON, lag), http.StatusConflict},
		"not json":     {call(rig.GameTracker, http.MethodPost, asJSON, "lag"), http.StatusBadRequest},
		"unknown kind": {call(rig.GameTracker, http.MethodPost, asJSON, `{"kind":"nap"}`), http.StatusBadRequest},
		"none to undo": {call(rig.GameTracker, http.MethodDelete, asJSON, ""), http.StatusConflict},
	} {
		if c.recorder.Code != c.want {
			t.Errorf("%s: %d, want %d", name, c.recorder.Code, c.want)
		}
	}

	for _, step := range []struct {
		method, body string
		disconnects  int
		lags         int
	}{
		{http.MethodPost, lag, 0, 1},
		{http.MethodPost, `{"kind":"disconnect"}`, 1, 1},
		{http.MethodDelete, "", 0, 1},
	} {
		rig.clock = rig.clock.Add(time.Second)
		recorder := call(rig.GameTracker, step.method, asJSON, step.body)
		var view gamesView
		if err := json.Unmarshal(recorder.Body.Bytes(), &view); err != nil || recorder.Code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", step.method, step.body, recorder.Code, recorder.Body)
		}
		if !view.Supported || view.Games[0].Disconnects != step.disconnects || view.Games[0].Lags != step.lags {
			t.Errorf("%s %s: %+v, want %d disconnects and %d lags", step.method, step.body, view, step.disconnects, step.lags)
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
