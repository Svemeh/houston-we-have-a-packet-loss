(() => {
  "use strict";

  const DISH = "192.168.100.1";
  const CLOUDFLARE = "1.1.1.1";
  const GOOGLE = "8.8.8.8";
  const POP = "pop";
  const KNOWN_TARGETS = new Set([DISH, POP, CLOUDFLARE, GOOGLE]);
  const SPACE_STATES = new Set(["DEGRADED", "OBSTRUCTED", "NO SIGNAL"]);
  const DISH_REPORT_BEFORE_MS = 1000;
  const DISH_REPORT_AFTER_MS = 5000;
  const NOW_WINDOW_MS = 5000;
  const CHAIN_WINDOW_MS = 60 * 1000;
  const CHAIN_KEYS = ["lan", "dish", "space", "cloudflare", "google"];
  const UPSTREAM_OF = { lan: [], dish: ["lan"], space: ["lan", "dish"], cloudflare: ["lan", "dish", "space"], google: ["lan", "dish", "space"] };

  const SEGMENTS = {
    lan: { label: "machine → router", color: "--chart-latency" },
    dish: { label: "router → dish", color: "--chart-packet-loss" },
    space: { label: "dish → PoP", color: "--chart-download" },
    beyond: { label: "internet ping lost, PoP answered", color: "--chart-upload" },
    unknown: { label: "unknown", color: "--label" },
  };

  const normalizeHop = (sample, widthMs) => {
    const hops = {};
    let routerIp = null;
    for (const [ip, value] of Object.entries(sample.hops || {})) {
      const lost = value.dropped != null ? value.dropped : typeof value.lost === "boolean" ? (value.lost ? 1 : 0) : value.lost || 0;
      const sent = value.sent == null ? 1 : value.sent;
      const lossSeconds = value.loss_seconds != null ? value.loss_seconds : lost > 0 ? 1 : 0;
      const popUp = value.lost_pop_up != null ? value.lost_pop_up : lost > 0 && value.pop_answered === true ? 1 : 0;
      const popDown = value.lost_pop_down != null ? value.lost_pop_down : lost > 0 && value.pop_answered === false ? 1 : 0;
      const pairs = value.pairs != null ? value.pairs : value.pop_answered != null ? 1 : 0;
      const pairPopLost = value.pair_pop_lost != null ? value.pair_pop_lost : value.pop_answered === false ? 1 : 0;
      hops[ip] = { rtt: lost >= sent ? null : value.rtt_ms, sent, lost, lossSeconds, popUp, popDown, pairs, pairPopLost };
      if (!KNOWN_TARGETS.has(ip)) routerIp = ip;
    }
    return { t: Date.parse(sample.timestamp), w: widthMs, hops, routerIp };
  };

  const normalizeTel = (sample) => ({
    t: Date.parse(sample.timestamp),
    latency: sample.link_state === "OFFLINE" ? null : sample.latency_ms,
    drop: sample.drop_rate_fraction || 0,
    linkState: sample.link_state,
  });

  const firstIndexAtOrAfter = (points, t) => {
    let low = 0, high = points.length;
    while (low < high) {
      const mid = (low + high) >> 1;
      if (points[mid].t < t) low = mid + 1;
      else high = mid;
    }
    return low;
  };

  const dishSawDrop = (sample) => sample.drop > 0 || SPACE_STATES.has(sample.linkState);

  const lostAt = (point, ip) => Boolean(ip && point.hops[ip] && point.hops[ip].lost > 0);
  const lostAll = (point, ip) => Boolean(ip && point.hops[ip] && point.hops[ip].lost >= point.hops[ip].sent);

  const classify = (point, tel, routerIp) => {
    if (lostAt(point, routerIp)) return "lan";
    if (lostAt(point, DISH)) return "dish";
    const upstream = [CLOUDFLARE, GOOGLE].filter((ip) => lostAt(point, ip));
    if (upstream.some((ip) => point.hops[ip].popDown > 0)) return "space";
    if (upstream.some((ip) => point.hops[ip].popUp > 0)) return "beyond";
    if (lostAt(point, POP)) return "space";
    if (upstream.length) return "unknown";
    return null;
  };

  const dishOnlyDrops = (tel, hops, start, telWidthMs, routerIp) => {
    const losses = hops.filter((point) => point.t >= start - DISH_REPORT_AFTER_MS && classify(point, tel, routerIp));
    return tel.filter((sample) => {
      if (sample.t < start || !dishSawDrop(sample)) return false;
      const index = firstIndexAtOrAfter(losses, sample.t - DISH_REPORT_AFTER_MS - telWidthMs);
      return !(index < losses.length && losses[index].t <= sample.t + DISH_REPORT_BEFORE_MS);
    });
  };

  const chainStatus = (hops, tel, routerIp, now) => {
    const since = now - CHAIN_WINDOW_MS;
    const recent = hops.slice(firstIndexAtOrAfter(hops, since));
    const times = { lan: [], dish: [], space: [], cloudflare: [], google: [], unknown: [] };
    const failingHop = { lan: routerIp, dish: DISH };
    for (const point of recent) {
      const segment = classify(point, tel, routerIp);
      if (segment === "beyond") {
        if (lostAt(point, CLOUDFLARE)) times.cloudflare.push({ t: point.t, full: lostAll(point, CLOUDFLARE) });
        if (lostAt(point, GOOGLE)) times.google.push({ t: point.t, full: lostAll(point, GOOGLE) });
      } else if (segment === "unknown") {
        times.unknown.push({ t: point.t, full: false });
      } else if (segment === "space") {
        const ip = lostAt(point, POP) ? POP : lostAt(point, CLOUDFLARE) ? CLOUDFLARE : GOOGLE;
        times.space.push({ t: point.t, full: lostAll(point, ip) });
      } else if (segment) {
        times[segment].push({ t: point.t, full: lostAll(point, failingHop[segment]) });
      }
    }
    for (const sample of dishOnlyDrops(tel, hops, since, 1000, routerIp)) times.space.push({ t: sample.t, full: false });

    const counts = {}, full = {}, states = {};
    const downNow = (key) => times[key].some((entry) => entry.t >= now - NOW_WINDOW_MS);
    for (const key of CHAIN_KEYS) {
      counts[key] = times[key].length;
      full[key] = times[key].filter((entry) => entry.full).length;
      if (downNow(key)) states[key] = "is-lost";
      else if (UPSTREAM_OF[key].some(downNow)) states[key] = "is-affected";
      else if (counts[key]) states[key] = "is-recent";
      else states[key] = "is-clean";
    }
    counts.beyond = counts.cloudflare + counts.google;
    counts.unknown = times.unknown.length;
    const unknownNow = times.unknown.some((entry) => entry.t >= now - NOW_WINDOW_MS);
    full.beyond = full.cloudflare + full.google;
    const beyondState = [states.cloudflare, states.google].includes("is-lost") ? "is-lost" : counts.beyond && !UPSTREAM_OF.cloudflare.some(downNow) ? "is-recent" : "is-clean";
    const unknownState = unknownNow ? "is-lost" : counts.unknown ? "is-recent" : "is-clean";
    const summary = [["lan", states.lan], ["dish", states.dish], ["space", states.space], ["beyond", beyondState], ["unknown", unknownState]];
    const down = summary.filter(([, state]) => state === "is-lost").map(([key]) => key);
    const earlier = summary.filter(([key, state]) => state === "is-recent" && counts[key]).map(([key]) => key);

    let text = "last 60 s: clean", tone = "";
    if (down.length) {
      text = `down now: ${down.map((key) => SEGMENTS[key].label).join(", ")}`;
      tone = "is-lost";
    } else if (earlier.length) {
      text = `last 60 s: loss in ${earlier.map((key) => `${SEGMENTS[key].label} (${counts[key]} s)`).join(", ")}`;
      tone = "is-recent";
    }
    return { recent, counts, full, states, down, earlier, text, tone };
  };

  window.houstonSegments = {
    DISH, CLOUDFLARE, GOOGLE, POP, SPACE_STATES, SEGMENTS, DISH_REPORT_AFTER_MS, NOW_WINDOW_MS, CHAIN_WINDOW_MS,
    normalizeHop, normalizeTel, firstIndexAtOrAfter, dishSawDrop, lostAt, classify, dishOnlyDrops, chainStatus,
  };
})();
