# Houston, We Have a Packet Loss

[![CI](https://github.com/Svemeh/houston-we-have-a-packet-loss/actions/workflows/ci.yml/badge.svg)](https://github.com/Svemeh/houston-we-have-a-packet-loss/actions/workflows/ci.yml)

A self-hosted Starlink link monitor written in Go. It polls the dish's local gRPC API, pings every hop between the PC and the internet (router, dish and PoP 20 times a second), and serves a live dashboard — so when a game stutters you can see *where* the packets died, not just that they did.

![Dashboard](docs/dashboard.png)
<sub>Dashboard on a live Gen 3 dish.</sub>

## Why

The Starlink app reported a healthy connection while online games kept lagging. Averages hid the problem,
and the app has no way to tell local network trouble from the satellite link from the wider internet.
This tool measures each of those separately, at one-second resolution, and keeps the history.

## What it found

Three days of data (22–25 September 2026, ~253k one-second rounds) from a Gen 3 Standard dish:

| Finding | Evidence |
|---|---|
| **The LAN is clean.** | Loss to router 0.003 %, to dish 0.004 %, vs 0.19 % to `1.1.1.1`. |
| **Satellite handovers cause a large share of loss.** | Starlink reschedules every 15 s (at :12/:27/:42/:57), whether or not the serving satellite changes; it stays the same about half the time. Loss is **10× higher** at one fixed second of that cycle — 198 of 485 lost seconds (≈40 %) land there. The dish's own drop counter shows the same 15 s rhythm, independently. |
| **Latency spikes, not average loss, break games.** | p50 39 ms, p99 106 ms, max 571 ms, jitter p99 55 ms. A second that is lost or over 120 ms happens ~27 times an hour. |
| **The dish under-reports.** | It logged 29 outages in 3 days; only 25 of the 485 lost seconds fall inside one. |
| **Some loss is not Starlink's.** | About half of the lost seconds also lost `8.8.8.8` (Starlink side); the rest were specific to the Cloudflare path. |

Conclusion: nothing on the local network needs fixing. Handover loss is inherent to the service, so the
useful alarm is on loss *outside* the handover second — which the hourly rollup now measures.

## Install

The dashboard is at <http://localhost:2101>. Set your location once in the **Sky View** card. To update, download and run again. 

Platform:

<details>
<summary><b>macOS</b></summary>

**Download**

```sh
curl -fsSLO https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.sh
```

**Run**

```sh
sh install.sh
```

**Remove app, keep data**

```sh
curl -fsSL https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.sh | sh -s -- uninstall
```

**Remove app and all data**

```sh
curl -fsSL https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.sh | sh -s -- purge
```

**Where it is**

| | |
|---|---|
| App | `~/Library/Application Support/Houston` |
| Data | `~/Library/Application Support/Houston/data` |
| Log | `~/Library/Logs/Houston/houston.log` |
| Starts | at login (at boot if installed over SSH) |

</details>

<details>
<summary><b>Windows</b></summary>

**Download** (PowerShell)

```powershell
irm https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.ps1 -OutFile install.ps1
```

**Run** (PowerShell)

```powershell
powershell -ExecutionPolicy Bypass -File install.ps1
```

**Remove app, keep data** (PowerShell)

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.ps1))) -Uninstall
```

**Remove app and all data** (PowerShell)

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.ps1))) -Purge
```

**Where it is**

| | |
|---|---|
| App | `C:\Program Files\Houston` |
| Data | `C:\ProgramData\Houston` |
| Starts | at startup |

</details>

<details>
<summary><b>Linux</b></summary>

**Download**

```sh
curl -fsSLO https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.sh
```

**Run**

```sh
sh install.sh
```

**Remove app, keep data**

```sh
curl -fsSL https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.sh | sh -s -- uninstall
```

**Remove app and all data**

```sh
curl -fsSL https://raw.githubusercontent.com/Svemeh/houston-we-have-a-packet-loss/main/install.sh | sh -s -- purge
```

**Where it is**

| | |
|---|---|
| App | `/usr/local/bin/houston` |
| Data | `/var/lib/houston` |
| Log | `journalctl -u houston` |
| Starts | at boot (systemd) |

</details>

<details>
<summary><b>Docker</b> (Linux server, NAS or Raspberry Pi)</summary>

For Linux hosts. On a Mac or Windows PC, Docker Desktop runs containers in a VM, and that extra hop shows up in
every ping, so use the installer instead.

**Download**

```sh
docker pull ghcr.io/svemeh/houston-we-have-a-packet-loss
```

**Run**

```sh
docker run -d --name houston --restart unless-stopped --network host \
  -v houston-data:/app/data ghcr.io/svemeh/houston-we-have-a-packet-loss
```

