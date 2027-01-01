package main

import "time"

const (
	AppName = "Houston, We Have a Packet Loss"

	DefaultDishAddress    = "192.168.100.1:9200"
	DefaultRequestTimeout = 5 * time.Second

	// HistoryRequestTimeout caps the per-second GetHistory call, so a slow one
	// costs that second's power reading instead of delaying the next poll.
	HistoryRequestTimeout = 800 * time.Millisecond

	// Polling: how often we ask the dish for a fresh status snapshot.
	DefaultPollInterval = 1 * time.Second

	// History: how much recent data the web UI keeps so a freshly opened browser
	// tab can backfill its chart instead of starting empty.
	BackfillWindow = 45 * time.Minute

	// Web UI: the dashboard
	DefaultWebAddress = ":2101"
	RouteIndex        = "/"
	RouteSky          = "/sky"
	RouteDiagnostics  = "/diagnostics"
	RouteEvents       = "/events"
	RouteLog          = "/log"
	RouteHistory      = "/history"

	RangeAll         = "all"
	MaxHistoryRange  = 24 * time.Hour
	MaxHistoryPoints = 2000

	DataDir = "data"

	// Persistence: relative path to raw telemetry log
	// single JSON-Lines file (one sample per line).
	// ~250 bytes per sample, 3600 samples per hour = 900KB/hour
	// Kept as one file so it's grep-, tail-, and cat-friendly.
	DefaultLogFilePath = DataDir + "/dishToPop.jsonl"

	// LogRetention: samples older than this are pruned from the log.
	// The log files grows at roughly ~900KB/hour.
	// so a rough estimate of max file size is: 900KB * LogRetention + LogPruneInterval
	LogRetention = 72 * time.Hour

	// LogPruneInterval: how often the pruner runs.
	LogPruneInterval = 1 * time.Hour

	// Link-health heuristic: thresholds for degraded/lost signal.
	// Used to approximate connection health from packet-drop rate
	//
	// Values are decimals representing percentage loss
	// 1 = 100%, 0.25 = 25%
	DropRateNoSignalThreshold = 1.0  // fully dropping -> no usable signal
	DropRateDegradedThreshold = 0.02 // more than 2% drop -> degraded but still up

	// Simplified link states produced by the heuristic above.
	LinkStateOnline     = "ONLINE"
	LinkStateDegraded   = "DEGRADED"
	LinkStateObstructed = "OBSTRUCTED"
	LinkStateNoSignal   = "NO SIGNAL"
	LinkStateOffline    = "OFFLINE"

	// Sky: satellite tracking.
	// CelestrakStarlinkURL: SpaceX's own orbit predictions, fresher than the GP set.
	CelestrakStarlinkURL    = "https://celestrak.org/NORAD/elements/supplemental/sup-gp.php?FILE=starlink&FORMAT=json"
	TLERefreshInterval      = 2 * time.Hour // Celestrak publishes about every 2 h; manoeuvring satellites drift off older elements
	TLERefreshRetryInterval = 5 * time.Minute
	TLEFetchTimeout         = 5 * time.Minute
	TLEStaleAfter           = 3 * 24 * time.Hour
	SkyTickInterval         = 1 * time.Second
	skySubscriberQueueDepth = 4

	// Geometry at the Starlink operational altitude (~550 km).
	HorizonAngularRadiusDeg  = 23.0 // arccos(Re/(Re+h)) — how far a sub-satellite point can be and still be visible
	ServiceFloorElevationDeg = 25.0 // lowest elevation the dish serves from (measured 25.5° over ~8,500 slots, Gen 3 Standard)

	// Service floor learned from matched serving slots (-track-satellite); ServiceFloorElevationDeg until there are enough.
	ServingFloorMinSlots   = 1000  // about 4 h of tracking
	ServingFloorPercentile = 0.001 // floor is this low percentile, so a few bad matches can't drag it down

	PingInterval = 1 * time.Second
	PingTimeout  = 800 * time.Millisecond

	// /pingevents and /pinghistory serve HopEndTarget's echoes from the hop pinger.
	RoutePingEvents  = "/pingevents"
	RoutePingHistory = "/pinghistory"

	RouteSkyEvents      = "/skyevents"
	RouteLocation       = "/location"
	RouteServing        = "/serving"
	RouteServingHistory = "/servinghistory"

	RouteObstructionMap = "/obstructionmap"
	RouteConstellation  = "/constellation"

	// Settings made from the dashboard, such as the location.
	DefaultSettingsPath = DataDir + "/settings.json"

	ElementCachePath   = DataDir + "/starlink.json"
	CelestrakUserAgent = "houston-packet-loss/0.1"

	RouteHopsEvents  = "/hopsevents"
	RouteHopsLog     = "/hopslog"
	RouteHopsHistory = "/hopshistory"
	RouteRollup      = "/rollup"

	MaxRollupRange  = 365 * 24 * time.Hour
	MaxRollupPoints = 2000

	RouteIncidents = "/incidents"

	IncidentBurstGapSeconds = 2   // answered seconds tolerated inside one burst
	IncidentSpikeFactor     = 3.0 // multiple of the window's own median RTT
	IncidentSpikeFloorMs    = 100 // below this, a spike isn't worth reporting
	MaxIncidents            = 500

	DefaultHopsLogPath = DataDir + "/hops.jsonl"

	// Hourly rollup: one line per hour summarising hops.jsonl
	DefaultRollupLogPath = DataDir + "/hopsHourly.jsonl"
	RollupInterval       = 10 * time.Minute

	// HandoverSlotSeconds: Starlink switches satellites on a 15s boundary. The rollup
	// buckets loss by position in the slot to separate handover loss from the rest.
	HandoverSlotSeconds = 15

	// Dish outages: the dish's own outage list from get_history.
	DefaultOutageLogPath = DataDir + "/dishOutages.jsonl"
	OutagePollInterval   = 60 * time.Second

	// HistoryReuseAge: the outage poller reuses the per-second poll's history
	// if it is at most this old, and fetches its own otherwise.
	HistoryReuseAge = 5 * time.Second

	// Handover burst around every handover: unix_seconds % 15 == 12 (:12/:27/:42/:57 UTC).
	HandoverBoundaryOffset   = 12
	PairStagger              = 250 * time.Millisecond
	HandoverBurstTarget      = HopEndTarget
	HandoverBurstStep        = 20 * time.Millisecond // a handover loses only 1–2 echoes at ~12 ms spacing
	HandoverBurstBefore      = 600 * time.Millisecond
	HandoverBurstAfter       = 900 * time.Millisecond
	HandoverBurstMaxLateWake = 50 * time.Millisecond
	DefaultHandoverLogPath   = DataDir + "/handovers.jsonl"
	RouteHandovers           = "/handovers"
	MaxHandoverRange         = 24 * time.Hour
	MaxHandoverPoints        = 480

	// Serving satellite (-track-satellite): clear the obstruction map each slot, match the traced arc to a track.
	DefaultTrackSatellite           = true
	ServingClearDelay               = 300 * time.Millisecond // after the slot boundary
	ServingReadInterval             = 1 * time.Second
	ServingReadsPerSlot             = 14
	ServingMinPixels                = 5
	ServingMaxFitDeg                = 2.5 // median arc-to-track angle, about 2 map pixels
	ServingMinMarginDeg             = 2.0 // the runner-up must fit at least this much worse
	ServingMinTimeOffsetS           = -3  // SpaceX elements put satellites within ±1 s; a wider search lets satellites from the same launch train compete
	ServingMaxTimeOffsetS           = 3
	ServingCandidateMinElevationDeg = 5.0
	ServingMaxElementAge            = 24 * time.Hour
	DefaultServingLogPath           = DataDir + "/serving.jsonl"

	// Own obstruction map (-track-satellite): every slot's traced cells merged, since the dish's own map is cleared each slot.
	DefaultObstructionMapPath  = DataDir + "/obstructionMap.json"
	ObstructedSNRBelow         = 0.75            // a cell below this SNR counts as blocked (dish: 1 clear, 0 blocked, -1 unknown); the Starlink app marks ≤ 0.7 red
	ObstructionCellMaxCount    = 20              // per-cell slot count is halved past this, so recent slots outweigh old ones
	ObstructionMapMinCoverage  = 0.6             // share of the sky above the service floor traced before an obstruction % is shown
	ObstructionLiveMaxAge      = 3 * time.Second // "obstructed now" from the arc being traced is trusted this long
	ObstructionMapSaveInterval = 5 * time.Minute

	// Game sessions: what the connection did while each game ran. Never pruned (a few KB per hour played).
	DefaultGameLogPath = DataDir + "/gameSessions.jsonl"
	RouteGames         = "/games"
	RouteGameMark      = "/games/mark"
	GameDetectInterval = 5 * time.Second
	GameSaveInterval   = 5 * time.Minute  // a crash loses at most this much of a session
	GameCountMaxAge    = 10 * time.Second // the dashboard's counts for the running game are at most this old
	GameMaxGap         = 1 * time.Minute  // a longer pause between checks (the PC slept) starts a new session
	GameMaxSession     = 24 * time.Hour   // a longer session is split

	// Pings sent only while a game runs. Never pruned (~1 MB per hour played).
	DefaultGamePingLogPath = DataDir + "/gamePings.jsonl"
	GamePingInterval       = 50 * time.Millisecond
	GamePingTimeout        = 1 * time.Second
	GamePingBatch          = 20 // pings per log line

	// Ping spikes in a game: answers that take GameSpikeFactor times the session's normal ping, or don't come.
	GameSpikeFactor    = 2.0
	GameSpikeFloorMs   = 50.0                   // never call less than this a spike
	GameSpikeMinPings  = 2                      // slow or lost in a row (100 ms), so one stray ping isn't a spike
	GameSpikeMerge     = 500 * time.Millisecond // spikes closer together than this are one
	GameBigSpikeMs     = 200
	GameDropoutMs      = 1000
	GameHandoverMargin = 500 * time.Millisecond // a spike starting this close to a handover counts as one; 1 in 15 does by chance
	GameLocalSlowMs    = 25.0                   // router or dish pings above this are trouble on the local network
	MaxBigSpikes       = 1000                   // kept per session

	// Marks: the player says "I got disconnected" or "I'm lagging".
	MarkDisconnect         = "disconnect"
	MarkLag                = "lag"
	GameMarkDebounce       = 10 * time.Second // presses this close together count once
	GameDisconnectLookback = 60 * time.Second // the game notices late, so look this far back for the cause
	GameLagLookback        = 20 * time.Second
	MaxGameListed          = 50 // newest marks and big spikes sent to the dashboard

	// Everything measured around each mark is copied here before the other logs are pruned. Never pruned (~150 KB per mark).
	DefaultGameMomentLogPath = DataDir + "/gameMarks.jsonl"
	GameMomentBefore         = 3 * time.Minute
	GameMomentAfter          = 30 * time.Second

	// SchedulerResyncAfter: a wake this far off plan restarts the 1/s schedule.
	SchedulerResyncAfter = 3 * time.Second
	SkipReportInterval   = 1 * time.Hour
)

