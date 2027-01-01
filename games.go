package main

import (
	"context"
	"errors"
	"log"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// GameSession is one stretch of playing one game. gameSessions.jsonl holds several
// records per session, each replacing the one before it.
type GameSession struct {
	Game        string          `json:"game"`
	Start       time.Time       `json:"start"`
	End         time.Time       `json:"end"`
	PingedS     int             `json:"pinged_s"` // seconds with game pings
	NormalMs    float64         `json:"normal_ms,omitempty"`
	Spikes      GameSpikeCounts `json:"spikes"`
	BigSpikes   []GameSpike     `json:"big_spikes,omitempty"` // GameBigSpikeMs and up
	Disconnects []GameMark      `json:"disconnects,omitempty"`
	Lags        []GameMark      `json:"lags,omitempty"`
}

func (session GameSession) SampleTime() time.Time { return session.Start }

// GameSpikeCounts splits spikes by their longest wait for an answer.
type GameSpikeCounts struct {
	Double   GameSpikeCount `json:"double"`   // below GameBigSpikeMs
	Big      GameSpikeCount `json:"big"`      // GameBigSpikeMs up to GameDropoutMs
	Dropouts GameSpikeCount `json:"dropouts"` // GameDropoutMs and up
}

func (counts *GameSpikeCounts) bucket(delayMs int) *GameSpikeCount {
	switch {
	case delayMs >= GameDropoutMs:
		return &counts.Dropouts
	case delayMs >= GameBigSpikeMs:
		return &counts.Big
	}
	return &counts.Double
}

func (counts *GameSpikeCounts) add(other GameSpikeCounts) {
	counts.Double.add(other.Double)
	counts.Big.add(other.Big)
	counts.Dropouts.add(other.Dropouts)
}

type GameSpikeCount struct {
	Count       int `json:"count"`
	Handover    int `json:"handover"`
	Local       int `json:"local"`
	Disconnects int `json:"disconnects"` // the worst one before a disconnect
	Lags        int `json:"lags"`        // the worst one before a lag mark
}

func (count *GameSpikeCount) add(other GameSpikeCount) {
	count.Count += other.Count
	count.Handover += other.Handover
	count.Local += other.Local
	count.Disconnects += other.Disconnects
	count.Lags += other.Lags
}

// GameMark is one time the player said they got disconnected or were lagging.
type GameMark struct {
	Time     time.Time  `json:"time"`
	Pinged   bool       `json:"pinged"`             // there were game pings just before it
	Cause    *GameSpike `json:"cause,omitempty"`    // the worst spike just before it
	Recorded bool       `json:"recorded,omitempty"` // its GameMoment is saved
}

// GameMoment is everything measured around one mark (gameMarks.jsonl).
type GameMoment struct {
	Time      time.Time        `json:"time"`
	Game      string           `json:"game"`
	Kind      string           `json:"kind"`
	Pings     []GamePingSecond `json:"pings"`
	Hops      []HopSample      `json:"hops"`
	Handovers []HandoverSample `json:"handovers"`
}

func (moment GameMoment) SampleTime() time.Time { return moment.Time }

// GameTotals sums up every session of one game.
type GameTotals struct {
	Game        string          `json:"game"`
	Sessions    int             `json:"sessions"`
	PlayedS     float64         `json:"played_s"`
	PingedS     int             `json:"pinged_s"`
	Disconnects int             `json:"disconnects"`
	Lags        int             `json:"lags"`
	Spikes      GameSpikeCounts `json:"spikes"`
	LastPlayed  time.Time       `json:"last_played"`
}

// gameDetector names the game running now, or "" when there is none.
type gameDetector func() (string, error)

var (
	errNoGame   = errors.New("no game is running")
	errNoMark   = errors.New("nothing to undo in this session")
	errMarkKind = errors.New("unknown kind of mark")
)

// gameLogs is what GameTracker writes, and what it copies into a GameMoment.
type gameLogs struct {
	sessions  *LogFile[GameSession]
	moments   *LogFile[GameMoment]
	pings     SampleSource[GamePingSecond]
	hops      SampleSource[HopSample]
	handovers SampleSource[HandoverSample]
}

// GameTracker turns the running game into sessions and works out what the connection did in each.
type GameTracker struct {
	detect  gameDetector // nil where detection isn't supported
	logs    gameLogs
	now     func() time.Time
	playing atomic.Bool

	mutex      sync.Mutex
	hotkeys    map[string]string // mark kind → registered hotkey
	current    *GameSession
	pings      []gamePing     // of the current session
	local      []localTrouble // of the current session
	finished   []GameSession
	countedAt  time.Time
	savedAt    time.Time
	lastDetect string             // last detection error
	skipMoment map[time.Time]bool // marks whose moment could not be saved
}

func NewGameTracker(detect gameDetector, logs gameLogs, records []GameSession) *GameTracker {
	return &GameTracker{
		detect:     detect,
		logs:       logs,
		now:        func() time.Time { return time.Now().Round(0) }, // wall clock, so sleep counts as a gap
		hotkeys:    make(map[string]string),
		finished:   latestGameRecords(records),
		skipMoment: make(map[time.Time]bool),
	}
}

// latestGameRecords keeps the last record of each session.
func latestGameRecords(records []GameSession) []GameSession {
	var sessions []GameSession
	index := make(map[int64]int)
	for _, record := range records {
		key := record.Start.UnixNano()
		if i, seen := index[key]; seen {
			sessions[i] = record
			continue
		}
		index[key] = len(sessions)
		sessions = append(sessions, record)
	}
	return sessions
}

// Run follows the running game until ctx ends, then saves the open session.
func (tracker *GameTracker) Run(ctx context.Context) {
	if tracker.detect == nil {
		return
	}
	runEvery(ctx, GameDetectInterval, func() {
		tracker.tick()
		tracker.saveMoments()
	})
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	tracker.finish()
}

func (tracker *GameTracker) tick() {
	game, err := tracker.detect()

	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	if errorText != tracker.lastDetect {
		if errorText != "" {
			log.Printf("games: detection failed: %s", errorText)
		} else {
			log.Print("games: detecting again")
		}
		tracker.lastDetect = errorText
	}
	if err != nil {
		return
	}

	now := tracker.now()
	if tracker.current != nil {
		if game != tracker.current.Game || now.Sub(tracker.current.End) > GameMaxGap || now.Sub(tracker.current.Start) > GameMaxSession {
			tracker.finish()
		}
	}
	if game == "" {
		return
	}
	if tracker.current == nil {
		log.Printf("games: playing %s", game)
		tracker.current = &GameSession{Game: game, Start: now, End: now}
		tracker.playing.Store(true)
		tracker.countedAt, tracker.savedAt = now, now
		return
	}
	tracker.current.End = now
	if now.Sub(tracker.savedAt) >= GameSaveInterval {
		tracker.count()
		tracker.save()
	}
}

// finish, count and save expect the caller to hold the mutex.
func (tracker *GameTracker) finish() {
	if tracker.current == nil {
		return
	}
	tracker.count()
	tracker.save()
	session := *tracker.current
	log.Printf("games: stopped %s after %s: %d disconnects, %d lags, %d spikes of %d+ ms, %d dropouts",
		session.Game, session.End.Sub(session.Start).Round(time.Second), len(session.Disconnects), len(session.Lags),
		session.Spikes.Big.Count, GameBigSpikeMs, session.Spikes.Dropouts.Count)
	tracker.finished = append(tracker.finished, session)
	tracker.current, tracker.pings, tracker.local = nil, nil, nil
	tracker.playing.Store(false)
}

func (tracker *GameTracker) count() {
	tracker.current.analyse(tracker.pings, tracker.local)
	tracker.countedAt = tracker.now()
}

func (tracker *GameTracker) save() {
	tracker.saveSession(*tracker.current)
	tracker.savedAt = tracker.now()
}

func (tracker *GameTracker) saveSession(session GameSession) {
	if err := tracker.logs.sessions.Append(session); err != nil {
		log.Printf("games: log write failed: %v", err)
	}
}

// addPings takes the next batch from GamePinger.
func (tracker *GameTracker) addPings(pings []gamePing) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.current != nil {
		tracker.pings = append(tracker.pings, pings...)
	}
}

