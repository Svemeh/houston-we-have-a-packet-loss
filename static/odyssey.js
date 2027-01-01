(() => {
  "use strict";

  // Flies Apollo 13 on the dish's uptime: one lap to the Moon and back every 142:54:41.
  // Times are ground elapsed time from NASA SP-4029 and the Apollo 13 Review Board report.
  const at = (hours, minutes, seconds = 0) => hours * 3600 + minutes * 60 + seconds;
  const SPLASHDOWN_S = at(142, 54, 41);
  const TRANSLUNAR_S = at(2, 41, 47);
  const BEHIND_MOON_S = [at(77, 8, 35), at(77, 33, 10)];
  const TELEMETRY_LOST_S = [at(55, 54, 53.555), at(55, 54, 55.35)]; // the first Houston packet loss
  const MILESTONES = [
    [0, "climbing away from pad 39A"],
    [at(0, 12, 40), "in Earth orbit"],
    [TRANSLUNAR_S, "on its way to the Moon"],
    [at(3, 19, 9), "docked with Aquarius and coasting to the Moon"],
    [at(30, 40, 50), "off the free-return path, aiming for Fra Mauro"],
    [at(55, 14), "giving a TV tour of Aquarius"],
    [TELEMETRY_LOST_S[0], "telemetry lost"],
    [TELEMETRY_LOST_S[1], "telemetry back after 1.8 s, one oxygen tank gone"],
    [at(58, 40), "shut down, with Aquarius as the lifeboat"],
    [at(61, 29, 43), "burning for the free-return path"],
    [at(61, 30, 18), "back on the free-return path"],
    [BEHIND_MOON_S[0], "behind the Moon, out of contact"],
    [BEHIND_MOON_S[1], "in contact again and on the way home"],
    [at(79, 27, 39), "burning to get home sooner"],
    [at(79, 32, 3), "coasting home on Aquarius"],
    [at(138, 1, 48), "rid of the damaged service module"],
    [at(141, 30), "saying goodbye to Aquarius"],
    [at(142, 40, 46), "coming in through the atmosphere"],
  ];

  const MOON_X_HOPS = 1.95; // right of the dish, in hop widths
  const MOON_RADIUS_PX = 24;
  const MOON_TOP_GAP_PX = 122; // from the top of the hero to the Moon's centre
  const LOOP_GAP_PX = 17; // the path's distance from the Moon as it swings around
  const LEAVES_HOPS = -0.76; // where the path leaves and meets the Earth's edge
  const RETURNS_HOPS = 2.95;
  const MIN_AREA_HEIGHT_PX = 150;
  const MIN_STEP_PX = 0.2; // the craft covers a pixel in some minutes
  const NEW_MOON_MS = Date.UTC(2000, 0, 6, 18, 14);
  const LUNAR_MONTH_MS = 29.530588853 * 86400000;
  const SVG_NS = "http://www.w3.org/2000/svg";

  const scene = window.houstonScene;
  const svg = document.getElementById("odyssey");
  const line = document.getElementById("apollo-line");
  if (!svg || !scene) return;

  const create = (tag, attributes, parent = svg) => {
    const node = document.createElementNS(SVG_NS, tag);
    for (const [key, value] of Object.entries(attributes)) node.setAttribute(key, value);
    parent.appendChild(node);
    return node;
  };
  const course = create("path", { class: "course" });
  const flown = create("path", { class: "course is-flown" });
  const moon = create("g", { class: "moon" });
  create("circle", { r: MOON_RADIUS_PX, class: "moon-dark" }, moon);
  const moonLit = create("path", { class: "moon-lit" }, moon);
  for (const [x, y, r] of [[-7, -8, 6], [4, -9, 4], [-12, 2, 5], [8, 1, 3.5], [-3, 11, 2.5]]) create("circle", { cx: x, cy: y, r, class: "moon-mare" }, moon);
  // Odyssey and Aquarius docked: engine bell, service module, command module, lunar module.
  const craft = create("g", { class: "craft" });
  create("path", { d: "M-17 -4L-12 -2V2L-17 4ZM-12 -4.5H1V4.5H-12ZM1 -4.5L7 -1.6V1.6L1 4.5Z" }, craft);
  create("path", { d: "M8 -4H12L14 -2V2L12 4H8ZM14 -5H18V5H14ZM18 -5L21 -8M18 5L21 8M-9 4.5V8M-11 8H-7", class: "craft-lines" }, craft);
  const craftName = create("text", { class: "craft-name" });

  let uptime = null;
  let length = 0;
  let flownPx = null; // how far along the course the craft is drawn

  const drawMoon = (x, y) => {
    moon.setAttribute("transform", `translate(${x} ${y})`);
    const phase = (((Date.now() - NEW_MOON_MS) / LUNAR_MONTH_MS) % 1 + 1) % 1;
    const waxing = phase < 0.5, r = MOON_RADIUS_PX;
    const bulge = Math.cos(2 * Math.PI * phase) * r; // edge of the lit side at the equator
    const outer = waxing ? 1 : 0, inner = (bulge > 0) === waxing ? 0 : 1;
    moonLit.setAttribute("d", `M0 ${-r}A${r} ${r} 0 0 ${outer} 0 ${r}A${Math.abs(bulge)} ${r} 0 0 ${inner} 0 ${-r}Z`);
  };

  // A figure eight: under the Moon, around its far side and back across the way out.
  const drawCourse = () => {
    if (!scene.layout || !scene.layout.width) return;
    const { hop, dishX, narrow, area } = scene.layout;
    const hide = narrow || area.height < MIN_AREA_HEIGHT_PX;
    svg.style.display = hide ? "none" : "";
    if (hide) return;
    svg.setAttribute("viewBox", `0 0 ${scene.layout.width} ${scene.layout.height}`);
    const x = dishX + MOON_X_HOPS * hop, y = MOON_TOP_GAP_PX, around = MOON_RADIUS_PX + LOOP_GAP_PX, k = around * Math.SQRT1_2;
    const from = scene.limbAt(LEAVES_HOPS * hop), to = scene.limbAt(RETURNS_HOPS * hop);
    const rise = from.y - y, fall = to.y - y;
    const d = `M${from.x} ${from.y}C${from.x + hop * 0.12} ${from.y - rise * 0.72} ${x + k - hop * 0.9} ${y + k + hop * 0.72} ${x + k} ${y + k}`
      + `A${around} ${around} 0 1 0 ${x - k} ${y + k}`
      + `C${x - k + hop * 0.42} ${y + k + hop * 0.42} ${to.x - hop * 0.06} ${to.y - fall * 0.5} ${to.x} ${to.y}`;
    course.setAttribute("d", d);
    flown.setAttribute("d", d);
    length = course.getTotalLength();
    flownPx = null;
    drawMoon(x, y);
    place();
  };

  // Share of the course flown; the craft slows on the way out and speeds up coming home.
  const progress = (elapsed) => {
    const moonAt = (BEHIND_MOON_S[0] + BEHIND_MOON_S[1]) / 2;
    if (elapsed <= TRANSLUNAR_S) return 0.004;
    if (elapsed <= moonAt) return 0.5 * ((elapsed - TRANSLUNAR_S) / (moonAt - TRANSLUNAR_S)) ** (2 / 3);
    return 1 - 0.5 * ((SPLASHDOWN_S - elapsed) / (SPLASHDOWN_S - moonAt)) ** (2 / 3);
  };

  const within = (elapsed, [from, to]) => elapsed >= from && elapsed < to;
  const pad = (value, digits = 2) => String(value).padStart(digits, "0");

  const place = () => {
    const known = uptime != null;
    craft.style.display = craftName.style.display = flown.style.display = known ? "" : "none";
    if (!known && line) line.textContent = "";
    if (!known) return;
    const elapsed = uptime % SPLASHDOWN_S, lap = Math.floor(uptime / SPLASHDOWN_S) + 1;
    const milestone = MILESTONES.filter(([time]) => time <= elapsed).pop()[1];
    if (line) {
      const clock = `${pad(Math.floor(elapsed / 3600), 3)}:${pad(Math.floor(elapsed / 60) % 60)}`;
      const text = `Apollo 13 at ${clock}${lap > 1 ? `, lap ${lap}` : ""}, ${milestone}`;
      if (line.textContent !== text) line.textContent = text;
    }
    craft.classList.toggle("is-silent", within(elapsed, BEHIND_MOON_S));
    craft.classList.toggle("is-lost", within(elapsed, TELEMETRY_LOST_S));
    const px = progress(elapsed) * length;
    if (!length || (flownPx !== null && Math.abs(px - flownPx) < MIN_STEP_PX)) return;
    flownPx = px;
    const here = course.getPointAtLength(px);
    const before = course.getPointAtLength(Math.max(0, px - 1)), after = course.getPointAtLength(Math.min(length, px + 1));
    const heading = (Math.atan2(after.y - before.y, after.x - before.x) * 180) / Math.PI;
    craft.setAttribute("transform", `translate(${here.x} ${here.y}) rotate(${heading}) scale(0.8)`);
    craftName.setAttribute("x", here.x + 16);
    craftName.setAttribute("y", here.y + 22);
    craftName.textContent = elapsed < at(141, 30) ? "Odyssey and Aquarius" : "Odyssey";
    flown.style.strokeDasharray = `${px} ${length}`;
  };

  // The dish reports whole seconds, so the 1.8 s dropout gets its own timers.
  let dropout = 0;
  window.addEventListener("houston:uptime", (event) => {
    uptime = event.detail;
    place();
    clearTimeout(dropout);
    if (uptime == null) return;
    const elapsed = uptime % SPLASHDOWN_S;
    for (const edge of TELEMETRY_LOST_S) {
      const wait = edge - elapsed;
      if (wait <= 0 || wait > 1) continue;
      dropout = setTimeout(() => {
        uptime += wait + 0.001;
        place();
      }, wait * 1000);
      break;
    }
  });
  window.addEventListener("houston:scene", drawCourse);
  drawCourse();
})();
