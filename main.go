package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

// version is set at release time with -ldflags "-X main.version=v1.2.3".
var version = "dev"

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdout, os.Stderr))
}

// run is the whole program: it parses args, runs until ctx ends or a signal
// arrives, and returns the process exit code.
func run(parent context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	flags.SetOutput(stderr)
	dishAddress := flags.String("addr", DefaultDishAddress, "Starlink dish gRPC address")
	webListenAddress := flags.String("web", DefaultWebAddress, "dashboard listen address")
	logPath := flags.String("log", DefaultLogFilePath, "telemetry log file (JSONL)")
	oneShot := flags.Bool("oneshot", false, "run a one-shot connectivity check and exit")
	useFake := flags.Bool("fake", false, "generate fake data instead of polling from the antenna")
	requestTimeout := flags.Duration("timeout", DefaultRequestTimeout, "per-request timeout")
	hopsLogPath := flags.String("hops-log", DefaultHopsLogPath, "per-hop ping log file (JSONL)")
	noHops := flags.Bool("no-hops", false, "don't ping the hops along the path")
	routerAddress := flags.String("router", RouterAuto, "LAN router to ping: an IP, \"auto\" (default gateway) or \"none\"")
	outageLogPath := flags.String("outage-log", DefaultOutageLogPath, "dish outage log file (JSONL)")
	rollupLogPath := flags.String("rollup-log", DefaultRollupLogPath, "hourly hop summary log file (JSONL)")
	handoverLogPath := flags.String("handover-log", DefaultHandoverLogPath, "handover burst log file (JSONL)")
	trackSatellite := flags.Bool("track-satellite", DefaultTrackSatellite, "identify the serving satellite every 15 s (clears the dish's obstruction map each slot)")
	servingLogPath := flags.String("serving-log", DefaultServingLogPath, "serving satellite log file (JSONL)")
	obstructionMapPath := flags.String("obstruction-map", DefaultObstructionMapPath, "Houston's own obstruction map, built while -track-satellite runs (JSON)")
	gameLogPath := flags.String("game-log", DefaultGameLogPath, "game session log file (JSONL)")
	gamePingLogPath := flags.String("game-ping-log", DefaultGamePingLogPath, "log file for the pings sent while a game runs (JSONL)")
	gameMomentLogPath := flags.String("game-mark-log", DefaultGameMomentLogPath, "log file for everything measured around each disconnect or lag mark (JSONL)")
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	if *showVersion {
		fmt.Fprintln(stdout, version)
		return 0
	}

	collector, err := newCollector(*useFake, *dishAddress)
	if err != nil {
		fmt.Fprintf(stderr, "✗ %v\n", err)
		return 1
	}

	defer collector.Close()

	// One-shot connectivity test — bypasses hub/logfile machinery.
	// The ping runs even when the dish is unreachable
	if *oneShot {
		checkFailed := false
		if err := runConnectivityCheck(stdout, collector, *requestTimeout); err != nil {
			fmt.Fprintf(stderr, "✗ could not reach Starlink dish at %s: %v\n", *dishAddress, err)
			checkFailed = true
		}
		if !*noHops && !runPingCheck(stdout, stderr, HopEndTarget) {
			checkFailed = true
		}
		if checkFailed {
			return 1
		}
		return 0
	}

	logFile, err := OpenLogFile[TelemetrySample](*logPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening log file %q: %v\n", *logPath, err)
		return 1
	}
	defer logFile.Close()

	hopsLogFile, err := OpenLogFile[HopSample](*hopsLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening hops log file %q: %v\n", *hopsLogPath, err)
		return 1
	}
	defer hopsLogFile.Close()

	handoverLogFile, err := OpenLogFile[HandoverSample](*handoverLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening handover log file %q: %v\n", *handoverLogPath, err)
		return 1
	}
	defer handoverLogFile.Close()

	servingLogFile, err := OpenLogFile[ServingSlot](*servingLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening serving log file %q: %v\n", *servingLogPath, err)
		return 1
	}
	defer servingLogFile.Close()

	outageLogFile, err := OpenLogFile[DishOutage](*outageLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening outage log file %q: %v\n", *outageLogPath, err)
		return 1
	}
	defer outageLogFile.Close()

	// Not pruned: it is the long-term record, and the raw samples behind it are.
	rollupLogFile, err := OpenLogFile[HopRollup](*rollupLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening rollup log file %q: %v\n", *rollupLogPath, err)
		return 1
	}
	defer rollupLogFile.Close()

	// Not pruned either, for the same reason.
	gameLogFile, err := OpenLogFile[GameSession](*gameLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening game log file %q: %v\n", *gameLogPath, err)
		return 1
	}
	defer gameLogFile.Close()

	gamePingLogFile, err := OpenLogFile[GamePingSecond](*gamePingLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening game ping log file %q: %v\n", *gamePingLogPath, err)
		return 1
	}
	defer gamePingLogFile.Close()

	gameMomentLogFile, err := OpenLogFile[GameMoment](*gameMomentLogPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ opening game mark log file %q: %v\n", *gameMomentLogPath, err)
		return 1
	}
	defer gameMomentLogFile.Close()

	hubCapacity := int(BackfillWindow / DefaultPollInterval)
	hub := NewHub[TelemetrySample](hubCapacity)

	observer, locationSource, err := LoadObserver(DefaultSettingsPath)
	if err != nil {
		fmt.Fprintf(stderr, "✗ %v\n", err)
		return 1
	}
	if locationSource == "" {
		log.Printf("sky: no location set yet; the dashboard will ask for it")
	}
	tracker := NewSkyTracker(observer, locationSource)

	priorSamples, err := LoadSamplesSince[TelemetrySample](*logPath, time.Now().Add(-BackfillWindow))
	if err != nil {
		log.Printf("warning: could not load prior telemetry: %v", err)
	} else if len(priorSamples) > 0 {
		hub.SeedHistory(priorSamples)
		log.Printf("loaded %d prior samples from %s", len(priorSamples), *logPath)
	}

	// The hop hub and routes exist even with -no-hops, so the dashboard just
	// shows old or empty data instead of erroring. Same reasoning as the ping hub.
	hopsHub := NewHub[HopSample](int(BackfillWindow / PingInterval))
	priorHops, err := LoadSamplesSince[HopSample](*hopsLogPath, time.Now().Add(-BackfillWindow))
	if err != nil {
		log.Printf("warning: could not load prior hop samples: %v", err)
	} else if len(priorHops) > 0 {
		hopsHub.SeedHistory(priorHops)
		log.Printf("loaded %d prior hop samples from %s", len(priorHops), *hopsLogPath)
	}

	pingHub := NewHub[PingSample](int(BackfillWindow / PingInterval))
	pingHub.SeedHistory(pingSamplesFrom(priorHops, HopEndTarget))

	ctx, stopSignalWatch := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	defer stopSignalWatch()
	ctx, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	var workers sync.WaitGroup

	var mapSource ObstructionMapSource
	var obstructionMapper *ObstructionMapper
	if *trackSatellite {
		if source, ok := collector.(ObstructionMapSource); ok {
			log.Print("serving satellite: tracking on; the dish's obstruction map is cleared every 15 s, Houston keeps its own")
			mapSource = source
			obstructionMapper = LoadObstructionMapper(*obstructionMapPath, tracker.ServiceFloor)
			workers.Go(func() { obstructionMapper.Run(ctx) })
		} else {
			log.Print("serving satellite: not available from this collector, not tracking")
		}
	}

	var dishMapSource ObstructionMapSource
	if !*trackSatellite {
		dishMapSource, _ = collector.(ObstructionMapSource)
	}

	workers.Go(func() { pollLoop(ctx, DefaultPollInterval, collector, hub, logFile, tracker, obstructionMapper) })
	workers.Go(func() {
		pruneLoop(ctx, LogPruneInterval, logFile, hopsLogFile, outageLogFile, handoverLogFile, servingLogFile)
	})
	workers.Go(func() { tracker.Run(ctx) })
	workers.Go(func() { relayHopTarget(ctx, hopsHub, pingHub, HopEndTarget) })
	if !*noHops {
		router := resolveRouter(*routerAddress)
		if router != "" {
			HopLocalTargets = []string{router, DishHopTarget}
		}
		popProber := NewPopProber()
		hopPinger := NewHopPinger(hopTargets(router), hopsHub, hopsLogFile, popProber)
		handoverProber := NewHandoverProber(HandoverBurstTarget, handoverLogFile)
		workers.Go(func() { hopPinger.Run(ctx) })
		workers.Go(func() { popProber.KeepCurrent(ctx, hopPinger) })
		workers.Go(func() { handoverProber.Run(ctx) })
		workers.Go(func() {
			rollupLoop(ctx, RollupInterval, *hopsLogPath, *logPath, *handoverLogPath, rollupLogFile, *rollupLogPath)
		})
	}
	if outageSource, ok := collector.(OutageSource); ok {
		workers.Go(func() { outageLoop(ctx, OutagePollInterval, outageSource, outageLogFile, *outageLogPath) })
	} else {
		log.Print("dish outages: not available from this collector, not polling")
	}
	var servingTracker *ServingTracker
	if mapSource != nil {
		priorServing, err := LoadSamplesSince[ServingSlot](*servingLogPath, time.Now().Add(-LogRetention))
		if err != nil {
			log.Printf("warning: could not load prior serving slots: %v", err)
		}
		servingTracker = NewServingTracker(mapSource, tracker, servingLogFile, *requestTimeout, priorServing, obstructionMapper)
		workers.Go(func() { servingTracker.Run(ctx) })
	}

	settings, err := LoadSettings(DefaultSettingsPath)
	if err != nil {
		log.Printf("warning: could not load the extra games from %s: %v", DefaultSettingsPath, err)
	}
	priorGames, err := LoadSamplesSince[GameSession](*gameLogPath, time.Time{})
	if err != nil {
		log.Printf("warning: could not load prior game sessions: %v", err)
	}
	gameTracker := NewGameTracker(newGameDetector(settings.Games), gameLogs{
		sessions:  gameLogFile,
		moments:   gameMomentLogFile,
		pings:     NewLogFileSource[GamePingSecond](*gamePingLogPath),
		hops:      NewLogFileSource[HopSample](*hopsLogPath),
		handovers: NewLogFileSource[HandoverSample](*handoverLogPath),
	}, priorGames)
	workers.Go(func() { gameTracker.Run(ctx) })
	workers.Go(func() { runGameHotkeys(ctx, gameTracker) })
	if !*noHops {
		gamePinger := &GamePinger{
			playing: gameTracker.playing.Load,
			ping:    NewPinger(HopEndTarget).PingWithin,
			emit: func(pings []gamePing) {
				gameTracker.addPings(pings)
				if err := gamePingLogFile.Append(newGamePingSecond(pings)); err != nil {
					log.Printf("game ping log write failed: %v", err)
				}
			},
		}
		workers.Go(func() { gamePinger.Run(ctx) })
		workers.Go(func() { gameTracker.watchLocal(ctx, hopsHub) })
	}

	serveErr := serveDashboard(ctx, *webListenAddress, dashboardSources{
		telemetryHub:     hub,
		pingHub:          pingHub,
		hopsHub:          hopsHub,
		tracker:          tracker,
		serving:          servingTracker,
		games:            gameTracker,
		obstruction:      obstructionMapper,
		dishMap:          dishMapSource,
		dishTimeout:      *requestTimeout,
		telemetryLogPath: *logPath,
		hopsLogPath:      *hopsLogPath,
		rollupLogPath:    *rollupLogPath,
		outageLogPath:    *outageLogPath,
		handoverLogPath:  *handoverLogPath,
		servingLogPath:   *servingLogPath,
		settingsPath:     DefaultSettingsPath,
	})
	stopWorkers()
	workers.Wait()
	if serveErr != nil {
		fmt.Fprintf(stderr, "✗ server error: %v\n", serveErr)
		return 1
	}
	if obstructionMapper != nil {
		if err := obstructionMapper.Save(time.Now()); err != nil {
			log.Printf("obstruction map save failed: %v", err)
		}
	}
	return 0
}