// GamePrograms maps a program to the game it is, for games outside Steam. "games" in settings.json adds more.
var GamePrograms = map[string]string{
	"League of Legends.exe":       "League of Legends", // the match itself, not the client
	"VALORANT-Win64-Shipping.exe": "VALORANT",
}

// GameHotkey marks something from inside a game (Windows). Ctrl and Shift are held with the key.
type GameHotkey struct {
	Kind  string
	Name  string
	Code  uintptr // Windows virtual key
	Beeps int     // played when it was saved
}

var GameHotkeys = []GameHotkey{
	{Kind: MarkDisconnect, Name: "Ctrl+Shift+F9", Code: 0x78, Beeps: 1},
	{Kind: MarkLag, Name: "Ctrl+Shift+F8", Code: 0x77, Beeps: 2},
}

// SteamAppsIgnored are Steam apps that run in the background and aren't games.
var SteamAppsIgnored = map[uint64]bool{
	431960:  true, // Wallpaper Engine
	250820:  true, // SteamVR
	993090:  true, // Lossless Scaling
	1905180: true, // OBS Studio
}

// DishHopTarget is the dish's LAN address, the same on every Starlink setup.
const DishHopTarget = "192.168.100.1"

// hopTargets lists what the hop pinger pings every PingInterval. router is the
// LAN router found at startup, or "" when there isn't one we can trust; it is
// left out rather than guessed.
func hopTargets(router string) []string {
	targets := []string{
		DishHopTarget,
		HopEndTarget,
		"8.8.8.8", // Google, independent control path
	}
	if router != "" {
		targets = append([]string{router}, targets...)
	}
	return targets
}

