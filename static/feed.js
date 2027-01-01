(() => {
  "use strict";

  const SKY_EVENTS_URL = "/skyevents";
  const SERVING_URL = "/serving";
  const LOCATION_URL = "/location";
  const SLOT_MS = 15000;
  const SLOT_BOUNDARY_OFFSET_MS = 12000;
  const SERVING_READY_MS = 14600;
  const SERVING_RETRY_MS = 1000;
  const SERVING_RETRIES = 5;
  const SERVING_STALE_MS = 45000; // three slots without a result
  const WGS84_A_KM = 6378.137;
  const WGS84_E2 = 0.00669437999014;
  const WGS84_B_KM = WGS84_A_KM * Math.sqrt(1 - WGS84_E2);
  const WGS84_EP2 = WGS84_E2 / (1 - WGS84_E2);
  const DEG = Math.PI / 180;

  const shared = (window.houstonSky = window.houstonSky || {});

  // publish keeps the latest value and tells every panel on the page.
  shared.publish = (kind, detail) => {
    shared[kind] = detail;
    window.dispatchEvent(new CustomEvent(`houston:${kind}`, { detail }));
  };

  // currentSlot is the latest identified slot, or null when tracking is off or it has gone stale.
  shared.currentSlot = () => {
    const slot = shared.serving && shared.serving.enabled ? shared.serving.slot : null;
    if (!slot || Date.now() - Date.parse(slot.slot_start) > SERVING_STALE_MS) return null;
    return slot;
  };

  // servingObject is the matched satellite as the dish sees it right now, or null. Beams are drawn only to this.
  shared.servingObject = () => {
    const slot = shared.currentSlot();
    if (!slot || slot.status !== "matched" || !slot.best || !shared.sky || !shared.sky.location_set) return null;
    return (shared.sky.objects || []).find((object) => object.name === slot.best.satellite) || null;
  };

  // geo inverts the server's WGS84 look angles exactly.
  shared.geo = {
    geodeticToEcef(latDeg, lonDeg, heightKm) {
      const lat = latDeg * DEG, lon = lonDeg * DEG;
      const n = WGS84_A_KM / Math.sqrt(1 - WGS84_E2 * Math.sin(lat) ** 2);
      return [
        (n + heightKm) * Math.cos(lat) * Math.cos(lon),
        (n + heightKm) * Math.cos(lat) * Math.sin(lon),
        (n * (1 - WGS84_E2) + heightKm) * Math.sin(lat),
      ];
    },
    lookToEcef(location, azDeg, elDeg, rangeKm) {
      const origin = shared.geo.geodeticToEcef(location.latitude_deg, location.longitude_deg, 0);
      const lat = location.latitude_deg * DEG, lon = location.longitude_deg * DEG, az = azDeg * DEG, el = elDeg * DEG;
      const e = rangeKm * Math.cos(el) * Math.sin(az);
      const n = rangeKm * Math.cos(el) * Math.cos(az);
      const u = rangeKm * Math.sin(el);
      const sLat = Math.sin(lat), cLat = Math.cos(lat), sLon = Math.sin(lon), cLon = Math.cos(lon);
      return [
        origin[0] - sLon * e - sLat * cLon * n + cLat * cLon * u,
        origin[1] + cLon * e - sLat * sLon * n + cLat * sLon * u,
        origin[2] + cLat * n + sLat * u,
      ];
    },
    // What is straight up at a place in space, as a unit vector, and how high it is above the ellipsoid. Bowring's method;
    // well under a metre at LEO heights. Only plain sums, because the globe does this for every satellite.
    aboveGround(x, y, z) {
      const a = WGS84_A_KM, b = WGS84_B_KM, p = Math.sqrt(x * x + y * y);
      const za = z * a, pb = p * b, side = Math.sqrt(za * za + pb * pb), sine = za / side, cosine = pb / side;
      const rise = z + WGS84_EP2 * b * sine * sine * sine, run = p - WGS84_E2 * a * cosine * cosine * cosine;
      const slope = Math.sqrt(rise * rise + run * run), sinLat = rise / slope, cosLat = run / slope;
      return { up: [(cosLat * x) / p, (cosLat * y) / p, sinLat], height: p / cosLat - a / Math.sqrt(1 - WGS84_E2 * sinLat * sinLat) };
    },
    // Height above the ellipsoid of a satellite seen at az/el/range.
    heightOf(location, object) {
      return shared.geo.aboveGround(...shared.geo.lookToEcef(location, object.az, object.el, object.range_km)).height;
    },
  };

  const loadLocation = async () => {
    try {
      const response = await fetch(LOCATION_URL, { cache: "no-store" });
      if (response.ok) shared.publish("location", await response.json());
    } catch (error) {
      console.error("could not read location", error);
    }
  };

  const loadServing = async () => {
    try {
      const response = await fetch(SERVING_URL, { cache: "no-store" });
      if (response.ok) shared.publish("serving", await response.json());
    } catch (error) {
      console.warn("serving poll failed", error);
    }
  };

  // isOnShow tells whether someone can see a page, or any page when none is named. pages.js publishes which one is up.
  shared.isOnShow = (page) => !document.hidden && (!page || shared.page === page);

  // liveStream is open only while its page is on show: a browser allows six connections to Houston in total.
  shared.liveStream = (url, attach, onResume, page) => {
    let source = null;
    const sync = () => {
      const wanted = shared.isOnShow(page), opens = wanted && !source;
      if (!wanted && source) {
        source.close();
        source = null;
      }
      if (opens) {
        source = new EventSource(url);
        attach(source);
      }
      return opens;
    };
    const resync = () => {
      if (sync() && onResume) onResume();
    };
    document.addEventListener("visibilitychange", resync);
    window.addEventListener("houston:page", resync);
    sync();
  };

  shared.liveStream(SKY_EVENTS_URL, (stream) => {
    stream.onmessage = (event) => {
      let snapshot;
      try {
        snapshot = JSON.parse(event.data);
      } catch (error) {
        console.error("bad sky snapshot", error);
        return;
      }
      // Set from another tab, or cleared by a restart: ask the server again.
      if (shared.sky && shared.sky.location_set !== snapshot.location_set) loadLocation();
      shared.publish("sky", snapshot);
    };
  });

  const nextServingReady = (now) => {
    const boundary = Math.floor((now - SLOT_BOUNDARY_OFFSET_MS) / SLOT_MS) * SLOT_MS + SLOT_BOUNDARY_OFFSET_MS;
    const ready = boundary + SERVING_READY_MS;
    return ready > now ? ready : ready + SLOT_MS;
  };

  const latestSlotStart = () => (shared.serving && shared.serving.slot ? shared.serving.slot.slot_start : null);

  const pollServing = async (attempt = 0) => {
    const before = latestSlotStart();
    await loadServing();
    const tracking = Boolean(shared.serving && shared.serving.enabled);
    if (tracking && latestSlotStart() === before && attempt < SERVING_RETRIES) {
      setTimeout(() => pollServing(attempt + 1), SERVING_RETRY_MS);
      return;
    }
    setTimeout(pollServing, nextServingReady(Date.now()) - Date.now());
  };

  loadLocation();
  pollServing(SERVING_RETRIES);
})();
