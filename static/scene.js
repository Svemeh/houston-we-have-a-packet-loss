(() => {
  "use strict";

  const MASK_URL = "/vendor/land-lights.png"; // 0 sea, 60 land, brighter where there are city lights
  const CONSTELLATION_URL = "/constellation";
  const CONSTELLATION_REFRESH_MS = 5 * 60 * 1000;
  const CONSTELLATION_RETRY_MS = 20 * 1000; // until the first elements have loaded
  const EARTH_REFRESH_MS = 60 * 1000; // the sunlight moves slowly
  const SATELLITE_FRAME_MS = 200; // true speed is about a pixel a second
  const MAX_PIXEL_RATIO = 2;
  const EARTH_RADIUS_KM = 6371;
  const EARTH_ROTATION_RAD_S = 7.2921158553e-5;
  const MISSION_CONTROL = { latitude_deg: 29.56, longitude_deg: -95.09 }; // Houston, shown until a location is set

  // Where things sit in the hero, as shares of the free area between the status text and the instruments.
  const EARTH_RADIUS_SHARE = 0.95; // of the area's width
  const EARTH_RADIUS_LIMITS_PX = [440, 1900];
  const DISH_X_SHARE = 0.46;
  const LIMB_Y_SHARE = 0.34;
  const HOP_SPACING_SHARE = 0.185;
  const NARROW_PX = 640; // under this the area counts as a phone

  const DOT_SPACING_PX = 5.8; // land dots sit on rings around the dish
  const LAND_DOT_PX = 1.5;
  const SEA_DOT_PX = 1;
  const BRIGHTNESS_STEPS = 10;
  const STAR_COUNT = 150;
  const GLOW_THICKNESS = 0.05; // atmosphere, in Earth radii
  const USABLE_ELEVATION_DEG = 25; // until the server reports its measured floor
  const DEG = Math.PI / 180;

  const COLOURS = {
    earthEdge: "#0d1a2b",
    earthCore: "#070d17",
    sea: [120, 170, 220],
    land: [150, 200, 240],
    lights: [255, 244, 224],
    star: "rgba(214, 232, 255, 0.55)",
    nightGlow: [74, 134, 196],
    dayGlow: [206, 234, 255],
    flare: "rgba(226, 243, 255, 0.95)",
  };
  // Satellites, from the far side of the world to the ones the dish can use.
  const SATELLITE_STYLES = {
    shaded: { colour: "rgba(120, 172, 222, 0.30)", size: 1.1 },
    sunlit: { colour: "rgba(186, 222, 250, 0.62)", size: 1.2 },
    overhead: { colour: "rgba(214, 238, 255, 0.90)", size: 1.8 },
    usable: { colour: "#ffffff", size: 2.6 },
  };

  const hero = document.getElementById("hero");
  const area = document.getElementById("path-area");
  const earthCanvas = document.getElementById("scene-earth");
  const satelliteCanvas = document.getElementById("scene-satellites");
  if (!hero || !area || !earthCanvas || !satelliteCanvas) return;

  const shared = (window.houstonSky = window.houstonSky || {});
  const scene = (window.houstonScene = { layout: null, isHoustonStandIn: true });
  const reduceMotion = window.matchMedia("(prefers-reduced-motion: reduce)").matches;

  let mask = null;
  let constellation = null;
  let basis = null;

  const clamp = (value, [low, high]) => Math.min(high, Math.max(low, value));
  const smoothstep = (from, to, value) => {
    const t = clamp((value - from) / (to - from), [0, 1]);
    return t * t * (3 - 2 * t);
  };
  const mix = (from, to, t) => from.map((channel, index) => Math.round(channel + (to[index] - channel) * t));
  const rgba = ([r, g, b], alpha) => `rgba(${r}, ${g}, ${b}, ${alpha})`;

  // ---- Layout and projection ------------------------------------------------

  const measure = () => {
    const outer = hero.getBoundingClientRect(), inner = area.getBoundingClientRect();
    const left = inner.left - outer.left, top = inner.top - outer.top;
    const radius = clamp(inner.width * EARTH_RADIUS_SHARE, EARTH_RADIUS_LIMITS_PX);
    const dishX = left + inner.width * DISH_X_SHARE, limbY = top + inner.height * LIMB_Y_SHARE;
    scene.layout = {
      width: outer.width,
      height: outer.height,
      area: { left, top, width: inner.width, height: inner.height },
      radius,
      dishX,
      limbY,
      centreY: limbY + radius,
      hop: inner.width * HOP_SPACING_SHARE,
      narrow: inner.width < NARROW_PX,
    };
  };

  // The point on the Earth's edge a number of pixels right of the dish.
  scene.limbAt = (dx, lift = 0) => {
    const { dishX, centreY, radius } = scene.layout;
    const angle = Math.asin(clamp(dx / radius, [-1, 1]));
    return { x: dishX + (radius + lift) * Math.sin(angle), y: centreY - (radius + lift) * Math.cos(angle) };
  };

  // Looks along the ground at the dish, from the equator side, so the dish tops the Earth's edge and the sky above it is its own.
  const updateBasis = () => {
    const known = shared.location && shared.location.location_set;
    const place = known ? shared.location : MISSION_CONTROL;
    scene.isHoustonStandIn = !known;
    const [x, y, z] = shared.geo.geodeticToEcef(place.latitude_deg, place.longitude_deg, 0);
    const length = Math.hypot(x, y, z), up = [x / length, y / length, z / length];
    const flat = Math.hypot(up[0], up[1]) || 1e-9;
    const side = place.latitude_deg < 0 ? -1 : 1;
    const right = [(-up[1] / flat) * side, (up[0] / flat) * side, 0];
    const toward = [
      right[1] * up[2] - right[2] * up[1],
      right[2] * up[0] - right[0] * up[2],
      right[0] * up[1] - right[1] * up[0],
    ];
    basis = { up, right, toward, place };
  };
  const dot = (a, b) => a[0] * b[0] + a[1] * b[1] + a[2] * b[2];

  // Where an Earth-fixed position in km lands in the hero.
  scene.toScreen = (ecefKm) => {
    const { dishX, centreY, radius } = scene.layout, scale = radius / EARTH_RADIUS_KM;
    return { x: dishX + dot(ecefKm, basis.right) * scale, y: centreY - dot(ecefKm, basis.up) * scale };
  };

  const sunDirection = (ms) => {
    const date = new Date(ms);
    const day = (ms - Date.UTC(date.getUTCFullYear(), 0, 0)) / 86400000;
    const declination = -23.44 * DEG * Math.cos(((2 * Math.PI) / 365) * (day + 10));
    const hours = date.getUTCHours() + date.getUTCMinutes() / 60;
    const longitude = -(hours - 12) * 15 * DEG;
    return [Math.cos(declination) * Math.cos(longitude), Math.cos(declination) * Math.sin(longitude), Math.sin(declination)];
  };

  const prepare = (canvas) => {
    const ratio = Math.min(window.devicePixelRatio || 1, MAX_PIXEL_RATIO);
    const { width, height } = scene.layout;
    if (canvas.width !== Math.round(width * ratio) || canvas.height !== Math.round(height * ratio)) {
      canvas.width = Math.round(width * ratio);
      canvas.height = Math.round(height * ratio);
    }
    const context = canvas.getContext("2d");
    context.setTransform(ratio, 0, 0, ratio, 0, 0);
    context.clearRect(0, 0, width, height);
    return context;
  };

  // ---- Earth ----------------------------------------------------------------

  const maskAt = (latitude, longitude) => {
    if (!mask) return 0;
    const column = Math.min(mask.width - 1, Math.floor(((longitude / Math.PI + 1) / 2) * mask.width));
    const row = Math.min(mask.height - 1, Math.floor((0.5 - latitude / Math.PI) * mask.height));
    return mask.data[(row * mask.width + column) * 4];
  };

  const drawStars = (context) => {
    const { width, dishX, centreY, radius } = scene.layout;
    let seed = 13;
    const random = () => (seed = (seed * 16807) % 2147483647) / 2147483647;
    context.fillStyle = COLOURS.star;
    for (let star = 0; star < STAR_COUNT; star++) {
      const x = random() * width, y = random() * (centreY - radius + 260), size = 0.5 + random() * 0.9;
      context.globalAlpha = 0.25 + random() * 0.75;
      if (Math.hypot(x - dishX, y - centreY) > radius * (1 + GLOW_THICKNESS)) context.fillRect(x, y, size, size);
    }
    context.globalAlpha = 1;
  };

  const drawGround = (context, sun) => {
    const { width, height, dishX, centreY, radius } = scene.layout;
    const body = context.createRadialGradient(dishX, centreY, radius * 0.6, dishX, centreY, radius);
    body.addColorStop(0, COLOURS.earthCore);
    body.addColorStop(1, COLOURS.earthEdge);
    context.fillStyle = body;
    context.beginPath();
    context.arc(dishX, centreY, radius, 0, 2 * Math.PI);
    context.fill();

    const buckets = new Map(), spacing = DOT_SPACING_PX / radius;
    const deepest = Math.min(Math.PI / 2, Math.acos(clamp((centreY - height) / radius, [-1, 1])));
    for (let ring = spacing; ring < deepest; ring += spacing) {
      const sinRing = Math.sin(ring), cosRing = Math.cos(ring), y = centreY - radius * cosRing;
      const count = Math.max(3, Math.round((Math.PI * sinRing) / spacing));
      for (let k = 0; k <= count; k++) {
        const turn = -Math.PI / 2 + (Math.PI * k) / count;
        const across = sinRing * Math.sin(turn), nearer = sinRing * Math.cos(turn);
        const x = dishX + radius * across;
        if (x < 0 || x > width) continue;
        const px = basis.up[0] * cosRing + basis.right[0] * across + basis.toward[0] * nearer;
        const py = basis.up[1] * cosRing + basis.right[1] * across + basis.toward[1] * nearer;
        const pz = basis.up[2] * cosRing + basis.right[2] * across + basis.toward[2] * nearer;
        const ground = maskAt(Math.asin(pz), Math.atan2(py, px));
        const daylight = smoothstep(-0.12, 0.35, px * sun[0] + py * sun[1] + pz * sun[2]);
        const lights = ground > 60 ? (ground - 60) / 195 : 0;
        let kind = "sea", brightness = 0.07 + 0.09 * daylight;
        if (lights && daylight < 0.5) {
          kind = "lights";
          brightness = 0.35 + 0.65 * lights;
        } else if (ground) {
          kind = "land";
          brightness = 0.24 + 0.5 * daylight;
        }
        const key = `${kind}|${Math.ceil(brightness * BRIGHTNESS_STEPS)}`;
        if (!buckets.has(key)) buckets.set(key, []);
        buckets.get(key).push(x, y);
      }
    }
    for (const [key, points] of buckets) {
      const [kind, step] = key.split("|"), size = kind === "sea" ? SEA_DOT_PX : LAND_DOT_PX;
      context.fillStyle = rgba(COLOURS[kind], Number(step) / BRIGHTNESS_STEPS);
      for (let i = 0; i < points.length; i += 2) context.fillRect(points[i] - size / 2, points[i + 1] - size / 2, size, size);
    }
  };

  // Paint for the Earth's edge: brighter where the sun is up along it right now.
  const edgePaint = (context, sun, nightAlpha, dayAlpha) => {
    const { dishX, centreY } = scene.layout;
    if (!context.createConicGradient) return rgba(COLOURS.nightGlow, (nightAlpha + dayAlpha) / 2);
    const paint = context.createConicGradient(-Math.PI / 2, dishX, centreY);
    const up = dot(basis.up, sun), right = dot(basis.right, sun);
    for (let step = 0; step <= 72; step++) {
      const angle = (step / 72) * 2 * Math.PI;
      const daylight = smoothstep(-0.25, 0.3, up * Math.cos(angle) + right * Math.sin(angle));
      paint.addColorStop(step / 72, rgba(mix(COLOURS.nightGlow, COLOURS.dayGlow, daylight), nightAlpha + (dayAlpha - nightAlpha) * daylight));
    }
    return paint;
  };

  const drawAtmosphere = (context, sun) => {
    const { width, height, dishX, centreY, radius } = scene.layout;
    const layer = document.createElement("canvas");
    layer.width = Math.ceil(width);
    layer.height = Math.ceil(height);
    const haze = layer.getContext("2d");
    const falloff = haze.createRadialGradient(dishX, centreY, radius * 0.985, dishX, centreY, radius * (1 + GLOW_THICKNESS));
    falloff.addColorStop(0, "rgba(255, 255, 255, 0)");
    falloff.addColorStop(0.22, "rgba(255, 255, 255, 0.75)");
    falloff.addColorStop(0.4, "rgba(255, 255, 255, 0.28)");
    falloff.addColorStop(1, "rgba(255, 255, 255, 0)");
    haze.fillStyle = falloff;
    haze.fillRect(0, 0, width, height);
    haze.globalCompositeOperation = "source-in";
    haze.fillStyle = edgePaint(haze, sun, 0.6, 0.95);
    haze.fillRect(0, 0, width, height);
    context.drawImage(layer, 0, 0, width, height);

    context.strokeStyle = edgePaint(context, sun, 0.55, 1);
    context.lineWidth = 1.2;
    context.beginPath();
    context.arc(dishX, centreY, radius, 0, 2 * Math.PI);
    context.stroke();
  };

  // Sunrise or sunset on the Earth's edge, when the sun really is just behind it.
  const drawFlare = (context, sun) => {
    const { dishX, centreY, radius } = scene.layout;
    const depth = dot(basis.toward, sun), strength = smoothstep(-0.45, -0.05, depth) * (1 - smoothstep(0, 0.12, depth));
    if (strength <= 0) return;
    const angle = Math.atan2(dot(basis.right, sun), dot(basis.up, sun));
    const x = dishX + radius * Math.sin(angle), y = centreY - radius * Math.cos(angle), reach = radius * 0.22;
    const glow = context.createRadialGradient(x, y, 0, x, y, reach);
    glow.addColorStop(0, COLOURS.flare);
    glow.addColorStop(0.12, "rgba(170, 214, 255, 0.45)");
    glow.addColorStop(1, "rgba(120, 180, 240, 0)");
    context.globalAlpha = strength;
    context.globalCompositeOperation = "lighter";
    context.fillStyle = glow;
    context.fillRect(x - reach, y - reach, reach * 2, reach * 2);
    context.globalCompositeOperation = "source-over";
    context.globalAlpha = 1;
  };

  const drawEarth = () => {
    if (!scene.layout || !scene.layout.width || !basis) return;
    const context = prepare(earthCanvas), sun = sunDirection(Date.now());
    drawStars(context);
    drawGround(context, sun);
    drawAtmosphere(context, sun);
    drawFlare(context, sun);
  };

  // ---- Satellites -----------------------------------------------------------

  // Each satellite as a circle in its orbital plane, re-anchored at every refresh.
  const applyConstellation = (payload) => {
    const rows = payload.satellites || [];
    if (!rows.length) return false;
    const next = {
      t0: Date.parse(payload.timestamp),
      theta0: payload.theta_g_rad,
      count: rows.length,
      radius: new Float64Array(rows.length),
      rate: new Float64Array(rows.length),
      u1: new Float64Array(rows.length * 3),
      u2: new Float64Array(rows.length * 3),
    };
    rows.forEach(([, , x, y, z, vx, vy, vz], i) => {
      const r = Math.hypot(x, y, z);
      const hx = y * vz - z * vy, hy = z * vx - x * vz, hz = x * vy - y * vx, h = Math.hypot(hx, hy, hz);
      const ax = hy * z - hz * y, ay = hz * x - hx * z, az = hx * y - hy * x, a = Math.hypot(ax, ay, az);
      next.radius[i] = r / EARTH_RADIUS_KM;
      next.rate[i] = h / (r * r);
      next.u1.set([x / r, y / r, z / r], i * 3);
      next.u2.set([ax / a, ay / a, az / a], i * 3);
    });
    constellation = next;
    return true;
  };

  const drawSatellites = () => {
    if (!scene.layout || !scene.layout.width || !basis) return;
    const context = prepare(satelliteCanvas);
    if (!constellation) return;
    const { width, height, dishX, centreY, radius } = scene.layout;
    const c = constellation, now = Date.now(), dt = (now - c.t0) / 1000;
    const theta = c.theta0 + EARTH_ROTATION_RAD_S * dt, cosT = Math.cos(theta), sinT = Math.sin(theta);
    const sun = sunDirection(now), { up, right, toward } = basis;
    const floor = Math.sin(((shared.sky && shared.sky.service_floor_deg) || USABLE_ELEVATION_DEG) * DEG);
    const groups = { shaded: [], sunlit: [], overhead: [], usable: [] };
    for (let i = 0; i < c.count; i++) {
      const angle = c.rate[i] * dt, cos = Math.cos(angle) * c.radius[i], sin = Math.sin(angle) * c.radius[i], k = i * 3;
      const ix = c.u1[k] * cos + c.u2[k] * sin, iy = c.u1[k + 1] * cos + c.u2[k + 1] * sin, z = c.u1[k + 2] * cos + c.u2[k + 2] * sin;
      const x = ix * cosT + iy * sinT, y = -ix * sinT + iy * cosT;
      const across = x * right[0] + y * right[1] + z * right[2], high = x * up[0] + y * up[1] + z * up[2];
      const sx = dishX + across * radius, sy = centreY - high * radius;
      if (sx < 0 || sx > width || sy < 0 || sy > height) continue;
      if (x * toward[0] + y * toward[1] + z * toward[2] < 0 && across * across + high * high < 1) continue;
      let group;
      if (high > 1) {
        const distance = Math.sqrt(c.radius[i] * c.radius[i] - 2 * high + 1);
        group = !scene.isHoustonStandIn && (high - 1) / distance > floor ? groups.usable : groups.overhead;
      } else {
        const along = x * sun[0] + y * sun[1] + z * sun[2];
        group = along < 0 && c.radius[i] * c.radius[i] - along * along < 1 ? groups.shaded : groups.sunlit;
      }
      group.push(sx, sy);
    }
    for (const [name, points] of Object.entries(groups)) {
      const { colour, size } = SATELLITE_STYLES[name];
      context.fillStyle = colour;
      for (let i = 0; i < points.length; i += 2) context.fillRect(points[i] - size / 2, points[i + 1] - size / 2, size, size);
    }
  };

  const loadConstellation = async () => {
    let loaded = false;
    try {
      const response = await fetch(CONSTELLATION_URL, { cache: "no-store" });
      if (response.ok) loaded = applyConstellation(await response.json());
    } catch (error) {
      console.warn("constellation fetch failed", error);
    }
    drawSatellites();
    setTimeout(loadConstellation, loaded ? CONSTELLATION_REFRESH_MS : CONSTELLATION_RETRY_MS);
  };

  const loadMask = () => {
    const image = new Image();
    image.onload = () => {
      const canvas = document.createElement("canvas");
      canvas.width = image.width;
      canvas.height = image.height;
      const context = canvas.getContext("2d", { willReadFrequently: true });
      context.drawImage(image, 0, 0);
      mask = context.getImageData(0, 0, image.width, image.height);
      drawEarth();
    };
    image.src = MASK_URL;
  };

  // ---- Lifecycle ------------------------------------------------------------

  let held = false;
  const relayout = () => {
    if (held) return;
    measure();
    drawEarth();
    drawSatellites();
    window.dispatchEvent(new CustomEvent("houston:scene"));
  };

  let onScreen = true, lastFrame = 0;
  const loop = (now) => {
    if (onScreen && !held && now - lastFrame >= SATELLITE_FRAME_MS) {
      lastFrame = now;
      drawSatellites();
    }
    requestAnimationFrame(loop);
  };

  // What flight.js needs to turn this drawing into the globe and back.
  scene.view = () => ({
    x: scene.layout.dishX,
    y: scene.layout.centreY,
    radius: scene.layout.radius,
    ...basis,
    look: { maskUrl: MASK_URL, colours: COLOURS, spacingPx: DOT_SPACING_PX, landDotPx: LAND_DOT_PX, seaDotPx: SEA_DOT_PX, glowThickness: GLOW_THICKNESS },
  });
  scene.isHeld = () => held;
  scene.hold = () => (held = true);
  scene.refresh = () => {
    held = false;
    relayout();
    held = true;
  };
  scene.release = () => {
    const before = JSON.stringify(scene.layout);
    held = false;
    measure();
    if (JSON.stringify(scene.layout) !== before) relayout();
  };

  updateBasis();
  measure();
  let pending = 0;
  const observer = new ResizeObserver(() => {
    cancelAnimationFrame(pending);
    pending = requestAnimationFrame(relayout);
  });
  observer.observe(hero);
  observer.observe(area);
  new IntersectionObserver((entries) => (onScreen = entries[entries.length - 1].isIntersecting)).observe(hero);
  window.addEventListener("houston:location", () => {
    updateBasis();
    relayout();
  });
  loadMask();
  loadConstellation();
  setInterval(() => {
    if (onScreen && !held && !document.hidden) drawEarth();
  }, EARTH_REFRESH_MS);
  if (reduceMotion) setInterval(drawSatellites, EARTH_REFRESH_MS);
  else requestAnimationFrame(loop);
})();