// watchLocal notes trouble on the local network while a game runs.
func (tracker *GameTracker) watchLocal(ctx context.Context, hops *Hub[HopSample]) {
	rounds, _, unsubscribe := hops.Subscribe()
	defer unsubscribe()
	for {
		select {
		case <-ctx.Done():
			return
		case round := <-rounds:
			if trouble, found := localTroubleIn(round); found {
				tracker.addLocalTrouble(trouble)
			}
		}
	}
}

func (tracker *GameTracker) addLocalTrouble(trouble localTrouble) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.current != nil {
		tracker.local = append(tracker.local, trouble)
	}
}

// analyse works out the session's spikes from its pings, and which of them came before a mark.
func (session *GameSession) analyse(pings []gamePing, local []localTrouble) {
	session.PingedS = int(time.Duration(len(pings)) * GamePingInterval / time.Second)
	session.NormalMs = math.Round(normalPing(pings)*10) / 10
	session.Spikes, session.BigSpikes = GameSpikeCounts{}, nil
	spikes := detectGameSpikes(pings, session.NormalMs, local)

	for _, spike := range spikes {
		count := session.Spikes.bucket(spike.DelayMs)
		count.Count++
		if spike.Handover {
			count.Handover++
		}
		if spike.Local {
			count.Local++
		}
		if spike.DelayMs >= GameBigSpikeMs && len(session.BigSpikes) < MaxBigSpikes {
			session.BigSpikes = append(session.BigSpikes, spike)
		}
	}
	for index := range explainMarks(session.Disconnects, spikes, pings, GameDisconnectLookback) {
		session.Spikes.bucket(spikes[index].DelayMs).Disconnects++
	}
	for index := range explainMarks(session.Lags, spikes, pings, GameLagLookback) {
		session.Spikes.bucket(spikes[index].DelayMs).Lags++
	}
}

