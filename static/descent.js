(() => {
  "use strict";

  // Opens the diagnostics without leaving the dashboard. The path on the Earth's edge is the anchor: it moves and
  // reshapes into the chain on the diagnostics page, while the Earth under it fades to a thin line.
  const DESCENT_MS = 1400;
  // What happens when, as shares of the descent. The way back runs through them in reverse.
  const TRAVEL = [0.03, 0.96]; // the path moves and changes shape
  const EARTH = [0.04, 0.62]; // the Earth fades out
  const OLD_TEXT = [0.06, 0.4]; // texts that only the dashboard has fade out
  const NEW_TEXT = [0.45, 0.85]; // texts that only the diagnostics have fade in
  const ARRIVE = 0.36; // the diagnostics' panels come in
  const PANELS_RETURN = 0.68; // the dashboard's panels are back from here
  const NAME_ASIDE = [0.04, 0.5]; // the satellite's name moves aside first, then down beside it
  const NAME_DOWN = [0.45, 0.9];
  const CURVE_POINTS = 40; // per hop
  const EDGE_GLOW = "#5c9fdc"; // the Earth's edge before it is a thin line
  const SATELLITE_MARK = { d: "M-7 -8h3v16h-3zM4 -8h3v16h-3zM-7 -1.5h14v3h-14z", width: 14, height: 16, chainWidth: 16, chainHeight: 18 };
  const SCRIPTS = ["/diagnostics.js", "/handovers.js"];
  const SVG_NS = "http://www.w3.org/2000/svg";

  // Which part of the path becomes which part of the chain. "internet" splits into the two addresses behind it.
  const HOPS = [["lan", "lan"], ["dish", "dish"], ["space", "space"], ["beyond", "cloudflare"], ["beyond", "google"]];
  const NODES = [["machine", "mac"], ["router", "router"], ["dish", "dish"], ["pop", "pop"], ["internet", "cloudflare"], ["internet", "google"]];
  const SAME_READING = new Set(["lan", "dish", "cloudflare"]); // the same number on both pages

  const root = document.documentElement;
  const hero = document.getElementById("hero");
  const topbar = hero && hero.querySelector(".topbar");
  const pages = window.houstonPages;
  const shared = window.houstonSky;
  const scene = window.houstonScene;
  const path = window.houstonPath;
  if (!pages || !path) return;
  const { share, soften } = pages;
  const earth = document.querySelectorAll(".scene canvas");

  let main = null;
  let chain = null;
  let svg = null;
  let moving = [];
  let turns = 0; // counts changes of direction, so a slow start can tell it is out of date

  // ---- Shapes ----------------------------------------------------------------
  // Every point is kept as a turn along the ground and a height over it, so what stands on the Earth's edge stays on it.

  const mix = (from, to, t) => from + (to - from) * t;
  const toGround = (at, ground) => {
    const dx = at.x - ground.x, dy = ground.y - at.y;
    return { turn: Math.atan2(dx, dy), height: Math.hypot(dx, dy) / ground.radius };
  };
  const between = (from, to, view) => {
    const a = toGround(from, view.from), b = toGround(to, view.to);
    const turn = mix(a.turn, b.turn, view.t), reach = mix(a.height, b.height, view.t) * view.ground.radius;
    return { x: view.ground.x + reach * Math.sin(turn), y: view.ground.y - reach * Math.cos(turn) };
  };

  // Points along a line. With a corner, half of them go on each side of it, so a corner meets a corner.
  const sampled = new WeakMap();
  const sample = (line, corner) => {
    const d = line.getAttribute("d"), known = sampled.get(line);
    if (known && known.d === d) return known.points;
    const total = line.getTotalLength(), points = [];
    for (let i = 0; i <= CURVE_POINTS; i++) {
      const t = i / CURVE_POINTS;
      let length = t * total;
      if (corner) length = t < 0.5 ? 2 * t * corner : corner + (2 * t - 1) * (total - corner);
      points.push(line.getPointAtLength(length));
    }
    sampled.set(line, { d, points });
    return points;
  };

  const position = (node) => ({ x: Number(node.getAttribute("x")), y: Number(node.getAttribute("y")) });
  const centre = (node) => ({ x: Number(node.getAttribute("cx")), y: Number(node.getAttribute("cy")) });
  const shifted = (at, by, from, scale) => ({ x: at.x + (by.x - from.x) * scale, y: at.y + (by.y - from.y) * scale });

  // Browsers draw a panel on whole pixels; this is how far they nudge it.
  const toPixel = (px) => Math.round(px * window.devicePixelRatio) / window.devicePixelRatio - px;

  // The chain's drawing is scaled to fit its panel; this gives its place and scale in the hero's pixels.
  const look = (t) => {
    const box = hero.getBoundingClientRect(), chainBox = chain.svg.getBoundingClientRect(), matrix = chain.svg.getScreenCTM();
    const scale = matrix.a, left = matrix.e - box.left + toPixel(chainBox.left), top = matrix.f - box.top + toPixel(chainBox.top);
    const place = ({ x, y }) => ({ x: x * scale + left, y: y * scale + top });
    const from = scene.view();
    const to = { ...place({ x: chain.limb.x, y: chain.limb.top + chain.limb.radius }), radius: chain.limb.radius * scale };
    const ground = { x: mix(from.x, to.x, t), y: mix(from.y, to.y, t), radius: mix(from.radius, to.radius, t) };
    return { t, from, to, ground, place, scale, width: box.width, left: box.left };
  };

  // ---- Drawing ---------------------------------------------------------------

  const create = (tag, attributes, parent = svg) => {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
    parent.appendChild(node);
    return node;
  };
  const pixels = (node, property) => parseFloat(getComputedStyle(node)[property]) || 0;
  const blend = (from, to, t) => `color-mix(in srgb, ${to} ${100 * t}%, ${from})`;

  const addGround = () => {
    const line = create("path", { class: "chain-limb" });
    moving.push((view, progress) => {
      const edge = (x, ground) => Math.asin(Math.min(1, Math.max(-1, (x - ground.x) / ground.radius)));
      const ends = [[0, chain.limb.from], [view.width, chain.limb.to]].map(([x, chainX]) => {
        const turn = mix(edge(x, view.from), edge(view.place({ x: chainX, y: 0 }).x, view.to), view.t);
        return `${view.ground.x + view.ground.radius * Math.sin(turn)} ${view.ground.y - view.ground.radius * Math.cos(turn)}`;
      });
      line.setAttribute("d", `M${ends[0]}A${view.ground.radius} ${view.ground.radius} 0 0 1 ${ends[1]}`);
      line.style.stroke = blend(EDGE_GLOW, "var(--line-strong)", view.t);
      line.style.strokeWidth = `${view.scale}px`;
      line.style.opacity = share(progress, EARTH);
    });
  };

  const addHop = (from, to, isSecond) => {
    const old = path.hops[from], next = chain.hops[to];
    const halo = create("path", { class: "hop-halo" }), line = create("path", {});
    const cornerOf = (hop, mark) => {
      if (from !== "space" || !mark) return 0;
      const start = hop.getPointAtLength(0);
      return Math.hypot(mark.x - start.x, mark.y - start.y);
    };
    moving.push((view, progress) => {
      const mark = path.satellite.at();
      const before = sample(old.line, mark.known ? cornerOf(old.line, mark) : from === "space" && old.line.getTotalLength() / 2);
      const after = sample(next.path, cornerOf(next.path, chain.satellite.at));
      const points = before.map((point, i) => between(point, view.place(after[i]), view));
      const d = `M${points.map(({ x, y }) => `${x.toFixed(2)} ${y.toFixed(2)}`).join("L")}`;
      line.setAttribute("d", d);
      halo.setAttribute("d", d);
      line.setAttribute("class", progress < 0.5 ? old.line.getAttribute("class") : next.path.getAttribute("class"));
      line.style.strokeWidth = `${mix(pixels(old.line, "strokeWidth"), pixels(next.path, "strokeWidth") * view.scale, view.t)}px`;
      halo.setAttribute("class", old.halo.getAttribute("class"));
      halo.style.opacity = isSecond ? 0 : 1 - share(progress, OLD_TEXT);
    });
  };

  const addNode = (from, to) => {
    const old = path.nodes[from].mark, next = chain.nodes[to].mark, mark = create("circle", { class: "hop-node" });
    moving.push((view) => {
      const at = between(centre(old), view.place(centre(next)), view);
      mark.setAttribute("cx", at.x);
      mark.setAttribute("cy", at.y);
      mark.setAttribute("r", mix(Number(old.getAttribute("r")), Number(next.getAttribute("r")) * view.scale, view.t));
      mark.style.strokeWidth = `${mix(2, 2 * view.scale, view.t)}px`;
      mark.style.fill = blend("var(--space)", "var(--surface)", view.t);
    });
  };

  // One text on its way. old and next are the texts it starts and ends as; with only one of them it fades.
  const addText = ({ old, next, from, to }) => {
    const text = create("text", {}), only = old || next;
    text.setAttribute("text-anchor", only.getAttribute("text-anchor"));
    moving.push((view, progress) => {
      const shown = (progress < 0.5 ? old : next) || only, at = between(from(view), to(view), view);
      if (text.textContent !== shown.textContent) text.textContent = shown.textContent;
      text.setAttribute("class", shown.getAttribute("class"));
      text.setAttribute("x", at.x);
      text.setAttribute("y", at.y);
      const size = old && pixels(old, "fontSize"), nextSize = next && pixels(next, "fontSize") * view.scale;
      text.style.fontSize = `${mix(size || nextSize, nextSize || size, view.t)}px`;
      text.style.strokeOpacity = 1 - view.t;
      if (!next) text.style.opacity = 1 - share(progress, OLD_TEXT);
      if (!old) text.style.opacity = share(progress, NEW_TEXT);
    });
  };

  const addReading = (from, to, isSecond) => {
    const old = path.hops[from], next = chain.hops[to];
    const start = () => position(old.value), end = (view) => view.place(position(next.rtt));
    if (SAME_READING.has(to)) {
      addText({ old: old.value, next: next.rtt, from: start, to: end });
    } else {
      if (!isSecond) addText({ old: old.value, from: start, to: end });
      addText({ next: next.rtt, from: start, to: end });
    }
    // The notes keep their distance to the number.
    if (!isSecond) addText({ old: old.note, from: () => position(old.note), to: (view) => shifted(end(view), position(old.note), start(), 1) });
    addText({ next: next.loss, from: (view) => shifted(start(), position(next.loss), position(next.rtt), view.scale), to: (view) => view.place(position(next.loss)) });
  };

  const addLabel = (from, to, isSecond) => {
    const old = path.nodes[from].label, next = chain.nodes[to].label;
    const start = () => position(old), end = (view) => view.place(position(next));
    if (old.textContent === next.textContent) return addText({ old, next, from: start, to: end });
    if (!isSecond) addText({ old, from: start, to: end });
    addText({ next, from: start, to: end });
  };

  const addSatellite = () => {
    const { width, height, chainWidth, chainHeight, d } = SATELLITE_MARK;
    const mark = create("path", { class: "hop-satellite", d });
    const name = create("text", { "text-anchor": "start" }), title = create("tspan", {}, name), note = create("tspan", { class: "chain-note" }, name);
    moving.push((view, progress) => {
      const old = path.satellite, next = chain.satellite, start = old.at(), end = view.place(next.at);
      const at = between(start, end, view);
      const wide = mix(1, (chainWidth / width) * view.scale, view.t), tall = mix(1, (chainHeight / height) * view.scale, view.t);
      mark.setAttribute("transform", `translate(${at.x} ${at.y}) scale(${wide} ${tall})`);
      mark.style.strokeWidth = `${mix(3, (4 * view.scale) / wide, view.t)}px`;
      mark.style.stroke = blend("rgba(5, 10, 18, 0.9)", "var(--surface)", view.t);
      mark.style.opacity = start.known ? 1 : share(progress, NEW_TEXT);

      // The name sits over the satellite on the dashboard and beside it in the chain.
      const shown = progress < 0.5 && old.name.textContent ? old.name : next.name;
      const over = position(old.name), beside = view.place(position(next.line));
      const aside = mix(over.x - old.name.getComputedTextLength() / 2 - start.x, beside.x - end.x, soften(share(progress, NAME_ASIDE)));
      const down = mix(over.y - start.y, beside.y - end.y, soften(share(progress, NAME_DOWN)));
      if (title.textContent !== shown.textContent) title.textContent = shown.textContent;
      if (note.textContent !== next.note.textContent) note.textContent = next.note.textContent;
      title.setAttribute("class", start.known ? "chain-value is-satellite" : "chain-note");
      if (progress >= 0.5) title.setAttribute("class", next.name.getAttribute("class"));
      note.setAttribute("dx", 8 * view.scale);
      note.style.fillOpacity = share(progress, NEW_TEXT);
      name.setAttribute("x", at.x + aside);
      name.setAttribute("y", at.y + down);
      const from = getComputedStyle(old.name), size = pixels(next.name, "fontSize") * view.scale;
      name.style.opacity = old.name.textContent ? 1 : share(progress, NEW_TEXT);
      name.style.strokeOpacity = 1 - view.t;
      title.style.fontSize = `${mix(parseFloat(from.fontSize), size, view.t)}px`;
      title.style.fontWeight = mix(Number(from.fontWeight), 400, view.t);
      note.style.fontSize = `${size}px`;
    });
    addText({ old: path.satellite.detail, from: () => position(path.satellite.detail), to: (view) => shifted(view.place(chain.satellite.at), position(path.satellite.detail), path.satellite.at(), 1) });
  };

  const build = () => {
    svg = document.createElementNS(SVG_NS, "svg");
    svg.setAttribute("class", "descent");
    svg.setAttribute("aria-hidden", "true");
    const seen = new Set();
    const isSecond = (kind, key) => seen.has(kind + key) || !seen.add(kind + key);
    addGround();
    for (const [from, to] of HOPS) addHop(from, to, isSecond("hop", from));
    for (const [from, to] of NODES) addNode(from, to);
    for (const [from, to] of HOPS) addReading(from, to, isSecond("reading", from));
    for (const [from, to] of NODES) addLabel(from, to, isSecond("label", from));
    addSatellite();
    hero.appendChild(svg);
  };

  const draw = (progress) => {
    const view = look(soften(share(progress, TRAVEL)));
    for (const move of moving) move(view, progress);

    // A narrow screen cuts the chain off at its panel's edges.
    const panel = chain.svg.parentElement.getBoundingClientRect();
    const cut = [view.left + view.width - panel.right, panel.left - view.left].map((px) => `${px * view.t}px`);
    svg.style.clipPath = `inset(0 ${cut[0]} 0 ${cut[1]})`;

    const zoom = view.ground.radius / view.from.radius;
    for (const canvas of earth) {
      canvas.style.opacity = 1 - share(progress, EARTH);
      canvas.style.transform = `translate(${view.ground.x - view.from.x * zoom}px, ${view.ground.y - view.from.y * zoom}px) scale(${zoom})`;
    }
  };

  // ---- There and back --------------------------------------------------------

  const track = pages.track(DESCENT_MS, (progress) => {
    draw(progress);
    root.classList.toggle("to-diagnostics", track.forward || progress > PANELS_RETURN);
    root.classList.toggle("diagnostics-in", track.forward && progress > ARRIVE);
    if (track.forward && progress === 1) arrive();
    else if (!track.forward && progress === 0) finish();
  });

  const load = async () => {
    const page = await pages.fetchPage("/diagnostics");
    const embedded = document.importNode(page.querySelector(".diag-layout"), true);
    embedded.classList.add("is-embedded");
    embedded.inert = true;
    topbar.appendChild(document.importNode(page.getElementById("diag-range"), true)).inert = true;
    hero.appendChild(embedded);
    main = embedded;
    for (const src of SCRIPTS) await pages.loadScript(src);
    chain = window.houstonChain;
    build();
  };

  const setInert = (inert) => {
    main.inert = inert;
    topbar.querySelector(".range-bar").inert = inert;
  };

  const arrive = () => {
    root.classList.remove("is-moving", "is-descending");
    root.classList.add("is-diagnostics");
    setInert(false);
  };

  const finish = () => {
    root.classList.remove("is-moving", "is-descending", "to-diagnostics", "diagnostics-in");
    for (const canvas of earth) canvas.style.opacity = canvas.style.transform = "";
    if (main) main.classList.remove("is-shown");
    scene.release();
    pages.done();
  };

  const go = async () => {
    const turn = ++turns;
    track.forward = true;
    if (track.progress === 0) {
      await pages.goToTop(() => root.classList.add("to-diagnostics"));
      if (turn !== turns) return;
      root.classList.add("is-moving", "to-diagnostics");
      if (!(await pages.ready("/diagnostics")) || turn !== turns) return;
      main.style.setProperty("--bar", `${topbar.getBoundingClientRect().height}px`);
      main.classList.add("is-shown");
      root.classList.add("is-descending");
      scene.hold();
    }
    shared.publish("page", "diagnostics");
    draw(track.progress);
    track.start();
  };

  const back = async () => {
    const turn = ++turns;
    track.forward = false;
    shared.publish("page", "dashboard");
    if (track.progress === 0) return finish();
    if (root.classList.contains("is-diagnostics")) {
      await pages.goToTop();
      if (turn !== turns) return;
      setInert(true);
      root.classList.remove("is-diagnostics", "diagnostics-in");
      root.classList.add("is-moving", "is-descending");
      main.style.setProperty("--bar", `${topbar.getBoundingClientRect().height}px`);
      scene.refresh();
      draw(track.progress);
    }
    track.start();
  };

  pages.add("/diagnostics", { load, go, back });
})();