// HopLocalTargets are the hops on this side of the dish. main adds the router
// once it has been found.
var HopLocalTargets = []string{DishHopTarget}

const HopControlTarget = "8.8.8.8"

// HopEndTarget is Cloudflare anycast, so it lands on the nearest edge.
const HopEndTarget = "1.1.1.1"

// TelemetrySample is one poll of the dish: the values it reported, or the
// error that stopped us from reading them.
type TelemetrySample struct {
	Timestamp           time.Time `json:"timestamp"`
	LinkState           string    `json:"link_state"`
	LatencyMs           float64   `json:"latency_ms"`
	DownloadMbps        float64   `json:"download_mbps"`
	UploadMbps          float64   `json:"upload_mbps"`
	DropRateFraction    float64   `json:"drop_rate_fraction"` // fraction in [0,1]
	Obstructed          bool      `json:"obstructed"`
	ObstructionFraction *float64  `json:"obstruction_fraction"` // nil when unknown
	// Set while Houston's own obstruction map replaces the dish's readings (-track-satellite).
	ObstructionSource     string  `json:"obstruction_source,omitempty"`
	MapCoverage           float64 `json:"map_coverage,omitempty"`
	DishObstructed        bool    `json:"dish_obstructed,omitempty"`
	BoresightAzimuthDeg   float64 `json:"boresight_az_deg"`
	BoresightElevationDeg float64 `json:"boresight_el_deg"`
	BoresightValid        bool    `json:"boresight_valid"`
	PowerWatts            float64 `json:"power_w,omitempty"` // 0 when the dish doesn't report it
	UptimeSeconds         uint64  `json:"uptime_seconds"`
	HardwareVersion       string  `json:"hardware_version"`
	SoftwareVersion       string  `json:"software_version"`
	// PollError is set when a poll failed, and empty otherwise.
	PollError string `json:"poll_error,omitempty"`
}

func (sample TelemetrySample) SampleTime() time.Time { return sample.Timestamp }