// explainMarks gives each mark the worst spike in the lookback before it, and returns the spikes it used.
func explainMarks(marks []GameMark, spikes []GameSpike, pings []gamePing, lookback time.Duration) map[int]bool {
	used := make(map[int]bool)
	for i := range marks {
		at := marks[i].Time
		next := sort.Search(len(pings), func(p int) bool { return pings[p].sent.After(at) })
		marks[i].Pinged = next > 0 && at.Sub(pings[next-1].sent) < lookback
		marks[i].Cause = nil
		if worst := worstSpike(spikes, at, lookback); worst >= 0 {
			cause := spikes[worst]
			marks[i].Cause = &cause
			used[worst] = true
		}
	}
	return used
}

func (session *GameSession) marks(kind string) *[]GameMark {
	switch kind {
	case MarkDisconnect:
		return &session.Disconnects
	case MarkLag:
		return &session.Lags
	}
	return nil
}

// Mark records that the player got disconnected or is lagging right now.
// A second mark of the same kind within GameMarkDebounce counts as the same one.
func (tracker *GameTracker) Mark(kind string) error {
	now := tracker.now()
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.current == nil {
		return errNoGame
	}
	marks := tracker.current.marks(kind)
	if marks == nil {
		return errMarkKind
	}
	if last := len(*marks) - 1; last >= 0 && now.Sub((*marks)[last].Time) < GameMarkDebounce {
		return nil
	}
	*marks = append(*marks, GameMark{Time: now})
	tracker.current.End = now
	log.Printf("games: %s in %s marked", kind, tracker.current.Game)
	tracker.count()
	tracker.save()
	return nil
}

