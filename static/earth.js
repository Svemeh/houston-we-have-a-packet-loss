(() => {
  "use strict";

  // What the dashboard's drawing (scene.js) and the globe (globe.js) share: how the Earth is drawn, where it is seen
  // from, where the sun is and where the satellites are. Positions are Earth-fixed (ECEF), like the server's.
  const CONSTELLATION_URL = "/constellation";
  const EARTH_ROTATION_RAD_S = 7.2921158553e-5;
  const MISSION_CONTROL = { latitude_deg: 29.56, longitude_deg: -95.09 }; // Houston, shown until a location is set
  const DEG = Math.PI / 180;

  const shared = (window.houstonSky = window.houstonSky || {});
  const earth = (shared.earth = {
    RADIUS_KM: 6371,
    LOOK: {
      maskUrl: "/vendor/land-lights.png", // 0 sea, 60 land, brighter where there are city lights
      dotSpacingPx: 5.8, // land dots sit on rings around the dish
      landDotPx: 1.5,
      seaDotPx: 1,
      glowThickness: 0.05, // atmosphere, in Earth radii
      earthEdge: "#0d1a2b",
      earthCore: "#070d17",
      sea: [120, 170, 220],
      land: [150, 200, 240],
      lights: [255, 244, 224],
      nightGlow: [74, 134, 196],
      dayGlow: [206, 234, 255],
    },
  });

  // Looks along the ground at the dish, from the equator side, so the dish tops the Earth's edge and the sky above it is its own.
  earth.axes = () => {
    const known = Boolean(shared.location && shared.location.location_set);
    const place = known ? shared.location : MISSION_CONTROL;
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
    return { up, right, toward, known };
  };

  // Rough direction to the sun; it only drives the day and night shading.
  earth.sun = (ms) => {
    const date = new Date(ms);
    const day = (ms - Date.UTC(date.getUTCFullYear(), 0, 0)) / 86400000;
    const declination = -23.44 * DEG * Math.cos(((2 * Math.PI) / 365) * (day + 10));
    const hours = date.getUTCHours() + date.getUTCMinutes() / 60;
    const longitude = -(hours - 12) * 15 * DEG;
    return [Math.cos(declination) * Math.cos(longitude), Math.cos(declination) * Math.sin(longitude), Math.sin(declination)];
  };

  // Every satellite as a circle in its orbital plane, anchored to the server's SGP4 each time it is loaded.
  earth.loadSatellites = async () => {
    const response = await fetch(CONSTELLATION_URL, { cache: "no-store" });
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    const payload = await response.json(), rows = payload.satellites || [], count = rows.length;
    const t0 = Date.parse(payload.timestamp), theta0 = payload.theta_g_rad;
    const names = new Array(count), ids = new Int32Array(count), index = new Map();
    const radius = new Float64Array(count), rate = new Float64Array(count); // km, radians per second
    const u1 = new Float64Array(count * 3), u2 = new Float64Array(count * 3); // where it was, and a quarter orbit on
    rows.forEach(([name, id, x, y, z, vx, vy, vz], i) => {
      const r = Math.hypot(x, y, z);
      const hx = y * vz - z * vy, hy = z * vx - x * vz, hz = x * vy - y * vx, h = Math.hypot(hx, hy, hz);
      const ax = hy * z - hz * y, ay = hz * x - hx * z, az = hx * y - hy * x, a = Math.hypot(ax, ay, az);
      names[i] = name;
      ids[i] = id;
      index.set(name, i);
      radius[i] = r;
      rate[i] = h / (r * r);
      u1.set([x / r, y / r, z / r], i * 3);
      u2.set([ax / a, ay / a, az / a], i * 3);
    });

    const spot = new Float64Array(3), spots = new Float64Array(count * 3);
    const place = (i, angle, turned, out, k) => {
      const cos = Math.cos(angle) * radius[i], sin = Math.sin(angle) * radius[i], j = i * 3;
      const x = u1[j] * cos + u2[j] * sin, y = u1[j + 1] * cos + u2[j + 1] * sin;
      out[k] = x * turned.cos + y * turned.sin;
      out[k + 1] = y * turned.cos - x * turned.sin;
      out[k + 2] = u1[j + 2] * cos + u2[j + 2] * sin;
      return out;
    };
    const turnedBy = (seconds) => {
      const theta = theta0 + EARTH_ROTATION_RAD_S * seconds;
      return { cos: Math.cos(theta), sin: Math.sin(theta) };
    };
    return {
      count, names, ids, index, radius, rate,
      // All positions in km, as x, y, z, x, y, z and so on. The array is reused by the next call.
      at(ms) {
        const seconds = (ms - t0) / 1000, turned = turnedBy(seconds);
        for (let i = 0; i < count; i++) place(i, rate[i] * seconds, turned, spots, i * 3);
        return spots;
      },
      // One satellite's position further along its orbit, by an angle in radians from where it was loaded.
      along: (i, ms, angle) => place(i, angle, turnedBy((ms - t0) / 1000), spot, 0),
      inclinationDeg: (i) => Math.acos(Math.max(-1, Math.min(1, u1[i * 3] * u2[i * 3 + 1] - u1[i * 3 + 1] * u2[i * 3]))) / DEG,
    };
  };
})();
