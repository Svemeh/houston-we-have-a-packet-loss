package main

import (
	"context"
	"errors"
	"log"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// GameSession is one stretch of playing one game. gameSessions.jsonl holds several
// records per session, each replacing the one before it.
type GameSession struct {
	Game            string           `json:"game"`
	Start           time.Time        `json:"start"`
	End             time.Time        `json:"end"`
	MeasuredS       int              `json:"measured_s"` // seconds with ping data
	ConnectionDrops int              `json:"connection_drops"`
	LagSpikes       int              `json:"lag_spikes"`
	Disconnects     []GameDisconnect `json:"disconnects,omitempty"`
}

func (session GameSession) SampleTime() time.Time { return session.Start }

// GameDisconnect is one time the player said the game server dropped them, with
// what the connection did in the GameDisconnectLookback before that.
type GameDisconnect struct {
	Time      time.Time `json:"time"`
	MeasuredS int       `json:"measured_s"`
	LostS     int       `json:"lost_s"`
	PeakRTTMs float64   `json:"peak_rtt_ms"`
}

// GameTotals sums up every session of one game.
type GameTotals struct {
	Game            string    `json:"game"`
	Sessions        int       `json:"sessions"`
	PlayedS         float64   `json:"played_s"`
	MeasuredS       int       `json:"measured_s"`
	Disconnects     int       `json:"disconnects"`
	ConnectionDrops int       `json:"connection_drops"`
	LagSpikes       int       `json:"lag_spikes"`
	LastPlayed      time.Time `json:"last_played"`
}

// gameDetector names the game running now, or "" when there is none.
type gameDetector func() (string, error)

var (
	errNoGame       = errors.New("no game is running")
	errNoDisconnect = errors.New("no disconnect to undo in this session")
)

// GameTracker turns the running game into sessions and counts what the connection did in each.
type GameTracker struct {
	detect  gameDetector // nil where detection isn't supported
	hops    SampleSource[HopSample]
	logFile *LogFile[GameSession]
	now     func() time.Time

	mutex      sync.Mutex
	hotkey     string // "" while no hotkey is registered
	current    *GameSession
	finished   []GameSession
	countedAt  time.Time
	savedAt    time.Time
	lastDetect string // last detection error
}

func NewGameTracker(detect gameDetector, hops SampleSource[HopSample], logFile *LogFile[GameSession], records []GameSession) *GameTracker {
	return &GameTracker{
		detect:   detect,
		hops:     hops,
		logFile:  logFile,
		now:      func() time.Time { return time.Now().Round(0) }, // wall clock, so sleep counts as a gap
		finished: latestGameRecords(records),
	}
}

// latestGameRecords keeps the last record of each session.
func latestGameRecords(records []GameSession) []GameSession {
	var sessions []GameSession
	for _, record := range records {
		if last := len(sessions) - 1; last >= 0 && sessions[last].Start.Equal(record.Start) {
			sessions[last] = record
			continue
		}
		sessions = append(sessions, record)
	}
	return sessions
}

// Run follows the running game until ctx ends, then saves the open session.
func (tracker *GameTracker) Run(ctx context.Context) {
	if tracker.detect == nil {
		return
	}
	runEvery(ctx, GameDetectInterval, tracker.tick)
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
	log.Printf("games: stopped %s after %s: %d disconnects, %d connection drops, %d lag spikes",
		session.Game, session.End.Sub(session.Start).Round(time.Second), len(session.Disconnects), session.ConnectionDrops, session.LagSpikes)
	tracker.finished = append(tracker.finished, session)
	tracker.current = nil
}

func (tracker *GameTracker) count() {
	samples, err := tracker.hops.Samples(context.Background(), SampleQuery{Since: tracker.current.Start})
	if err != nil {
		log.Printf("games: could not read the hop log: %v", err)
		return
	}
	tracker.current.countIncidents(samples)
	tracker.countedAt = tracker.now()
}

func (tracker *GameTracker) save() {
	if err := tracker.logFile.Append(*tracker.current); err != nil {
		log.Printf("games: log write failed: %v", err)
	}
	tracker.savedAt = tracker.now()
}

// countIncidents counts the connection drops and lag spikes in the session's samples.
// Loss on the Cloudflare path alone is left out: it isn't the connection the game uses.
func (session *GameSession) countIncidents(samples []HopSample) {
	first := sort.Search(len(samples), func(i int) bool { return !samples[i].Timestamp.Before(session.Start) })
	last := sort.Search(len(samples), func(i int) bool { return samples[i].Timestamp.After(session.End) })
	played := samples[first:max(first, last)]

	session.MeasuredS, session.ConnectionDrops, session.LagSpikes = 0, 0, 0
	for _, sample := range played {
		if _, measured := sample.Hops[HopEndTarget]; measured {
			session.MeasuredS++
		}
	}
	for _, incident := range DetectIncidents(played, nil, 0) {
		switch {
		case incident.Kind == IncidentLatency:
			session.LagSpikes++
		case incident.Kind == IncidentLoss && incident.Scope != ScopeCloudflare:
			session.ConnectionDrops++
		}
	}
}

// MarkDisconnect records that the game server dropped the player just now.
// A second press within GameDisconnectDebounce counts as the same one.
func (tracker *GameTracker) MarkDisconnect() error {
	now := tracker.now()
	samples, err := tracker.hops.Samples(context.Background(), SampleQuery{Since: now.Add(-GameDisconnectLookback)})
	if err != nil {
		log.Printf("games: could not read the hop log: %v", err)
	}

	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.current == nil {
		return errNoGame
	}
	if last := len(tracker.current.Disconnects) - 1; last >= 0 && now.Sub(tracker.current.Disconnects[last].Time) < GameDisconnectDebounce {
		return nil
	}

	disconnect := GameDisconnect{Time: now}
	for _, sample := range samples {
		result, measured := sample.Hops[HopEndTarget]
		if !measured {
			continue
		}
		disconnect.MeasuredS++
		if result.Lost {
			disconnect.LostS++
		} else {
			disconnect.PeakRTTMs = max(disconnect.PeakRTTMs, result.RTTMs)
		}
	}
	tracker.current.Disconnects = append(tracker.current.Disconnects, disconnect)
	tracker.current.End = now
	log.Printf("games: disconnect in %s marked", tracker.current.Game)
	tracker.save()
	return nil
}

// UndoDisconnect removes the running session's latest disconnect.
func (tracker *GameTracker) UndoDisconnect() error {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	if tracker.current == nil {
		return errNoGame
	}
	last := len(tracker.current.Disconnects) - 1
	if last < 0 {
		return errNoDisconnect
	}
	tracker.current.Disconnects = tracker.current.Disconnects[:last:last]
	log.Printf("games: disconnect in %s undone", tracker.current.Game)
	tracker.save()
	return nil
}

func (tracker *GameTracker) setHotkey(name string) {
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	tracker.hotkey = name
}

// loggedDisconnect is a disconnect with the game it happened in.
type loggedDisconnect struct {
	Game string `json:"game"`
	GameDisconnect
}

// gamesView is what RouteGames returns.
type gamesView struct {
	Supported   bool               `json:"supported"`
	Hotkey      string             `json:"hotkey,omitempty"`
	Current     *GameSession       `json:"current,omitempty"`
	Games       []GameTotals       `json:"games"`       // last played first
	Disconnects []loggedDisconnect `json:"disconnects"` // newest first, at most MaxGameDisconnects
}

// View sums up every session, the running one included. A nil tracker has nothing to show.
func (tracker *GameTracker) View() gamesView {
	view := gamesView{Games: []GameTotals{}, Disconnects: []loggedDisconnect{}}
	if tracker == nil {
		return view
	}
	tracker.mutex.Lock()
	defer tracker.mutex.Unlock()
	view.Supported, view.Hotkey = tracker.detect != nil, tracker.hotkey

	sessions := tracker.finished
	if tracker.current != nil {
		if tracker.now().Sub(tracker.countedAt) >= GameCountMaxAge {
			tracker.count()
		}
		current := *tracker.current
		view.Current = &current
		sessions = append(sessions[:len(sessions):len(sessions)], current)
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
		total.MeasuredS += session.MeasuredS
		total.Disconnects += len(session.Disconnects)
		total.ConnectionDrops += session.ConnectionDrops
		total.LagSpikes += session.LagSpikes
		if session.End.After(total.LastPlayed) {
			total.LastPlayed = session.End
		}
		for _, disconnect := range session.Disconnects {
			view.Disconnects = append(view.Disconnects, loggedDisconnect{Game: session.Game, GameDisconnect: disconnect})
		}
	}
	for _, total := range totals {
		view.Games = append(view.Games, *total)
	}
	sort.Slice(view.Games, func(i, j int) bool { return view.Games[i].LastPlayed.After(view.Games[j].LastPlayed) })
	sort.Slice(view.Disconnects, func(i, j int) bool { return view.Disconnects[i].Time.After(view.Disconnects[j].Time) })
	view.Disconnects = view.Disconnects[:min(len(view.Disconnects), MaxGameDisconnects)]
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