// UndoMark removes the running session's latest mark.
func (tracker *GameTracker) UndoMark() error {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.current == nil {
		return errNoGame
	}
	kind, latest := "", time.Time{}
	for _, candidate := range []string{MarkDisconnect, MarkLag} {
		marks := *tracker.current.marks(candidate)
		if last := len(marks) - 1; last >= 0 && marks[last].Time.After(latest) {
			kind, latest = candidate, marks[last].Time
		}
	}
	if kind == "" {
		return errNoMark
	}
	marks := tracker.current.marks(kind)
	*marks = (*marks)[:len(*marks)-1]
	log.Printf("games: %s in %s undone", kind, tracker.current.Game)
	tracker.count()
	tracker.save()
	return nil
}

// saveMoments copies what was measured around each mark to its own log, once GameMomentAfter has passed.
// Marks left over from before a restart are picked up too, as long as the other logs still go back that far.
func (tracker *GameTracker) saveMoments() {
	type dueMark struct {
		game, kind string
		time       time.Time
	}
	var due []dueMark
	tracker.eachMark(func(session *GameSession, kind string, mark *GameMark) bool {
		age := tracker.now().Sub(mark.Time)
		if !mark.Recorded && !tracker.skipMoment[mark.Time] && age >= GameMomentAfter && age < LogRetention-GameMomentBefore {
			due = append(due, dueMark{session.Game, kind, mark.Time})
		}
		return false
	})

	for _, mark := range due {
		if err := tracker.saveMoment(mark.game, mark.kind, mark.time); err != nil {
			log.Printf("games: could not save the pings around the %s at %s: %v", mark.kind, mark.time.Format(time.TimeOnly), err)
			tracker.skipMoment[mark.time] = true
			continue
		}
		tracker.eachMark(func(session *GameSession, kind string, saved *GameMark) bool {
			if kind != mark.kind || !saved.Time.Equal(mark.time) {
				return false
			}
			saved.Recorded = true
			tracker.saveSession(*session)
			return true
		})
	}
}

// eachMark calls visit for every mark with the mutex held, until visit returns true.
func (tracker *GameTracker) eachMark(visit func(session *GameSession, kind string, mark *GameMark) bool) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	visitSession := func(session *GameSession) bool {
		for _, kind := range []string{MarkDisconnect, MarkLag} {
			marks := *session.marks(kind)
			for i := range marks {
				if visit(session, kind, &marks[i]) {
					return true
				}
			}
		}
		return false
	}
	if tracker.current != nil && visitSession(tracker.current) {
		return
	}
	for i := range tracker.finished {
		if visitSession(&tracker.finished[i]) {
			return
		}
	}
}

func (tracker *GameTracker) saveMoment(game, kind string, at time.Time) error {
	moment := GameMoment{Time: at, Game: game, Kind: kind}
	var err error
	if moment.Pings, err = samplesAround(tracker.logs.pings, at); err != nil {
		return err
	}
	if moment.Hops, err = samplesAround(tracker.logs.hops, at); err != nil {
		return err
	}
	if moment.Handovers, err = samplesAround(tracker.logs.handovers, at); err != nil {
		return err
	}
	return tracker.logs.moments.Append(moment)
}

func samplesAround[T Timestamped](source SampleSource[T], at time.Time) ([]T, error) {
	samples, err := source.Samples(context.Background(), SampleQuery{Since: at.Add(-GameMomentBefore)})
	if err != nil {
		return nil, err
	}
	end := sort.Search(len(samples), func(i int) bool { return samples[i].SampleTime().After(at.Add(GameMomentAfter)) })
	return samples[:end], nil
}

// listedMark and listedSpike say which game they happened in.
type listedMark struct {
	Game string `json:"game"`
	Kind string `json:"kind"`
	GameMark
}

type listedSpike struct {
	Game string `json:"game"`
	GameSpike
}

// gamesView is what RouteGames returns. The lists are newest first, at most MaxGameListed long.
type gamesView struct {
	Supported bool              `json:"supported"`
	Hotkeys   map[string]string `json:"hotkeys,omitempty"`
	Current   *GameSession      `json:"current,omitempty"`
	Games     []GameTotals      `json:"games"` // last played first
	Marks     []listedMark      `json:"marks"`
	BigSpikes []listedSpike     `json:"big_spikes"`
}

