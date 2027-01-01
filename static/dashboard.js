(() => {
  "use strict";

  // How each link state reads in the hero.
  const LINK_STATE_DISPLAY = {
    ONLINE: { tone: "is-nominal", message: "All systems nominal" },
    DEGRADED: { tone: "is-caution", message: "Houston, we have a packet loss" },
    OBSTRUCTED: { tone: "is-alarm", message: "Line of sight obstructed" },
    "NO SIGNAL": { tone: "is-alarm", message: "Signal lost, reacquiring" },
    OFFLINE: { tone: "is-alarm", message: "Telemetry link down" },
  };

  const byId = elementId => document.getElementById(elementId);
  // The tile set is chosen in index.html; a readout whose tile isn't there is
  // simply not shown, rather than throwing on every sample.
  const setText = (elementId, text) => {
    const element = byId(elementId);
    if (element) element.textContent = text;
  };
  const setClassName = (elementId, className) => {
    const element = byId(elementId);
    if (element) element.className = className;
  };
  const linkStatus = byId("link-status");
  const alarmMessage = byId("alarm-message");
  const connectionIndicator = byId("connection-status");
  const connectionText = byId("connection-text");

  const TRACE_FILL_OPACITY = 0.1;
  const TRACE_WIDTH_PX = 1.5;

  const formatNumber = (value, decimals = 1) =>
    value == null || isNaN(value) ? "—" : Number(value).toFixed(decimals);

  // Renders dish uptime as the mission-clock readout, DDD:HH:MM:SS.
  function formatUptimeClock(totalSeconds) {
    let remaining = Math.max(0, Math.floor(totalSeconds || 0));
    const days = Math.floor(remaining / 86400);
    remaining -= days * 86400;
    const hours = Math.floor(remaining / 3600);
    remaining -= hours * 3600;
    const minutes = Math.floor(remaining / 60);
    const seconds = remaining - minutes * 60;
    const pad = number => String(number).padStart(2, "0");
    return `${String(days).padStart(3, "0")}:${pad(hours)}:${pad(minutes)}:${pad(seconds)}`;
  }

  let currentLinkState = null;
  let pathIsBroken = false;

  // The dish can call itself online while a hop is losing packets, so a broken path counts as packet loss.
  function showStatus() {
    if (!currentLinkState) return;
    const state = currentLinkState === "ONLINE" && pathIsBroken ? "DEGRADED" : currentLinkState;
    const display = LINK_STATE_DISPLAY[state] || LINK_STATE_DISPLAY.OFFLINE;
    linkStatus.className = "status " + (pathIsBroken ? "is-alarm" : display.tone);
    if (alarmMessage.textContent !== display.message) alarmMessage.textContent = display.message;
  }

  function setLinkState(linkState) {
    currentLinkState = linkState;
    showStatus();
  }

  window.addEventListener("houston:path", event => {
    pathIsBroken = event.detail.tone === "is-lost";
    showStatus();
  });

  // ---- Time ranges -------------------------------------------------------
  // `spanMs: null` means everything in the log. For that case the window start
  // is pinned to the oldest sample the server returns and the span grows as
  // time passes, rather than sliding.
  //
  // The id doubles as the query value, so it has to parse as a Go duration
  // (or be the literal "all").
  const RANGES = [
    { id: "2m", label: "2m", spanMs: 2 * 60 * 1000 },
    { id: "5m", label: "5m", spanMs: 5 * 60 * 1000 },
    { id: "15m", label: "15m", spanMs: 15 * 60 * 1000 },
    { id: "1h", label: "1h", spanMs: 60 * 60 * 1000 },
    { id: "6h", label: "6h", spanMs: 6 * 60 * 60 * 1000 },
    { id: "24h", label: "24h", spanMs: 24 * 60 * 60 * 1000 },
    { id: "all", label: "All", spanMs: null },
  ];
  const DEFAULT_RANGE_ID = "15m";

  // Adjacent samples further apart than the gap threshold break the trace.
  const MIN_GAP_THRESHOLD_MS = 3000;
  const GAP_THRESHOLD_MULTIPLIER = 2.5; // slack over the server's bucket width
  const ASSUMED_BUCKET_MS = 1000; // used when the server doesn't report one
  const EMPTY_ALL_RANGE_SPAN_MS = 60 * 1000; // "All" with nothing logged yet

  const viewWindow = {
    selectedRange: RANGES.find(range => range.id === DEFAULT_RANGE_ID),
    pinnedStartMs: null, // only set for the "all" range
  };

  function viewWindowStartMs(nowMs) {
    return viewWindow.pinnedStartMs !== null ? viewWindow.pinnedStartMs : nowMs - viewWindow.selectedRange.spanMs;
  }

  // Hard ceiling on retained points. Pruning is normally by time (see
  // dropPointsBefore), this only catches the "all" range left running for hours.
  const MAX_POINTS_PER_SCOPE = 20000;

  const cssVarCache = {};
  function getCssVar(variableName) {
    if (!cssVarCache[variableName]) {
      cssVarCache[variableName] = getComputedStyle(document.documentElement).getPropertyValue(variableName);
    }
    return cssVarCache[variableName];
  }

  // Canvas needs rgba() for the translucent crosshair, and the trace colours
  // arrive as hex from CSS.
  function withAlpha(hexColor, alpha) {
    let hex = hexColor.trim().replace("#", "");
    if (hex.length === 3) {
      hex = hex.split("").map(digit => digit + digit).join("");
    }
    const rgbInt = parseInt(hex, 16);
    return `rgba(${(rgbInt >> 16) & 255},${(rgbInt >> 8) & 255},${rgbInt & 255},${alpha})`;
  }

  // Axis tops and gridlines land on round numbers, at most MAX_GRID_DIVISIONS apart.
  const GRID_STEPS = [1, 2, 5, 10, 20, 25, 50, 100, 200, 250, 500, 1000, 2000, 5000];
  const MAX_GRID_DIVISIONS = 4;
  function pickAxis(peakValue, minimumTop, maximumTop) {
    const wanted = Math.min(maximumTop || Infinity, Math.max(minimumTop, peakValue * AXIS_HEADROOM));
    const step = GRID_STEPS.find(candidate => wanted / candidate <= MAX_GRID_DIVISIONS) || Math.ceil(wanted / MAX_GRID_DIVISIONS);
    return { top: Math.ceil(wanted / step) * step, step };
  }

  const SECOND_MS = 1000;
  const MINUTE_MS = 60 * SECOND_MS;
  const HOUR_MS = 60 * MINUTE_MS;
  const DAY_MS = 24 * HOUR_MS;
  const TIME_STEPS_MS = [
    15 * SECOND_MS, 30 * SECOND_MS, MINUTE_MS, 2 * MINUTE_MS, 5 * MINUTE_MS, 10 * MINUTE_MS, 15 * MINUTE_MS, 30 * MINUTE_MS,
    HOUR_MS, 2 * HOUR_MS, 3 * HOUR_MS, 6 * HOUR_MS, 12 * HOUR_MS, DAY_MS, 2 * DAY_MS, 7 * DAY_MS, 14 * DAY_MS, 28 * DAY_MS,
  ];
  const TIME_LABEL_SPACING_PX = 92;

  // Clock times along the bottom axis, on round local times.
  function timeTicks(windowStartMs, windowSpanMs, plotWidth) {
    const step = TIME_STEPS_MS.find(candidate => (candidate / windowSpanMs) * plotWidth >= TIME_LABEL_SPACING_PX) || TIME_STEPS_MS[TIME_STEPS_MS.length - 1];
    const zoneMs = new Date(windowStartMs).getTimezoneOffset() * MINUTE_MS;
    const ticks = [];
    for (let time = Math.ceil((windowStartMs - zoneMs) / step) * step + zoneMs; time <= windowStartMs + windowSpanMs; time += step) {
      const date = new Date(time);
      const pad = number => String(number).padStart(2, "0");
      const label = step >= DAY_MS
        ? date.toLocaleDateString("en-GB", { day: "numeric", month: "short" })
        : `${pad(date.getHours())}:${pad(date.getMinutes())}${step < MINUTE_MS ? `:${pad(date.getSeconds())}` : ""}`;
      ticks.push({ time, label });
    }
    return ticks;
  }

  // ---- Scope (one strip chart) -------------------------------------------
  const PLOT_LEFT_PADDING_PX = 34; // room for the value axis
  const PLOT_TOP_PADDING_PX = 8;
  const PLOT_RIGHT_PADDING_PX = 6; // room for the newest dot
  const PLOT_BOTTOM_PADDING_PX = 22; // room for the clock times
  const AXIS_HEADROOM = 1.1; // top of scale sits at least 10% above the peak
  const AXIS_FONT_PX = 11.5;
  const HOVER_SNAP_PX = 8; // how close the cursor must be to snap to a point
  const LEADING_DOT_RADIUS_PX = 3.5;
  const HOVER_DOT_RADIUS_PX = 4;
  const DOT_RING_PX = 2;

  // One hovered moment, shared, so every chart shows the same second.
  let hoverTimeMs = null;
  function setHoverTime(timeMs) {
    hoverTimeMs = timeMs;
    scopes.forEach(scope => scope.hover());
  }

  function createScope(config) {
    const canvas = byId(config.canvasId);
    const canvasCtx = canvas.getContext("2d");
    const rangeLabelEl = byId(config.rangeLabelId);
    // Each point is {time: Date, value: number}. Chronological order is
    // preserved by construction (the hub is single-writer server-side, history
    // arrives sorted, live samples arrive newest-last).
    let points = [];
    let widthPx = 0;
    let heightPx = 0;
    // Each scope tracks its own threshold: dish and ping history arrive from
    // separate requests and may be bucketed differently.
    let gapThresholdMs = MIN_GAP_THRESHOLD_MS;

    const formatValue = config.formatValue || (value => `${Math.round(value)} ${config.unit}`);

    // The badge lives inside the scope's own container so it's clipped correctly.
    const hoverBadge = document.createElement("div");
    hoverBadge.className = "hover-badge";
    canvas.parentElement.appendChild(hoverBadge);

    const plotWidth = () => Math.max(1, widthPx - PLOT_LEFT_PADDING_PX - PLOT_RIGHT_PADDING_PX);

    function resizeCanvas() {
      const pixelRatio = window.devicePixelRatio || 1;
      const rect = canvas.getBoundingClientRect();
      widthPx = rect.width;
      heightPx = rect.height;
      canvas.width = Math.round(widthPx * pixelRatio);
      canvas.height = Math.round(heightPx * pixelRatio);
      canvasCtx.setTransform(pixelRatio, 0, 0, pixelRatio, 0, 0);
      draw();
    }

    // Drop points that have scrolled off the left edge. Slicing once beats
    // shift()-ing in a loop, and pruning by time rather than by count means
    // a long range keeps its full history no matter how many live samples
    // arrive on top of it.
    function dropPointsBefore(windowStartMs) {
      if (points.length > 1 && points[0].time < windowStartMs) {
        let firstVisibleIndex = 0;
        while (firstVisibleIndex < points.length && points[firstVisibleIndex].time < windowStartMs) {
          firstVisibleIndex++;
        }
        // Keep one point off-screen so the trace enters from the edge.
        if (firstVisibleIndex > 0) firstVisibleIndex--;
        if (firstVisibleIndex > 0) {
          points = points.slice(firstVisibleIndex);
        }
      }
      if (points.length > MAX_POINTS_PER_SCOPE) {
        points = points.slice(points.length - MAX_POINTS_PER_SCOPE);
      }
    }

    function draw() {
      canvasCtx.clearRect(0, 0, widthPx, heightPx);
      if (!widthPx) return;

      const nowMs = Date.now();
      const windowStartMs = viewWindowStartMs(nowMs);
      const windowSpanMs = Math.max(1, nowMs - windowStartMs);
      const xForTime = timeMs => PLOT_LEFT_PADDING_PX + (plotWidth() * (timeMs - windowStartMs)) / windowSpanMs;

      dropPointsBefore(windowStartMs);

      // Peak over visible samples only — a spike from the far end of the
      // window shouldn't dictate the scale after it scrolls off.
      let peakValue = 0;
      let visiblePointCount = 0;
      for (const point of points) {
        if (point.time < windowStartMs) continue;
        visiblePointCount++;
        if (point.value > peakValue) peakValue = point.value;
      }
      const { top: axisTop, step: gridStep } = pickAxis(peakValue, config.minAxisTop, config.maxAxisTop);
      rangeLabelEl.textContent = !visiblePointCount ? "nothing logged" : peakValue === 0 && config.zeroText ? config.zeroText : `peak ${formatValue(peakValue)}`;
      const plotHeight = heightPx - PLOT_TOP_PADDING_PX - PLOT_BOTTOM_PADDING_PX;
      const plotBottom = PLOT_TOP_PADDING_PX + plotHeight;
      const plotRight = widthPx - PLOT_RIGHT_PADDING_PX;
      const traceColor = getCssVar(config.colorVar).trim();
      const surfaceColor = getCssVar("--surface").trim();
      const yForValue = value => PLOT_TOP_PADDING_PX + plotHeight * (1 - Math.min(value, axisTop) / axisTop);

      canvasCtx.strokeStyle = getCssVar("--grid");
      canvasCtx.lineWidth = 1;
      canvasCtx.font = `${AXIS_FONT_PX}px ${getCssVar("--type").trim()}`;
      canvasCtx.fillStyle = getCssVar("--label-dim");
      canvasCtx.textAlign = "right";
      canvasCtx.textBaseline = "middle";
      for (let gridValue = 0; gridValue <= axisTop; gridValue += gridStep) {
        const gridLineY = Math.round(yForValue(gridValue)) + 0.5;
        canvasCtx.beginPath();
        canvasCtx.moveTo(PLOT_LEFT_PADDING_PX, gridLineY);
        canvasCtx.lineTo(plotRight, gridLineY);
        canvasCtx.stroke();
        canvasCtx.fillText(String(gridValue), PLOT_LEFT_PADDING_PX - 8, gridLineY);
      }
      canvasCtx.textBaseline = "alphabetic";
      for (const tick of timeTicks(windowStartMs, windowSpanMs, plotWidth())) {
        const tickX = xForTime(tick.time), halfLabel = canvasCtx.measureText(tick.label).width / 2;
        if (tickX - halfLabel < PLOT_LEFT_PADDING_PX || tickX + halfLabel > widthPx) continue;
        canvasCtx.textAlign = "center";
        canvasCtx.fillText(tick.label, tickX, heightPx - 5);
      }
      if (visiblePointCount < 1) return;

      // Split visible samples into contiguous segments, breaking anywhere
      // consecutive readings are more than gapThresholdMs apart. Each
      // segment gets its own fill + stroke so offline periods render as blank
      // space. The threshold tracks the server's bucket width — at 24h the
      // points are ~40s apart by design, and a fixed 3s gap would shred the trace.
      const segments = [];
      let currentSegment = [];
      for (const point of points) {
        if (point.time < windowStartMs) continue;
        const previousPoint = currentSegment[currentSegment.length - 1];
        if (previousPoint && point.time - previousPoint.time > gapThresholdMs) {
          segments.push(currentSegment);
          currentSegment = [];
        }
        currentSegment.push(point);
      }
      if (currentSegment.length > 0) segments.push(currentSegment);

      for (const segment of segments) {
        // Fill under
        canvasCtx.beginPath();
        canvasCtx.moveTo(xForTime(segment[0].time), plotBottom);
        for (const point of segment) {
          canvasCtx.lineTo(xForTime(point.time), yForValue(point.value));
        }
        canvasCtx.lineTo(xForTime(segment[segment.length - 1].time), plotBottom);
        canvasCtx.closePath();
        canvasCtx.fillStyle = withAlpha(traceColor, TRACE_FILL_OPACITY);
        canvasCtx.fill();
        // Trace
        canvasCtx.beginPath();
        for (let pointIndex = 0; pointIndex < segment.length; pointIndex++) {
          const pointX = xForTime(segment[pointIndex].time);
          const pointY = yForValue(segment[pointIndex].value);
          pointIndex ? canvasCtx.lineTo(pointX, pointY) : canvasCtx.moveTo(pointX, pointY);
        }
        canvasCtx.strokeStyle = traceColor;
        canvasCtx.lineWidth = TRACE_WIDTH_PX;
        canvasCtx.lineJoin = "round";
        canvasCtx.stroke();
      }

      const drawDot = (point, radius) => {
        canvasCtx.beginPath();
        canvasCtx.arc(xForTime(point.time), yForValue(point.value), radius + DOT_RING_PX, 0, Math.PI * 2);
        canvasCtx.fillStyle = surfaceColor;
        canvasCtx.fill();
        canvasCtx.beginPath();
        canvasCtx.arc(xForTime(point.time), yForValue(point.value), radius, 0, Math.PI * 2);
        canvasCtx.fillStyle = traceColor;
        canvasCtx.fill();
      };
      const newestPoint = points[points.length - 1];
      if (newestPoint && newestPoint.time >= windowStartMs) drawDot(newestPoint, LEADING_DOT_RADIUS_PX);

      const hoveredPoint = points[hoveredIndex()];
      if (hoveredPoint && hoveredPoint.time >= windowStartMs) {
        const crosshairX = Math.round(xForTime(hoveredPoint.time)) + 0.5;
        canvasCtx.strokeStyle = getCssVar("--crosshair");
        canvasCtx.lineWidth = 1;
        canvasCtx.beginPath();
        canvasCtx.moveTo(crosshairX, PLOT_TOP_PADDING_PX);
        canvasCtx.lineTo(crosshairX, plotBottom);
        canvasCtx.stroke();
        drawDot(hoveredPoint, HOVER_DOT_RADIUS_PX);
      }
    }

    // addPointSilently appends without redrawing. Used when loading a range so
    // we can insert a couple thousand points without repainting once per point.
    // Caller must invoke draw() when the batch is done.
    function addPointSilently(time, value) {
      points.push({ time, value });
    }
    function addPoint(time, value) {
      addPointSilently(time, value);
      hover();
    }
    // Trace-breaking threshold follows the server's bucket width, with slack
    // for jitter and the occasional dropped sample.
    function setBucketWidth(bucketWidthMs) {
      gapThresholdMs = Math.max(MIN_GAP_THRESHOLD_MS, (bucketWidthMs || ASSUMED_BUCKET_MS) * GAP_THRESHOLD_MULTIPLIER);
    }
    function clearPoints() {
      points = [];
      hoverBadge.classList.remove("is-visible");
    }

    // Binary search for the sample closest to the hovered time. Gated on pixel
    // distance, so hovering inside a gap doesn't snap to its far side.
    function hoveredIndex() {
      if (hoverTimeMs === null || points.length < 1) return -1;
      const nowMs = Date.now();
      const windowStartMs = viewWindowStartMs(nowMs);
      const windowSpanMs = Math.max(1, nowMs - windowStartMs);

      let low = 0;
      let high = points.length - 1;
      while (low < high) {
        const middle = (low + high) >> 1;
        if (points[middle].time < hoverTimeMs) low = middle + 1;
        else high = middle;
      }
      let nearestIndex = low;
      if (low > 0 && Math.abs(points[low - 1].time - hoverTimeMs) < Math.abs(points[low].time - hoverTimeMs)) {
        nearestIndex = low - 1;
      }
      if (points[nearestIndex].time < windowStartMs) return -1;
      const distancePx = (Math.abs(points[nearestIndex].time - hoverTimeMs) / windowSpanMs) * plotWidth();
      return distancePx > HOVER_SNAP_PX ? -1 : nearestIndex;
    }

    function updateHoverBadge() {
      const hoveredPoint = points[hoveredIndex()];
      if (!hoveredPoint) {
        hoverBadge.classList.remove("is-visible");
        return;
      }
      const nowMs = Date.now();
      const windowStartMs = viewWindowStartMs(nowMs);
      const windowSpanMs = Math.max(1, nowMs - windowStartMs);
      const pointX = PLOT_LEFT_PADDING_PX + (plotWidth() * (hoveredPoint.time - windowStartMs)) / windowSpanMs;

      const pointTime = hoveredPoint.time;

      const day = pointTime.getDate();
      const month = pointTime.toLocaleString("en-US", { month: "short" });
      const dateLabel = `${day}. ${month}`;

      const hours = String(pointTime.getHours()).padStart(2, "0");
      const minutes = String(pointTime.getMinutes()).padStart(2, "0");
      const seconds = String(pointTime.getSeconds()).padStart(2, "0");
      const timeLabel = `${hours}:${minutes}:${seconds}`;

      hoverBadge.innerHTML = `${formatValue(hoveredPoint.value)}` + `<span class="hover-badge-time">${dateLabel}, ${timeLabel}</span>`;
      hoverBadge.classList.add("is-visible");
      const halfBadge = hoverBadge.offsetWidth / 2;
      const badgeX = Math.min(Math.max(pointX, halfBadge), widthPx - halfBadge);
      hoverBadge.style.left = canvas.offsetLeft + badgeX + "px";
      hoverBadge.style.top = canvas.offsetTop + "px";
    }

    function hover() {
      draw();
      updateHoverBadge();
    }

    const hoverFromPointer = event => {
      const nowMs = Date.now();
      const windowStartMs = viewWindowStartMs(nowMs);
      const plotX = event.clientX - canvas.getBoundingClientRect().left - PLOT_LEFT_PADDING_PX;
      setHoverTime(windowStartMs + (plotX / plotWidth()) * (nowMs - windowStartMs));
    };
    canvas.addEventListener("pointermove", hoverFromPointer);
    canvas.addEventListener("pointerdown", hoverFromPointer);
    for (const kind of ["pointerleave", "pointercancel"]) canvas.addEventListener(kind, () => setHoverTime(null));

    return { resizeCanvas, draw, hover, addPoint, addPointSilently, clearPoints, setBucketWidth };
  }

  const formatMs = value => `${Math.round(value)} ms`;
  const formatPercent = value => `${value.toFixed(value < 10 ? 2 : 0)} %`;
  const formatMbps = value => `${value.toFixed(1)} Mbps`;
  const formatWatts = value => `${Math.round(value)} W`;

  const latencyScope = createScope({
    canvasId: "chart-latency",
    rangeLabelId: "chart-range-latency",
    unit: "ms",
    minAxisTop: 20,
    colorVar: "--chart-latency",
    formatValue: formatMs,
  });
  const packetLossScope = createScope({
    canvasId: "chart-packet-loss",
    rangeLabelId: "chart-range-packet-loss",
    unit: "%",
    minAxisTop: 4,
    maxAxisTop: 100,
    zeroText: "no loss",
    colorVar: "--chart-packet-loss",
    formatValue: formatPercent,
  });
  const downloadScope = createScope({
    canvasId: "chart-download",
    rangeLabelId: "chart-range-download",
    unit: "Mbps",
    minAxisTop: 20,
    colorVar: "--chart-download",
    formatValue: formatMbps,
  });
  const uploadScope = createScope({
    canvasId: "chart-upload",
    rangeLabelId: "chart-range-upload",
    unit: "Mbps",
    minAxisTop: 5,
    colorVar: "--chart-upload",
    formatValue: formatMbps,
  });
  const powerScope = createScope({
    canvasId: "chart-power",
    rangeLabelId: "chart-range-power",
    unit: "W",
    minAxisTop: 40,
    colorVar: "--chart-power",
    formatValue: formatWatts,
  });
  const machineToInternetPingScope = createScope({
    canvasId: "chart-machine-to-internet-ping",
    rangeLabelId: "chart-range-machine-to-internet-ping",
    unit: "ms",
    minAxisTop: 20,
    colorVar: "--chart-machine-to-internet-ping",
    formatValue: formatMs,
  });
  const machineToInternetLossScope = createScope({
    canvasId: "chart-machine-to-internet-loss",
    rangeLabelId: "chart-range-machine-to-internet-loss",
    unit: "%",
    minAxisTop: 4,
    maxAxisTop: 100,
    zeroText: "no loss", // a lost ping is a 100% bucket; headroom above that is meaningless
    colorVar: "--chart-machine-to-internet-loss",
    formatValue: formatPercent,
  });
  const dishScopes = [latencyScope, packetLossScope, downloadScope, uploadScope, powerScope];
  const machineToInternetScopes = [machineToInternetPingScope, machineToInternetLossScope];
  const scopes = [...dishScopes, ...machineToInternetScopes];

  // ---- Applying samples --------------------------------------------------
  // updateReadouts sets the current-state UI (alarm strip, tiles, uptime clock).
  // chartSample only pushes to the strip charts. Splitting the two lets a
  // range load push thousands of points silently without doing thousands of
  // pointless UI updates — and keeps downsampled worst-case buckets out of the
  // readouts, which must always show the genuine latest reading.
  const LATENCY_HOT_MS = 100;
  const LATENCY_WARM_MS = 70;
  const DROP_HOT_PERCENT = 5;
  const DROP_WARM_PERCENT = 0.5;

  // Houston's own map while -track-satellite clears the dish's; it has no % until enough sky is mapped.
  function describeObstruction(sample) {
    if (sample.obstruction_fraction == null) return sample.obstruction_source === "map" ? "—% obstructed" : "";
    return formatNumber(sample.obstruction_fraction * 100, 2) + "% obstructed";
  }

  function updateReadouts(sample) {
    setLinkState(sample.link_state);
    const isOffline = sample.link_state === "OFFLINE";
    setText("value-latency", isOffline ? "—" : formatNumber(sample.latency_ms, 0));
    setText("value-download", isOffline ? "—" : formatNumber(sample.download_mbps, 1));
    setText("value-upload", isOffline ? "—" : formatNumber(sample.upload_mbps, 1));
    const dropPercent = (sample.drop_rate_fraction || 0) * 100;
    setText("value-packet-loss", isOffline ? "—" : formatNumber(dropPercent, 1));
    setText("value-power", isOffline || !sample.power_w ? "—" : formatNumber(sample.power_w, 0));

    setClassName("cell-latency",
      "cell" +
      (sample.latency_ms > LATENCY_HOT_MS
        ? " is-critical"
        : sample.latency_ms > LATENCY_WARM_MS
          ? " is-caution"
          : ""));
    setClassName("cell-packet-loss",
      "cell" +
      (dropPercent > DROP_HOT_PERCENT
        ? " is-critical"
        : dropPercent > DROP_WARM_PERCENT
          ? " is-caution"
          : ""));

    const buildingMap = sample.obstruction_source === "map" && sample.obstruction_fraction == null;
    const lineOfSight = isOffline ? ["—", ""]
      : sample.obstructed ? ["Obstructed", "is-alarm"]
        : buildingMap ? ["Building the map", "is-building"]
          : ["Clear", "is-nominal"];
    setText("line-of-sight-state", lineOfSight[0]);
    setClassName("line-of-sight", "los-state " + lineOfSight[1]);
    setText("line-of-sight-percent", isOffline ? "" : describeObstruction(sample));

    if (sample.hardware_version) setText("hardware-version", sample.hardware_version);
    if (sample.software_version) setText("software-version", sample.software_version);
    setText("uptime-clock", isOffline ? "---:--:--:--" : formatUptimeClock(sample.uptime_seconds));
    window.dispatchEvent(new CustomEvent("houston:uptime", { detail: isOffline ? null : sample.uptime_seconds }));
    setText("last-contact", sample.timestamp
      ? new Date(sample.timestamp).toLocaleTimeString([], { hour12: false })
      : new Date().toLocaleTimeString([], { hour12: false }));
  }

  function chartSample(sample, silent) {
    if (sample.link_state === "OFFLINE") return;
    const timestamp = sample.timestamp ? new Date(sample.timestamp) : new Date();
    const dropPercent = (sample.drop_rate_fraction || 0) * 100;
    const addMethod = silent ? "addPointSilently" : "addPoint";
    packetLossScope[addMethod](timestamp, dropPercent);
    downloadScope[addMethod](timestamp, sample.download_mbps || 0);
    uploadScope[addMethod](timestamp, sample.upload_mbps || 0);
    if (sample.latency_ms > 0) latencyScope[addMethod](timestamp, sample.latency_ms);
    if (sample.power_w > 0) powerScope[addMethod](timestamp, sample.power_w);
  }

  function applyLiveSample(sample) {
    updateReadouts(sample);
    chartSample(sample, false);
  }

  // ---- Applying pings ----------------------------------------------------
  // Live pings arrive as one echo ({rtt_ms, lost: bool}); history arrives as
  // buckets ({rtt_ms, sent, lost: count}). Charting works on buckets, so a live
  // ping is just a bucket of one.
  const MACHINE_TO_INTERNET_LOSS_WINDOW_MS = 60 * 1000; // readout loss % covers this much
  let recentPings = []; // {timeMs, lost} inside MACHINE_TO_INTERNET_LOSS_WINDOW_MS

  function toPingBucket(ping) {
    if (typeof ping.sent === "number") return ping;
    return { timestamp: ping.timestamp, rtt_ms: ping.rtt_ms || 0, sent: 1, lost: ping.lost ? 1 : 0 };
  }

  function severityClass(value, hot, warm) {
    return value > hot ? " is-critical" : value > warm ? " is-caution" : "";
  }

  function updatePingReadouts(ping) {
    const timeMs = new Date(ping.timestamp).getTime();
    recentPings.push({ timeMs, lost: Boolean(ping.lost) });
    recentPings = recentPings.filter(recent => recent.timeMs > timeMs - MACHINE_TO_INTERNET_LOSS_WINDOW_MS);

    const lostCount = recentPings.filter(recent => recent.lost).length;
    const lossPercent = (lostCount / recentPings.length) * 100;
    setText("value-machine-to-internet-loss", formatNumber(lossPercent, 1));
    setClassName("cell-machine-to-internet-loss", "cell" + severityClass(lossPercent, DROP_HOT_PERCENT, DROP_WARM_PERCENT));

    setText("value-machine-to-internet-ping", ping.lost ? "—" : formatNumber(ping.rtt_ms, 0));
    setClassName("cell-machine-to-internet-ping",
      "cell" + (ping.lost ? " is-critical" : severityClass(ping.rtt_ms, LATENCY_HOT_MS, LATENCY_WARM_MS)));
    if (ping.target) setText("machine-to-internet-ping-target", ping.target);
  }

  function clearPingReadouts() {
    recentPings = [];
    for (const id of ["value-machine-to-internet-ping", "value-machine-to-internet-loss"]) setText(id, "—");
    for (const id of ["cell-machine-to-internet-ping", "cell-machine-to-internet-loss"]) setClassName(id, "cell");
  }

  function chartPing(ping, silent) {
    const bucket = toPingBucket(ping);
    if (!bucket.sent) return;
    const timestamp = new Date(bucket.timestamp);
    const addMethod = silent ? "addPointSilently" : "addPoint";
    // A fully lost bucket has no RTT; leave the ping trace alone and let the
    // loss chart carry it.
    if (bucket.lost < bucket.sent && bucket.rtt_ms > 0) machineToInternetPingScope[addMethod](timestamp, bucket.rtt_ms);
    machineToInternetLossScope[addMethod](timestamp, (bucket.lost / bucket.sent) * 100);
  }

  // ---- Range selector ----------------------------------------------------
  const rangeBarEl = byId("range-bar");

  function buildRangeBar() {
    for (const rangeOption of RANGES) {
      const button = document.createElement("button");
      button.type = "button";
      button.className = "range-button";
      button.dataset.id = rangeOption.id;
      button.textContent = rangeOption.label;
      button.addEventListener("click", () => selectRange(rangeOption.id));
      rangeBarEl.appendChild(button);
    }
  }

  function markActiveRange(activeRangeId) {
    for (const button of rangeBarEl.children) {
      const isActive = button.dataset.id === activeRangeId;
      button.classList.toggle("is-selected", isActive);
      button.setAttribute("aria-pressed", String(isActive));
    }
  }

  // Guards against out-of-order responses: mash 24h then 2m and the slow 24h
  // reply must not overwrite the fast one.
  let latestRangeLoadToken = 0;

  async function fetchHistory(route, rangeId) {
    const response = await fetch(`${route}?range=${encodeURIComponent(rangeId)}`, { cache: "no-store" });
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    const payload = await response.json();
    if (!Array.isArray(payload.samples)) payload.samples = [];
    return payload;
  }

  async function selectRange(rangeId) {
    const selectedRange = RANGES.find(range => range.id === rangeId);
    if (!selectedRange) return;
    const loadToken = ++latestRangeLoadToken;

    viewWindow.selectedRange = selectedRange;
    viewWindow.pinnedStartMs = null;
    markActiveRange(selectedRange.id);
    rangeBarEl.classList.add("is-loading");

    try {
      // Dish and ping history load independently: one failing shouldn't
      // blank the other's charts.
      const [dishResult, pingResult] = await Promise.allSettled([
        fetchHistory("/history", selectedRange.id),
        fetchHistory("/pinghistory", selectedRange.id),
      ]);
      if (loadToken !== latestRangeLoadToken) return; // superseded by a later click

      for (const [source, result] of [["dish", dishResult], ["ping", pingResult]]) {
        if (result.status === "rejected") console.error("could not load", source, "range", selectedRange.id, result.reason);
      }
      const dishPayload = dishResult.status === "fulfilled" ? dishResult.value : null;
      const pingPayload = pingResult.status === "fulfilled" ? pingResult.value : null;

      if (selectedRange.spanMs === null) {
        const oldestTimes = [dishPayload, pingPayload]
          .filter(payload => payload && payload.samples.length)
          .map(payload => new Date(payload.samples[0].timestamp).getTime());
        viewWindow.pinnedStartMs = oldestTimes.length ? Math.min(...oldestTimes) : Date.now() - EMPTY_ALL_RANGE_SPAN_MS;
      }

      if (dishPayload) {
        dishScopes.forEach(scope => {
          scope.clearPoints();
          scope.setBucketWidth(dishPayload.bucket_width_ms);
        });
        for (const sample of dishPayload.samples) chartSample(sample, true);
      }
      if (pingPayload) {
        machineToInternetScopes.forEach(scope => {
          scope.clearPoints();
          scope.setBucketWidth(pingPayload.bucket_width_ms);
        });
        for (const bucket of pingPayload.samples) chartPing(bucket, true);
      }
      scopes.forEach(scope => scope.draw());
    } finally {
      if (loadToken === latestRangeLoadToken) rangeBarEl.classList.remove("is-loading");
    }
  }

  // ---- Incidents ---------------------------------------------------------
  // Derived server-side from the hop and outage logs, so this just renders
  // whatever /incidents returns for a fixed window, independent of the chart range.
  const INCIDENT_RANGE_ID = "24h"; // the server caps history at 24 h
  const INCIDENT_KINDS = [
    { id: "", label: "All" },
    { id: "loss", label: "Loss" },
    { id: "latency", label: "Latency" },
    { id: "outage", label: "Dish" },
  ];
  // The part of the hero's path each kind of incident points at.
  const INCIDENT_HOPS = { local: ["lan", "dish"], upstream: ["space", "beyond"], cloudflare: ["beyond"], outage: ["space"] };
  const INCIDENT_DAY_HOURS = 24;
  const INCIDENT_LOSS_TEXT = {
    local: {
      summary: "Lost at the router or dish",
      detail: "Your router or dish stopped answering too, so the problem is likely on your side of the dish.",
    },
    upstream: {
      summary: "Lost past the dish",
      detail:
        "Packets to both Cloudflare and Google were lost while your router and dish still answered, so the loss is likely between the dish and the internet.",
    },
    cloudflare: {
      summary: "Lost to Cloudflare only",
      detail: "Only the Cloudflare (1.1.1.1) path lost packets and Google (8.8.8.8) was fine, so it is likely not your Starlink link.",
    },
  };
  const INCIDENT_OUTAGE_TEXT = {
    UNKNOWN: "Dish dropped out, reason unknown",
    BOOTING: "Dish was starting up",
    STOWED: "Dish was stowed",
    THERMAL_SHUTDOWN: "Dish overheated and shut down",
    NO_SCHEDULE: "Dish had no satellite assigned",
    NO_SATS: "Dish could not find a satellite",
    OBSTRUCTED: "Something blocked the dish's view",
    NO_DOWNLINK: "Satellite link lost",
    NO_PINGS: "Dish reported: no contact with Starlink",
    ACTUATOR_ACTIVITY: "Dish was moving its motors",
    CABLE_TEST: "Dish was testing its cable",
    SLEEPING: "Dish was asleep",
    SKY_SEARCH: "Dish was searching for satellites",
    INHIBIT_RF: "Dish radio was switched off",
  };
  const MAX_RENDERED_INCIDENTS = 200;
  // 24-hour, so the column stays one line whatever the locale default is.
  const INCIDENT_TIME_FORMAT = new Intl.DateTimeFormat(undefined, {
    hour: "2-digit",
    minute: "2-digit",
    second: "2-digit",
    hour12: false,
  });

  const incidentListEl = byId("incident-list");
  const incidentFilterEl = byId("incident-filter");
  const incidentCountEl = byId("incident-count");
  const incidentDayEl = byId("incident-day");
  let selectedIncidentKind = "";
  let openIncident = null; // start time of the row showing its explanation

  function buildIncidentFilter() {
    for (const kind of INCIDENT_KINDS) {
      const button = document.createElement("button");
      button.type = "button";
      button.className = "range-button";
      button.dataset.id = kind.id;
      button.textContent = kind.label;
      if (kind.id) button.insertAdjacentHTML("afterbegin", `<i class="incident-dot is-${kind.id}"></i>`);
      button.addEventListener("click", () => {
        selectedIncidentKind = kind.id;
        markActiveIncidentKind();
        loadIncidents();
      });
      incidentFilterEl.appendChild(button);
    }
    markActiveIncidentKind();
  }

  function markActiveIncidentKind() {
    for (const button of incidentFilterEl.children) {
      const isActive = button.dataset.id === selectedIncidentKind;
      button.classList.toggle("is-selected", isActive);
      button.setAttribute("aria-pressed", String(isActive));
    }
  }

  // A loss burst says where it broke; the others describe themselves.
  function describeIncident(incident) {
    if (incident.kind === "loss") {
      const text = INCIDENT_LOSS_TEXT[incident.scope];
      return text ? text.summary : "Packets lost";
    }
    if (incident.kind === "latency") {
      return `Latency spike, ${Math.round(incident.peak_rtt_ms)} ms`;
    }
    return INCIDENT_OUTAGE_TEXT[incident.cause] || `Dish dropped out (${incident.cause || "unknown"})`;
  }

  function incidentDetail(incident) {
    const duration = formatDuration(incident.duration_s);
    if (incident.kind === "loss") {
      const text = INCIDENT_LOSS_TEXT[incident.scope];
      const lost = incident.lost_count ? ` ${incident.lost_count} ${incident.lost_count === 1 ? "ping" : "pings"} lost over ${duration}.` : "";
      return `${text ? text.detail : "Packets were lost."}${lost}`;
    }
    if (incident.kind === "latency") {
      return `Ping stayed high for ${duration} and peaked at ${Math.round(incident.peak_rtt_ms)} ms.`;
    }
    return `The dish reported an outage lasting ${duration}${incident.cause ? ` (${incident.cause})` : ""}.`;
  }

  function formatDuration(seconds) {
    return seconds >= 1 ? `${Math.round(seconds)} s` : `${seconds.toFixed(1)} s`;
  }

  const pointAtPath = incident => {
    const hops = incident ? INCIDENT_HOPS[incident.scope] || INCIDENT_HOPS[incident.kind] || [] : [];
    window.dispatchEvent(new CustomEvent("houston:point", { detail: hops }));
  };

  function renderIncidents(incidents) {
    incidentListEl.replaceChildren();
    if (!incidents.length) {
      const empty = document.createElement("p");
      empty.className = "incident-empty";
      empty.textContent = "Nothing in the last 24 hours.";
      incidentListEl.appendChild(empty);
      return;
    }
    for (const incident of incidents.slice(0, MAX_RENDERED_INCIDENTS)) {
      const row = document.createElement("button");
      row.type = "button";
      row.className = "incident";

      const time = document.createElement("span");
      time.className = "incident-time tabular-num";
      time.textContent = INCIDENT_TIME_FORMAT.format(new Date(incident.start));

      const dot = document.createElement("i");
      dot.className = `incident-dot is-${incident.kind}`;

      const text = document.createElement("span");
      text.className = "incident-text";
      text.textContent = describeIncident(incident);

      const duration = document.createElement("span");
      duration.className = "incident-duration tabular-num";
      duration.textContent = formatDuration(incident.duration_s);

      // The slot is a timing fact, not an attribution: no single incident can
      // be pinned on a handover, only the distribution of many of them.
      const detail = document.createElement("span");
      detail.className = "incident-detail";
      detail.textContent = `${incidentDetail(incident)} Started at second :${incident.slot_second} of the 15 s satellite cycle.`;

      const showDetail = () => {
        const isOpen = openIncident === incident.start;
        detail.hidden = !isOpen;
        row.setAttribute("aria-expanded", String(isOpen));
      };
      row.addEventListener("click", () => {
        openIncident = openIncident === incident.start ? null : incident.start;
        incidentListEl.querySelectorAll('[aria-expanded="true"]').forEach(other => {
          other.setAttribute("aria-expanded", "false");
          other.querySelector(".incident-detail").hidden = true;
        });
        showDetail();
      });
      for (const kind of ["pointerenter", "focus"]) row.addEventListener(kind, () => pointAtPath(incident));
      for (const kind of ["pointerleave", "blur"]) row.addEventListener(kind, () => pointAtPath(null));
      showDetail();

      row.append(time, dot, text, duration, detail);
      incidentListEl.appendChild(row);
    }
  }

  // One stacked column per hour, oldest on the left, so a bad night stands out.
  function renderIncidentDay(incidents) {
    const hours = Array.from({ length: INCIDENT_DAY_HOURS }, () => ({ loss: 0, latency: 0, outage: 0, total: 0 }));
    const nowMs = Date.now();
    for (const incident of incidents) {
      const hour = hours[INCIDENT_DAY_HOURS - 1 - Math.floor((nowMs - new Date(incident.start).getTime()) / HOUR_MS)];
      if (!hour || !(incident.kind in hour)) continue;
      hour[incident.kind]++;
      hour.total++;
    }
    const busiest = Math.max(1, ...hours.map(hour => hour.total));
    incidentDayEl.replaceChildren(...hours.map((hour, index) => {
      const column = document.createElement("span");
      const from = new Date(nowMs - (INCIDENT_DAY_HOURS - index) * HOUR_MS);
      column.title = `${hour.total} in the hour from ${INCIDENT_TIME_FORMAT.format(from).slice(0, 5)}`;
      for (const kind of ["outage", "latency", "loss"]) {
        if (!hour[kind]) continue;
        const bar = document.createElement("i");
        bar.className = `is-${kind}`;
        bar.style.height = `${(100 * hour[kind]) / busiest}%`;
        column.appendChild(bar);
      }
      return column;
    }));
  }

  async function loadIncidents() {
    const kindQuery = selectedIncidentKind ? `&kind=${selectedIncidentKind}` : "";
    try {
      const response = await fetch(`/incidents?range=${INCIDENT_RANGE_ID}${kindQuery}`, { cache: "no-store" });
      if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
      const payload = await response.json();
      const incidents = Array.isArray(payload.incidents) ? payload.incidents : [];
      incidentCountEl.textContent = `${payload.count} in 24 h`;
      renderIncidents(incidents);
      renderIncidentDay(incidents);
    } catch (error) {
      console.error("could not load incidents", error);
      incidentCountEl.textContent = "unavailable";
      renderIncidents([]);
      renderIncidentDay([]);
    }
  }

  // ---- Summary tiles -----------------------------------------------------
  // Three tiles the live streams can't answer: they need history. Jitter and
  // the handover share come from the hourly rollup, bad seconds from the same
  // incident detection the list below uses.
  //
  // END_TARGET must match HopEndTarget in const.go — the rollup records one
  // set of handover counters, and they are that target's.
  const END_TARGET = "1.1.1.1";
  const SUMMARY_RANGE = "7d";
  const BAD_SECONDS_RANGE = "24h";
  const BAD_SECONDS_HOURS = 24;
  const SUMMARY_REFRESH_MS = 5 * 60 * 1000;

  // Below this many lost seconds the worst slot is just the luckiest of
  // fifteen, so the share is noise and the tile stays blank. Taking the max of
  // fifteen buckets always finds a winner, even in pure randomness.
  const MIN_LOSSES_FOR_HANDOVER = 50;

  async function fetchJson(url) {
    const response = await fetch(url, { cache: "no-store" });
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    return response.json();
  }

  // The excess on the worst slot over a typical one, as a share of all loss.
  // The whole worst bucket isn't "the handover" — that second would have lost
  // something anyway — so the median slot is subtracted first.
  function handoverShare(rollups) {
    const slotTotals = [];
    let totalLost = 0;
    for (const rollup of rollups) {
      const perSlot = rollup.handover_loss || [];
      for (let slot = 0; slot < perSlot.length; slot++) {
        slotTotals[slot] = (slotTotals[slot] || 0) + perSlot[slot];
        totalLost += perSlot[slot];
      }
    }
    if (totalLost < MIN_LOSSES_FOR_HANDOVER) return null;

    const sorted = [...slotTotals].sort((first, second) => first - second);
    const median = sorted[Math.floor(sorted.length / 2)];
    const excess = Math.max(0, Math.max(...slotTotals) - median);
    return (100 * excess) / totalLost;
  }

  async function loadSummaryTiles() {
    try {
      const payload = await fetchJson(`/rollup?range=${SUMMARY_RANGE}`);
      const rollups = Array.isArray(payload.samples) ? payload.samples : [];
      const newest = rollups[rollups.length - 1];
      const endStats = newest && newest.hops ? newest.hops[END_TARGET] : null;

      setText("value-jitter", endStats ? formatNumber(endStats.jitter_p99_ms, 0) : "—");
      const share = handoverShare(rollups);
      setText("value-handover", share === null ? "—" : formatNumber(share, 0));
    } catch (error) {
      console.error("could not load rollup", error);
      setText("value-jitter", "—");
      setText("value-handover", "—");
    }

    // Bad seconds: how much of the day was lost or slow, which is the number
    // that matches how the link feels rather than how it averages.
    try {
      const payload = await fetchJson(`/incidents?range=${BAD_SECONDS_RANGE}`);
      const incidents = Array.isArray(payload.incidents) ? payload.incidents : [];
      const badSeconds = incidents
        .filter(incident => incident.kind !== "outage")
        .reduce((total, incident) => total + incident.duration_s, 0);
      setText("value-bad-seconds", formatNumber(badSeconds / BAD_SECONDS_HOURS, 1));
      setClassName("cell-bad-seconds", "cell" + severityClass(badSeconds / BAD_SECONDS_HOURS, 60, 10));
    } catch (error) {
      console.error("could not load incidents for bad seconds", error);
      setText("value-bad-seconds", "—");
    }
  }

  // ---- Live stream -------------------------------------------------------
  function connectToTelemetryStream() {
    window.houstonSky.liveStream("/events", eventSource => {
      eventSource.onopen = () => {
        connectionIndicator.className = "connection-status is-live";
        connectionText.textContent = "Telemetry live";
      };
      // The hub's backfill is no longer the charts' data source — /history owns
      // that — so we only take the newest sample from it to prime the readouts.
      eventSource.addEventListener("backfill", event => {
        try {
          const backfillSamples = JSON.parse(event.data);
          if (Array.isArray(backfillSamples) && backfillSamples.length) {
            updateReadouts(backfillSamples[backfillSamples.length - 1]);
          }
        } catch {}
      });
      eventSource.onmessage = event => {
        try {
          applyLiveSample(JSON.parse(event.data));
        } catch {}
      };
      eventSource.onerror = () => {
        connectionIndicator.className = "connection-status is-lost";
        connectionText.textContent = "Reacquiring";
        setLinkState("OFFLINE");
      };
    }, () => {
      selectRange(viewWindow.selectedRange.id);
      loadIncidents();
      loadSummaryTiles();
    }, "dashboard");
  }

  function connectToPingStream() {
    window.houstonSky.liveStream("/pingevents", eventSource => {
      // Like the dish stream: history owns the charts, backfill only primes the
      // readouts — here with the last minute, so loss % is right immediately.
      eventSource.addEventListener("backfill", event => {
        try {
          const backfillPings = JSON.parse(event.data);
          if (!Array.isArray(backfillPings) || !backfillPings.length) return;
          const newestMs = new Date(backfillPings[backfillPings.length - 1].timestamp).getTime();
          clearPingReadouts();
          for (const ping of backfillPings) {
            if (new Date(ping.timestamp).getTime() > newestMs - MACHINE_TO_INTERNET_LOSS_WINDOW_MS) updatePingReadouts(ping);
          }
        } catch {}
      });
      eventSource.onmessage = event => {
        try {
          const ping = JSON.parse(event.data);
          updatePingReadouts(ping);
          chartPing(ping, false);
        } catch {}
      };
      // Losing the dashboard server says nothing about the internet, so show no
      // reading rather than a stale one.
      eventSource.onerror = () => clearPingReadouts();
    }, null, "dashboard");
  }

  // Repaint once per second even without new data, so the strip keeps
  // advancing to keep "now" at the right edge — otherwise a disconnected
  // client would show a frozen chart with the last sample stuck on the right.
  const REPAINT_INTERVAL_MS = 1000;
  setInterval(() => scopes.forEach(scope => scope.draw()), REPAINT_INTERVAL_MS);

  // On a long range, live 1 Hz samples pile onto a downsampled series and the
  // right-hand end slowly gets denser than the rest. Re-pulling occasionally
  // re-buckets it. Might cause reload flicker
  const REBUCKET_INTERVAL_MS = 5 * 60 * 1000;
  const REBUCKET_RANGES_LONGER_THAN_MS = 15 * 60 * 1000;
  setInterval(() => {
    const spanMs = viewWindow.selectedRange.spanMs;
    if (spanMs === null || spanMs > REBUCKET_RANGES_LONGER_THAN_MS) {
      selectRange(viewWindow.selectedRange.id);
    }
  }, REBUCKET_INTERVAL_MS);

  // Incidents are derived from logs that only move once a second; a slow
  // timer is enough, and it costs a file read.
  const INCIDENT_REFRESH_MS = 30 * 1000;
  setInterval(loadIncidents, INCIDENT_REFRESH_MS);
  setInterval(loadSummaryTiles, SUMMARY_REFRESH_MS);

  const scenePrompt = byId("scene-prompt");
  const showScenePrompt = location => {
    scenePrompt.hidden = !location || Boolean(location.location_set);
  };
  window.addEventListener("houston:location", event => showScenePrompt(event.detail));
  showScenePrompt(window.houstonSky.location);

  window.addEventListener("resize", () => scopes.forEach(scope => scope.resizeCanvas()));
  buildRangeBar();
  buildIncidentFilter();
  loadIncidents();
  loadSummaryTiles();
  scopes.forEach(scope => scope.resizeCanvas());
  connectToTelemetryStream();
  connectToPingStream();
  selectRange(DEFAULT_RANGE_ID);
})();