// pollLoop polls the dish every interval; obstruction is nil unless Houston's own obstruction map replaces the dish's readings.
func pollLoop(ctx context.Context, interval time.Duration, collector TelemetryCollector, hub *Hub[TelemetrySample], logFile *LogFile[TelemetrySample], tracker *SkyTracker, obstruction *ObstructionMapper) {
	loggedBoresight := false

	pollOnce := func() {
		pollCtx, cancelPoll := context.WithTimeout(ctx, DefaultRequestTimeout)
		defer cancelPoll()
		sample, err := collector.Collect(pollCtx)
		if err != nil {
			sample = TelemetrySample{
				Timestamp: time.Now(),
				LinkState: LinkStateOffline,
				PollError: err.Error(),
			}
		}
		if sample.BoresightValid {
			tracker.SetBoresight(sample.BoresightAzimuthDeg, sample.BoresightElevationDeg)
			if !loggedBoresight {
				log.Printf("sky: dish reports boresight az %.2f° el %.2f° — sky view shows its tilt",
					sample.BoresightAzimuthDeg, sample.BoresightElevationDeg)
				loggedBoresight = true
			}
		}
		if obstruction != nil {
			obstruction.Apply(&sample)
		}
		hub.PublishSample(sample)
		if err := logFile.Append(sample); err != nil {
			log.Printf("log write failed: %v", err)
		}
	}

	runEvery(ctx, interval, pollOnce) // one immediate poll so /events isn't blank on first connect
}