**Remove app, keep data**

```sh
docker rm -f houston
docker rmi ghcr.io/svemeh/houston-we-have-a-packet-loss
```

**Remove app and all data**

```sh
docker rm -f houston
docker rmi ghcr.io/svemeh/houston-we-have-a-packet-loss
docker volume rm houston-data
```

**Where it is**

| | |
|---|---|
| Image | `ghcr.io/svemeh/houston-we-have-a-packet-loss` |
| Container | `houston` |
| Data | Docker volume `houston-data` |

The image runs as a non-root user, so the host must allow ping sockets. See the ICMP note under
[Running from source](#running-from-source).

</details>

**From source:** see [Running from source](#running-from-source).

## Features

### Monitoring

- **Live dashboard** — latency, loss, throughput, antenna power draw, link state and alarm strip, streamed over Server-Sent Events. Opens with 45 minutes of backfill; ranges up to 24 h.
- **Incidents** — a list of loss stretches, latency spikes and dish-reported outages, filterable by kind. A loss is labelled by which targets dropped together (e.g. "internet lost, router and dish still answering").
- **Per-hop pinger** — router (found from the default gateway), dish and Starlink PoP probed 20 times a second; Cloudflare and Google pinged once a second, at a random point in the second so no part of it is missed.
- **Handover burst** — pings every 20 ms around each :12/:27/:42/:57 satellite reschedule, so the handover pause is measured directly. Shown on the diagnostics page: where in the 15 s slot loss falls, and RTT and lost pings around each handover.

  ![Handovers on the diagnostics page](docs/handovers.png)
- **Dish telemetry** — status and outage history from the dish's gRPC API, including fields newer than the published protobufs (decoded by tag from the unknown-field bytes).
- **Diagnostics page** — `/diagnostics`: the path from this machine through router, dish and PoP to the internet, coloured by where loss is now (red) or in the last minute (amber), plus a strip showing the first failing segment for each lost second and per-hop RTT and loss lanes.

  ![Diagnostics page](docs/diagnostics.png)
- **Games** (Windows) — sees which game is running (any Steam game, League of Legends matches, VALORANT) and pings 1.1.1.1 20 times a second while it runs. Counts ping spikes per game by size (double your normal ping, 200 ms, a second without answers), how many began at a satellite handover and how many came from your own network. Press `Ctrl+Shift+F9` in game when the server drops you and `Ctrl+Shift+F8` when you're lagging, or use the dashboard buttons: the table then shows which spikes dropped you and which you only felt, and everything measured from 3 minutes before to 30 seconds after is kept in `data/gameMarks.jsonl`. Only the process list and Steam's registry keys are read, never the game itself. For other games, add `"games": {"program.exe": "Name"}` to `data/settings.json` and restart. The hotkeys need Houston to run in your own session (`go run .` or `houston.exe`), not as the installed background task. Handovers are recognised by the clock, so keep the PC's clock synced.
- **Hourly rollup** — loss, RTT p50/p90/p99/max and jitter per target, plus loss bucketed by second within the 15 s satellite slot. Kept forever at ~600 B/hour; feeds the jitter and handover-share tiles.

### Satellites

- **Satellite sky view** — on the dashboard: every Starlink satellite above the horizon, propagated with SGP4 from SpaceX's own orbit predictions (Celestrak supplemental elements, refreshed every 2 h).
- **Serving satellite and obstruction map** — names the satellite serving each 15 s slot by matching the arc it traces on the dish's obstruction map, and builds Houston's own obstruction map from those arcs, drawn as a 3D dome you can turn.
- **Serving link** — a 3D view under the charts of the dish, tilted the way it reports, with a beam to the satellite it is talking to at the true elevation and azimuth, plus that satellite's range, altitude, one-way delay and the last handover. Drag to turn it.
- **Sky view page** — `/sky`, opened from the Serving Link card: a full-page globe with every tracked satellite at its true altitude and the same serving-satellite panel. Click a satellite to see its orbit. NASA Blue Marble by day and city lights by night, Natural Earth 1:50m borders; three.js and the map data are served from the binary, so it works offline.

  ![Sky view page](docs/sky.png)

### Running it

- **Fake mode** — a synthetic dish that cycles through degraded, obstructed, no-signal and offline states, so the UI can be developed without hardware.
- **Single binary, no database** — static files are embedded; data is append-only JSON Lines, pruned by atomic rewrite.

## Architecture

```mermaid
flowchart LR
    Dish[Starlink dish<br/>gRPC :9200] -->|GetStatus 1 s<br/>GetHistory 1 s| Collector
    Net[Router · Dish · PoP · 1.1.1.1 · 8.8.8.8] -->|ICMP 20/s local + PoP<br/>1 s internet| Pingers
    Celestrak -->|SpaceX orbit elements, refreshed every 2 h| Sky[Sky tracker<br/>SGP4]

    Collector --> Hub1[Hub]
    Pingers --> Hub2[Hub]
    Collector --> Logs[(JSONL logs<br/>72 h retention)]
    Pingers --> Logs
    Logs --> Rollup[Hourly rollup] --> Long[(hopsHourly.jsonl<br/>kept forever)]

    Hub1 -->|SSE| Browser
    Hub2 -->|SSE| Browser
    Sky -->|SSE| Browser
    Logs -->|/history, downsampled| Browser
```

Engineering notes:

- **Generic fan-out** — `Hub[T]` and `LogFile[T]` serve every data stream (dish, ping, hops, outages, rollups) with one implementation. Slow browsers drop updates rather than stall the others.
- **Worst-case downsampling** — long ranges are bucketed by *time* and keep each bucket's worst reading. Averaging would hide the three-second dropouts the tool exists to show, and time buckets keep outages visible as gaps.
- **Cheap range reads** — history requests seek to an estimated tail offset and re-read from the start only if the estimate fell short.
- **Crash-safe pruning** — logs are rewritten to a temp file and atomically renamed.
- **Restart-safe rollup** — summaries are computed from the on-disk log, not memory, so hours missed while the app was down are filled in on the next run.
- **GPS time** — dish outage timestamps use the GPS epoch without leap seconds and are converted on read.

## Running from source

Requires Go 1.26+ and a Starlink dish on the local network (or `-fake`).

```sh
git clone https://github.com/Svemeh/houston-we-have-a-packet-loss
cd houston-we-have-a-packet-loss
go run .            # dashboard on http://localhost:2101
go run . -fake      # synthetic dish, no Starlink needed
go run . -oneshot   # check dish + internet reachability and exit
```

The dashboard's Sky View card asks for your location the first time and saves it to `data/settings.json`. To set it
outside the browser, use `HOUSTON_LAT` / `HOUSTON_LON` in the environment or in `.env`
(see [`.env.example`](.env.example)); those win over the saved one.

ICMP needs permission on Linux: `sudo sysctl -w net.ipv4.ping_group_range="0 2147483647"`, or run with `CAP_NET_RAW`.

| Flag | Default | |
|---|---|---|
| `-addr` | `192.168.100.1:9200` | Dish gRPC address |
| `-web` | `:2101` | Dashboard listen address |
| `-fake` | off | Synthetic telemetry |
| `-router` | `auto` | LAN router for the hop pinger: `auto` (default gateway), an IP, or `none` |
| `-no-hops` | off | Disable the pingers and the rollup |
| `-track-satellite` | on | Identify the serving satellite every 15 s (clears the dish's obstruction map each slot); `-track-satellite=false` turns it off |
| `-log`, `-hops-log`, `-outage-log`, `-rollup-log`, `-handover-log`, `-serving-log`, `-game-log`, `-game-ping-log`, `-game-mark-log` | `data/*.jsonl` | Log locations |
| `-obstruction-map` | `data/obstructionMap.json` | Houston's own obstruction map, kept while `-track-satellite` runs |
| `-version` | | Print the version and exit |

Intervals, retention and thresholds live in [`const.go`](const.go).

### HTTP endpoints

| Route | |
|---|---|
| `/` | Dashboard |
| `/events` · `/pingevents` · `/hopsevents` · `/skyevents` | SSE streams |
| `/history?range=1h` · `/pinghistory?range=1h` · `/hopshistory?range=1h` | Downsampled history (`range` = Go duration or `all`) |
| `/rollup?range=24h` | Hourly rollups |
| `/incidents?range=1h` | Incidents, newest first; optional `kind=loss`, `latency` or `outage` |
| `/games` | Totals per game, the running session, the latest marks and big spikes |
| `/games/mark` | `POST` `{"kind": "disconnect"}` or `{"kind": "lag"}` marks it in the running game, `DELETE` undoes the latest |
| `/log` · `/hopslog` | Raw JSONL |
| `/location` | Observer location: `GET`, or `POST` JSON `{"latitude_deg":…,"longitude_deg":…}` |
| `/serving` · `/obstructionmap` | Latest serving-satellite slot · Houston's own obstruction map (the dish's own map without `-track-satellite`) |
| `/sky` | Sky view page (globe + serving satellite) |
| `/diagnostics` | Diagnostics page (where the loss happens) |
| `/handovers?range=1h` | Handover burst results |
| `/servinghistory?range=1h` | Serving-satellite slots, one per 15 s handover slot |
| `/constellation` | Every tracked satellite's SGP4 position and velocity (TEME) at one instant, for the sky page |

## Project layout

| File | Responsibility |
|---|---|
| `main.go` | Flags, wiring, poll and prune loops |
| `const.go` | Tunables and the telemetry sample format |
| `antenna.go` · `fakeAntenna.go` | Dish gRPC collector · synthetic collector |
| `outages.go` | Dish outage history, protobuf decoding, GPS time |
| `ping.go` · `hops.go` | ICMP echo and the per-hop pinger (1.1.1.1 feeds the To Internet charts) |
| `fastprobe.go` | Probes the router, dish and PoP 20 times a second and sums them up per second |
| `pophop*.go` | Finds the Starlink PoP and probes it with TTL-limited pings |
| `schedule.go` | Runs the 1 s pingers at a random point in each second |
| `handover.go` | Handover burst prober, `handovers.jsonl` |
| `gateway*.go` | Finds the LAN router from the default gateway |
| `rollup.go` | Hourly summary with handover-slot bucketing |
| `events.go` | Incidents, derived from the logs on request |
| `games*.go` · `gamepings.go` | Finds the running game, pings while it runs, spikes and marks per session, hotkeys, `gameSessions.jsonl`, `gamePings.jsonl`, `gameMarks.jsonl` |
| `serving.go` · `servingfloor.go` | Serving satellite: obstruction-map reset, arc matching, `serving.jsonl` · the lowest elevation the dish is seen serving from |
| `obstructionmap.go` | Houston's own obstruction map: merges each slot's traced cells, saves `obstructionMap.json` |
| `logFile.go` · `storage.go` | JSONL persistence, pruning, range reads, downsampling · the read interface the history routes use |
| `hub.go` · `server.go` | SSE fan-out and HTTP routes |
| `sky.go` · `settings.go` | Orbit element fetch/cache and SGP4 propagation · location saved from the dashboard |
| `static/` | Dashboard (vanilla JS, canvas charts). `feed.js` streams the sky data for every panel, `readout.js` is the serving-satellite panel, `link.js` the 3D dish view, `globe.js` + `sky.html` the sky page, `diagnostics.html` + `diagnostics.js` + `handovers.js` the diagnostics page, `segments.js` the loss-segment rules shared with the dashboard's `minichain.js` card |
| `static/vendor/` | three.js r128, topojson-client, Natural Earth 1:50m countries (world-atlas, requantised), NASA Blue Marble and Black Marble (2048 px) |
| `install.sh` · `install.ps1` | Installers (macOS/Linux · Windows) |

## Testing

```sh
go test -race ./...
```

Covers the rollup statistics and handover bucketing, the handover burst prober, the per-second scheduler, both downsamplers, protobuf outage decoding, log append/prune/read, hub backpressure, the link-state heuristic, router discovery, SGP4 propagation and look angles, arc matching, the serving floor, the obstruction map merge and save, and location precedence.

### CI

Every pull request and push to `main` runs [`ci.yml`](.github/workflows/ci.yml):

| Check | What it does |
| --- | --- |
| `lint` | `gofmt`, `go mod tidy`, LF line endings, `go vet`, staticcheck |
| `test` | `go test -race` on Linux, macOS and Windows |
| `build` | GoReleaser snapshot: all release binaries and `checksums.txt`, nothing published |
| `install` | Installs those binaries with `install.sh` / `install.ps1` on each OS, checks the dashboard answers, uninstalls |
| `scripts` | shellcheck on `install.sh`, PSScriptAnalyzer on `install.ps1` |
| `docker` | Builds the image for amd64, arm64 and arm/v7, then starts it with `-fake` and checks the dashboard |
| `ci-ok` | Passes only if all of the above passed; the required check for merging |

[`vulncheck.yml`](.github/workflows/vulncheck.yml) runs govulncheck on pull requests and weekly. It reports
known vulnerabilities in Go and dependencies but doesn't block merging.

A `v*` tag runs the same CI checks before [`release.yml`](.github/workflows/release.yml) publishes binaries and the Docker image.

## Known limitations

- The dish's own drop counter reports ~3 s late relative to the pings.
- Satellite tracking clears the dish's obstruction map every 15 s, so the Starlink app shows little or no obstruction while Houston runs. Run with `-track-satellite=false` to keep the app's map; the dome then shows the dish's own map. Houston keeps its own map from the cells the dish traces each slot and uses that instead. Its obstruction % appears once 60 % of the sky above the service floor has been checked; until then the dashboard shows "BUILDING MAP". The resets don't affect how the dish works.
- Houston's obstruction map doesn't know when the dish is moved to a new spot. Delete `data/obstructionMap.json` and restart after moving it.
- The serving satellite is known only once its slot's arc has been traced, about 14 s into the slot. The Sky View, Serving Link and sky page therefore show the slot that just ended, not the one in progress.