// View sums up every session, the running one included. A nil tracker has nothing to show.
func (tracker *GameTracker) View() gamesView {
	view := gamesView{Games: []GameTotals{}, Marks: []listedMark{}, BigSpikes: []listedSpike{}}
	if tracker == nil {
		return view
	}
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	view.Supported, view.Hotkeys = tracker.detect != nil, maps.Clone(tracker.hotkeys)

	sessions := tracker.finished
	if tracker.current != nil {
		if tracker.now().Sub(tracker.countedAt) >= GameCountMaxAge {
			tracker.count()
		}
		sessions = append(sessions[:len(sessions):len(sessions)], *tracker.current)
		current := *tracker.current
		current.BigSpikes = nil
		current.Disconnects, current.Lags = slices.Clone(current.Disconnects), slices.Clone(current.Lags)
		view.Current = &current
	}

	totals := make(map[string]*GameTotals)
	for _, session := range sessions {
		total := totals[session.Game]
		if total == nil {
			total = &GameTotals{Game: session.Game}
			totals[session.Game] = total
		}
		total.Sessions++
		total.PlayedS += session.End.Sub(session.Start).Seconds()
		total.PingedS += session.PingedS
		total.Disconnects += len(session.Disconnects)
		total.Lags += len(session.Lags)
		total.Spikes.add(session.Spikes)
		if session.End.After(total.LastPlayed) {
			total.LastPlayed = session.End
		}
		for _, kind := range []string{MarkDisconnect, MarkLag} {
			for _, mark := range *session.marks(kind) {
				view.Marks = append(view.Marks, listedMark{Game: session.Game, Kind: kind, GameMark: mark})
			}
		}
		for _, spike := range session.BigSpikes {
			view.BigSpikes = append(view.BigSpikes, listedSpike{Game: session.Game, GameSpike: spike})
		}
	}
	for _, total := range totals {
		view.Games = append(view.Games, *total)
	}
	slices.SortFunc(view.Games, func(a, b GameTotals) int { return b.LastPlayed.Compare(a.LastPlayed) })
	slices.SortFunc(view.Marks, func(a, b listedMark) int { return b.Time.Compare(a.Time) })
	slices.SortFunc(view.BigSpikes, func(a, b listedSpike) int { return b.Start.Compare(a.Start) })
	view.Marks = view.Marks[:min(len(view.Marks), MaxGameListed)]
	view.BigSpikes = view.BigSpikes[:min(len(view.BigSpikes), MaxGameListed)]
	return view
}

// gameByProcess finds the first running program listed in games (program name → game), ignoring case.
func gameByProcess(running []string, games map[string]string) string {
	for _, program := range running {
		for known, game := range games {
			if strings.EqualFold(program, known) {
				return game
			}
		}
	}
	return ""
}

var (
	steamNamePattern = regexp.MustCompile(`(?m)^\s*"name"\s+"((?:[^"\\]|\\.)*)"`)
	steamPathPattern = regexp.MustCompile(`(?m)^\s*"path"\s+"((?:[^"\\]|\\.)*)"`)
	steamUnescaper   = strings.NewReplacer(`\\`, `\`, `\"`, `"`)
)

// steamAppName reads a game's name out of its appmanifest_<id>.acf.
func steamAppName(manifest string) string {
	match := steamNamePattern.FindStringSubmatch(manifest)
	if match == nil {
		return ""
	}
	return steamUnescaper.Replace(match[1])
}

// steamLibraryPaths reads the library folders out of Steam's libraryfolders.vdf.
func steamLibraryPaths(libraryFolders string) []string {
	var paths []string
	for _, match := range steamPathPattern.FindAllStringSubmatch(libraryFolders, -1) {
		paths = append(paths, steamUnescaper.Replace(match[1]))
	}
	return paths
}
