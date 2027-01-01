(() => {
  "use strict";

  const POLL_MS = 1000;
  const FETCH_RANGE = "75s";
  const GLIDE_SECONDS = 0.35; // time constant for the satellite moving to a new position
  const GLIDE_OVER_PX = 6; // a handover glides; the second by second steps are smaller than this
  const PACKET_MS = 1700; // one ping's trip across the path; the real one takes about 30 ms
  const PACKET_STEP_PX = 12; // about as far as a ping gets in one frame
  const MAX_PACKETS_PER_POLL = 2;
  const IDLE_APEX = { hops: 0.72, height: 0.088 }; // where the space hop bends while the satellite is unknown
  const NODE_RADIUS_PX = 5;
  const LABEL_DROP_PX = 26;
  const VALUE_LIFT_PX = 16;
  const DOWNLINK_BEND = 0.075; // how far the downlink bows above the ground, in Earth radii
  const SPACE_VALUE_LIFT = 0.066;
  const SPACE_VALUE_RIGHT_PX = 34;

  // Hops along the Earth's edge, in hop widths from the dish.
  const NODES = [
    { key: "machine", label: "this machine", short: "machine", at: -2 },
    { key: "router", label: "router", short: "router", at: -1 },
    { key: "dish", label: "dish", short: "dish", at: 0 },
    { key: "pop", label: "PoP", short: "PoP", at: 1.5 },
    { key: "internet", label: "internet", short: "internet", at: 2.5 },
  ];
  const HOPS = { lan: ["machine", "router"], dish: ["router", "dish"], beyond: ["pop", "internet"] };
  const ORDER = ["lan", "dish", "space", "beyond"];
  const HOP_NAMES = { lan: "machine → router", dish: "router → dish", space: "dish → PoP", beyond: "PoP → internet", unknown: "somewhere past the dish" };
  const SVG_NS = "http://www.w3.org/2000/svg";

  const segments = window.houstonSegments;
  const scene = window.houstonScene;
  const shared = (window.houstonSky = window.houstonSky || {});
  const svg = document.getElementById("path");
  const packets = document.getElementById("packets");
  const status = document.getElementById("path-status");
  if (!svg || !segments || !scene) return;
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;

  const create = (tag, attributes, parent = svg) => {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
    parent.appendChild(node);
    return node;
  };
  const set = (node, attributes) => {
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
  };
  const setText = (node, text) => {
    if (node && node.textContent !== text) node.textContent = text;
  };

  // ---- Drawing --------------------------------------------------------------

  const parts = { nodes: {}, hops: {} };
  for (const key of ORDER) {
    parts.hops[key] = {
      halo: create("path", { class: "hop-halo" }),
      line: create("path", { class: "hop is-missing" }),
    };
  }
  for (const node of NODES) {
    parts.nodes[node.key] = {
      mark: create("circle", { r: NODE_RADIUS_PX, class: "hop-node" }),
      label: create("text", { class: "hop-label", "text-anchor": "middle" }),
    };
  }
  for (const key of ORDER) {
    parts.hops[key].value = create("text", { class: "hop-value", "text-anchor": "middle" });
    parts.hops[key].note = create("text", { class: "hop-note", "text-anchor": "middle" });
  }
  // Houston's own H, two solar wings and a bus, marks the satellite you are talking to.
  const satellite = create("g", { class: "hop-satellite" });
  create("path", { d: "M-7 -8h3v16h-3zM4 -8h3v16h-3zM-7 -1.5h14v3h-14z" }, satellite);
  const satelliteName = create("text", { class: "hop-satellite-name", "text-anchor": "middle" });
  const satelliteDetail = create("text", { class: "hop-satellite-detail", "text-anchor": "middle" });

  let pointed = [];
  let states = { lan: "is-missing", dish: "is-missing", space: "is-missing", beyond: "is-missing" };
  const apex = { x: 0, y: 0, known: false, ready: false };

  const arc = (from, to) => `M${from.x} ${from.y}A${scene.layout.radius} ${scene.layout.radius} 0 0 1 ${to.x} ${to.y}`;
  const nodeAt = (key) => scene.limbAt(NODES.find((node) => node.key === key).at * scene.layout.hop);

  const goalApex = () => {
    const object = shared.servingObject ? shared.servingObject() : null;
    if (!object || !shared.location) {
      const { hop, radius } = scene.layout;
      return { ...scene.limbAt(IDLE_APEX.hops * hop, IDLE_APEX.height * radius), object: null };
    }
    return { ...scene.toScreen(shared.geo.lookToEcef(shared.location, object.az, object.el, object.range_km)), object };
  };

  const drawSpaceHop = (goal) => {
    const dish = nodeAt("dish"), pop = nodeAt("pop");
    const bend = scene.limbAt((apex.x - scene.layout.dishX + 1.5 * scene.layout.hop) / 2, DOWNLINK_BEND * scene.layout.radius);
    const d = apex.known
      ? `M${dish.x} ${dish.y}L${apex.x} ${apex.y}Q${bend.x} ${bend.y} ${pop.x} ${pop.y}`
      : `M${dish.x} ${dish.y}Q${apex.x} ${apex.y - (dish.y - apex.y)} ${pop.x} ${pop.y}`;
    for (const node of [parts.hops.space.line, parts.hops.space.halo]) node.setAttribute("d", d);
    const middle = scene.limbAt((apex.x - scene.layout.dishX + 1.5 * scene.layout.hop) / 2, SPACE_VALUE_LIFT * scene.layout.radius);
    placeValue("space", { x: middle.x + SPACE_VALUE_RIGHT_PX, y: middle.y });
    satellite.setAttribute("transform", `translate(${apex.x} ${apex.y})`);
    satellite.style.display = satelliteDetail.style.display = apex.known ? "" : "none";
    const { area } = scene.layout;
    const nameX = Math.min(Math.max(apex.x, area.left + 70), area.left + area.width - 70);
    set(satelliteName, { x: nameX, y: apex.y - (apex.known ? 34 : 4), class: `hop-satellite-name ${apex.known ? "" : "is-unknown"}` });
    set(satelliteDetail, { x: nameX, y: apex.y - 18 });
    if (goal.object) {
      setText(satelliteName, goal.object.name);
      setText(satelliteDetail, `${Math.round(goal.object.el)}° up, ${Math.round(goal.object.range_km)} km away`);
    } else {
      setText(satelliteName, satelliteStatus());
    }
  };

  const satelliteStatus = () => {
    if (scene.isHoustonStandIn) return "";
    const serving = shared.serving;
    if (!serving) return "";
    if (!serving.enabled) return "satellite tracking is off";
    const slot = shared.currentSlot();
    if (!slot) return "waiting for a satellite";
    return slot.status === "matched" ? "" : "satellite unknown this slot";
  };

  const drawGroundHops = () => {
    const { narrow } = scene.layout;
    svg.setAttribute("viewBox", `0 0 ${scene.layout.width} ${scene.layout.height}`);
    svg.classList.toggle("is-narrow", narrow);
    for (const node of NODES) {
      const at = nodeAt(node.key), part = parts.nodes[node.key];
      set(part.mark, { cx: at.x, cy: at.y });
      set(part.label, { x: at.x, y: at.y + LABEL_DROP_PX });
      setText(part.label, narrow ? node.short : node.label);
    }
    for (const [key, [from, to]] of Object.entries(HOPS)) {
      const a = nodeAt(from), b = nodeAt(to), d = arc(a, b);
      for (const node of [parts.hops[key].line, parts.hops[key].halo]) node.setAttribute("d", d);
      placeValue(key, scene.limbAt((a.x + b.x) / 2 - scene.layout.dishX, VALUE_LIFT_PX));
    }
  };

  const placeValue = (key, at) => {
    set(parts.hops[key].value, { x: at.x, y: at.y });
    set(parts.hops[key].note, { x: at.x, y: at.y - 17 });
  };

  let frame = 0, lastFrame = 0; // lastFrame is 0 when the satellite is not gliding
  const glide = (now) => {
    frame = 0;
    const goal = goalApex(), known = Boolean(goal.object);
    const away = () => Math.hypot(goal.x - apex.x, goal.y - apex.y);
    const jump = !apex.ready || reduceMotion || apex.known !== known || (!lastFrame && away() < GLIDE_OVER_PX);
    const dt = lastFrame ? Math.min((now - lastFrame) / 1000, 0.1) : 0.016;
    const ease = jump ? 1 : 1 - Math.exp(-dt / GLIDE_SECONDS);
    Object.assign(apex, { x: apex.x + (goal.x - apex.x) * ease, y: apex.y + (goal.y - apex.y) * ease, known, ready: true });
    drawSpaceHop(goal);
    lastFrame = away() > 0.3 ? now : 0;
    if (lastFrame) frame = requestAnimationFrame(glide);
  };
  const moveSatellite = () => {
    if (shared.isOnShow("dashboard") && !frame) frame = requestAnimationFrame(glide);
  };

  const redraw = () => {
    if (!scene.layout || !scene.layout.width) return;
    drawGroundHops();
    apex.ready = false;
    cancelAnimationFrame(frame);
    glide(performance.now());
  };

  // ---- Status ---------------------------------------------------------------

  const fetchJson = async (url) => {
    const response = await fetch(url, { cache: "no-store" });
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    return response.json();
  };

  const median = (values) => {
    const known = values.filter((value) => value != null).sort((a, b) => a - b);
    return known.length ? known[Math.floor(known.length / 2)] : null;
  };

  const beyondState = (all) => {
    for (const state of ["is-lost", "is-affected", "is-recent"]) {
      if (all.cloudflare === state || all.google === state) return state;
    }
    return "is-clean";
  };

  const render = (hops, telemetry) => {
    let routerIp = null;
    for (const point of hops) if (point.routerIp) routerIp = point.routerIp;
    const chain = segments.chainStatus(hops, telemetry, routerIp, Date.now());
    const hasData = chain.recent.length > 0;
    const routerPinged = chain.recent.some((point) => routerIp && point.hops[routerIp]);
    const rttOf = (ip) => median(chain.recent.map((point) => point.hops[ip] && point.hops[ip].rtt));
    const popMs = rttOf(segments.POP) ?? median(telemetry.map((sample) => sample.latency));
    const endMs = rttOf(segments.CLOUDFLARE) ?? rttOf(segments.GOOGLE);
    const values = {
      lan: routerPinged ? rttOf(routerIp) : null,
      dish: rttOf(segments.DISH),
      space: popMs,
      beyond: endMs != null && popMs != null ? Math.max(0, endMs - popMs) : null,
    };
    states = { ...chain.states, beyond: beyondState(chain.states) };
    if (!hasData) for (const key of ORDER) states[key] = "is-missing";
    if (!routerPinged) states.lan = "is-missing";

    for (const key of ORDER) {
      const part = parts.hops[key], tone = states[key] === "is-clean" ? "" : states[key];
      part.line.setAttribute("class", `hop ${states[key]} ${pointed.includes(key) ? "is-pointed" : ""}`);
      part.halo.setAttribute("class", `hop-halo ${states[key]}`);
      part.value.setAttribute("class", `hop-value ${tone}`);
      part.note.setAttribute("class", `hop-note ${tone}`);
      const value = values[key];
      setText(part.value, value == null || !hasData ? "" : `${key === "beyond" ? "+" : ""}${Math.round(value)} ms`);
      const count = chain.counts[key];
      setText(part.note, states[key] === "is-affected" ? "affected" : count ? `lost in ${count} s` : "");
    }
    setText(status, hasData ? describe(chain) : "Waiting for the first pings");
    if (status) status.className = `path-status ${hasData ? chain.tone : ""}`;
    window.dispatchEvent(new CustomEvent("houston:path", { detail: { tone: hasData ? chain.tone : "" } }));
    if (hasData) sendPackets(chain.recent, telemetry, routerIp);
  };

  const describe = (chain) => {
    if (chain.down.length) return `Breaking right now: ${chain.down.map((key) => HOP_NAMES[key]).join(", ")}`;
    if (!chain.earlier.length) return "No loss anywhere in the last minute";
    return `Lost in the last minute: ${chain.earlier.map((key) => `${chain.counts[key]} s at ${HOP_NAMES[key]}`).join(", ")}`;
  };

  let polling = false;
  const poll = async () => {
    if (polling || !shared.isOnShow("dashboard")) return;
    polling = true;
    try {
      const [hops, telemetry] = await Promise.all([fetchJson(`/hopshistory?range=${FETCH_RANGE}`), fetchJson(`/history?range=${FETCH_RANGE}`)]);
      render(
        (hops.samples || []).map((sample) => segments.normalizeHop(sample, Math.max(1000, hops.bucket_width_ms || 0))),
        (telemetry.samples || []).map(segments.normalizeTel),
      );
    } catch (error) {
      console.warn("path poll failed", error);
    } finally {
      polling = false;
    }
  };

  // ---- Packets --------------------------------------------------------------
  // One dot per real ping to 1.1.1.1. A lost one stops at the hop that lost it.

  let lastPacketAt = 0;
  const sendPackets = (hops, telemetry, routerIp) => {
    const fresh = hops.filter((point) => point.t > lastPacketAt && point.hops[segments.CLOUDFLARE]).slice(-MAX_PACKETS_PER_POLL);
    if (!fresh.length) return;
    lastPacketAt = fresh[fresh.length - 1].t;
    fresh.forEach((point, index) => {
      const lost = segments.lostAt(point, segments.CLOUDFLARE);
      setTimeout(() => launch(lost ? segments.classify(point, telemetry, routerIp) : null), index * POLL_MS / 2);
    });
  };

  // Points along a hop, one for every few pixels. They are kept until the hop is drawn in another place.
  const kept = new Map();
  const pointsOf = (key) => {
    const { line } = parts.hops[key], d = line.getAttribute("d");
    if (!kept.has(key) || kept.get(key).d !== d) {
      const length = line.getTotalLength(), steps = Math.ceil(length / PACKET_STEP_PX);
      kept.set(key, { d, points: Array.from({ length: steps }, (_, step) => line.getPointAtLength((length * step) / steps)) });
    }
    return kept.get(key).points;
  };

  // Made of many small moves instead of an offset-path, because the browser can run those without drawing the page again.
  const launch = (lostHop) => {
    if (reduceMotion || document.hidden || document.documentElement.dataset.page !== "dashboard" || !apex.ready || !packets.animate) return;
    const hops = ORDER.map(pointsOf), points = hops.flat();
    let stop = points.length;
    if (lostHop) {
      // Lost past the dish with no word from the PoP: it stops at the PoP, between the two suspects.
      const index = ORDER.indexOf(lostHop), last = index < 0 ? ORDER.indexOf("beyond") : index;
      stop = hops.slice(0, last).flat().length + (index < 0 ? 1 : Math.ceil(hops[index].length / 2));
    }
    const moves = points.slice(0, stop).map(({ x, y }) => ({ transform: `translate(${x}px, ${y}px)` }));
    const timing = { duration: (PACKET_MS * stop) / points.length, fill: "forwards" };
    const packet = document.createElement("i");
    packet.className = "packet";
    packets.append(packet);
    packet.animate([{ opacity: 0 }, { opacity: 1, offset: 0.08 }, { opacity: 1, offset: 0.92 }, { opacity: lostHop ? 1 : 0 }], timing);
    packet.animate(moves, timing).onfinish = () => {
      if (!lostHop) return packet.remove();
      packet.classList.add("is-gone");
      setTimeout(() => packet.remove(), 900);
    };
  };

  // Lets the incident list point at the part of the path it blames.
  window.addEventListener("houston:point", (event) => {
    pointed = event.detail || [];
    svg.classList.toggle("is-pointing", pointed.length > 0);
    for (const key of ORDER) parts.hops[key].line.classList.toggle("is-pointed", pointed.includes(key));
  });
  window.addEventListener("houston:scene", redraw);
  for (const kind of ["sky", "serving", "location"]) window.addEventListener(`houston:${kind}`, moveSatellite);
  document.addEventListener("visibilitychange", poll);
  window.addEventListener("houston:page", poll);

  // What descent.js needs to turn this path into the chain on the diagnostics page.
  window.houstonPath = {
    svg,
    ...parts,
    satellite: { at: () => ({ x: apex.x, y: apex.y, known: apex.known }), name: satelliteName, detail: satelliteDetail },
  };
  redraw();
  poll();
  setInterval(poll, POLL_MS);
})();