// prunable is any log pruneLoop can trim.
type prunable interface {
	Prune(cutoff time.Time) error
}

// pruneLoop prunes each log file to defined size in consts.go "LogRetention"
func pruneLoop(ctx context.Context, interval time.Duration, logFiles ...prunable) {
	prune := func() {
		cutoff := time.Now().Add(-LogRetention)
		for _, logFile := range logFiles {
			if err := logFile.Prune(cutoff); err != nil {
				log.Printf("log prune failed: %v", err)
			}
		}
	}
	runEvery(ctx, interval, prune)
}

// runEvery runs tick now and then every interval until ctx ends.
func runEvery(ctx context.Context, interval time.Duration, tick func()) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	tick()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// runConnectivityCheck performs a single poll and prints a human-readable summary.
func runConnectivityCheck(stdout io.Writer, collector TelemetryCollector, timeout time.Duration) error {
	ctx, cancelTimeout := context.WithTimeout(context.Background(), timeout)
	defer cancelTimeout()

	sample, err := collector.Collect(ctx)
	if err != nil {
		return err
	}

	fmt.Fprintln(stdout, "✓ Connected to Starlink dish (received live telemetry)")
	fmt.Fprintf(stdout, "  link:      %s\n", sample.LinkState)
	fmt.Fprintf(stdout, "  latency:   %.1f ms\n", sample.LatencyMs)
	fmt.Fprintf(stdout, "  drop rate: %.1f%%\n", sample.DropRateFraction*100)
	if sample.ObstructionFraction != nil {
		fmt.Fprintf(stdout, "  obstruction: %.2f%% of sky\n", *sample.ObstructionFraction*100)
	}
	fmt.Fprintf(stdout, "  hardware:  %s\n", sample.HardwareVersion)
	fmt.Fprintf(stdout, "  software:  %s\n", sample.SoftwareVersion)
	if sample.BoresightValid {
		fmt.Fprintf(stdout, "  boresight: az %.2f° el %.2f°\n", sample.BoresightAzimuthDeg, sample.BoresightElevationDeg)
	} else {
		fmt.Fprintln(stdout, "  boresight: not reported by this firmware")
	}
	fmt.Fprintf(stdout, "  uptime:    %s\n", time.Duration(sample.UptimeSeconds)*time.Second)
	return nil
}

// runPingCheck sends a single echo from this machine and prints the result. It reports whether a reply came back.
func runPingCheck(stdout, stderr io.Writer, target string) bool {
	sample := NewPinger(target).PingOnce(context.Background())
	switch {
	case sample.Error != "":
		fmt.Fprintf(stderr, "✗ could not ping %s from this machine: %s\n", target, sample.Error)
		return false
	case sample.Lost:
		fmt.Fprintf(stderr, "✗ no reply from %s within %s\n", target, PingTimeout)
		return false
	}
	fmt.Fprintf(stdout, "✓ Reached %s from this machine\n", target)
	fmt.Fprintf(stdout, "  ping:      %.1f ms\n", sample.RTTMs)
	return true
}
