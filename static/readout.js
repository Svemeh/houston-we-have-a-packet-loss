(() => {
  "use strict";

  const SLOT_SECONDS = 15;
  const SLOT_BOUNDARY_OFFSET = 12; // handovers at :12/:27/:42/:57 UTC
  const HANDOVER_LOOKBACK = "2m";
  const LIGHT_KM_PER_MS = 299.792458;
  const COMPASS = ["N", "NNE", "NE", "ENE", "E", "ESE", "SE", "SSE", "S", "SSW", "SW", "WSW", "W", "WNW", "NW", "NNW"];
  const STATUS_TEXT = {
    ambiguous: ["No clear match", "two satellites fit this slot's arc about equally"],
    stale_elements: ["Stale elements", (slot) => `satellite elements are ${slot.elements_age_h} h old; Celestrak refresh failing`],
    few_pixels: ["Arc too short", "too few map cells this slot to match"],
    no_location: ["No location", "set your location in the Sky view card"],
    no_elements: ["No elements", "waiting on Celestrak for satellite elements"],
    unsupported_frame: ["Unsupported", "this dish's obstruction map can't be matched"],
    error: ["No answer", "the dish did not answer this slot"],
  };

  const root = document.getElementById("readout");
  if (!root) return;
  const shared = (window.houstonSky = window.houstonSky || {});
  const ui = Object.fromEntries(
    ["status", "name", "sub", "el", "az", "range", "height", "fit", "one-way", "slot", "next", "bar", "last", "last-label", "last-text", "last-burst", "foot"]
      .map((id) => [id, document.getElementById(`readout-${id}`)]),
  );
  const setText = (element, text) => {
    if (element && element.textContent !== text) element.textContent = text;
  };
  const pad = (n) => String(n).padStart(2, "0");
  let slotHistory = [];
  let burst = null;

  const setStatus = (text, kind) => {
    setText(ui.status, text);
    if (ui.status) ui.status.className = `readout-pill ${kind ? `is-${kind}` : ""}`;
  };

  const slotLabel = (start) => {
    const s = new Date(start).getUTCSeconds();
    return `:${pad(s)} → :${pad((s + SLOT_SECONDS) % 60)}`;
  };

  const slotName = (slot) => (slot.status === "matched" && slot.best ? slot.best.satellite : (STATUS_TEXT[slot.status] || [slot.status])[0].toLowerCase());

  const updateLastHandover = () => {
    const [previous, latest] = slotHistory;
    const consecutive = previous && latest && Date.parse(latest.slot_start) - Date.parse(previous.slot_start) === SLOT_SECONDS * 1000;
    if (ui.last) ui.last.hidden = !consecutive || !shared.currentSlot();
    if (!consecutive) return;
    setText(ui["last-label"], `Handover at :${pad(new Date(latest.slot_start).getUTCSeconds())}`);
    const same = previous.status === "matched" && latest.status === "matched" && previous.best.satellite === latest.best.satellite;
    setText(ui["last-text"], same ? `kept ${latest.best.satellite}` : `${slotName(previous)} → ${slotName(latest)}`);
    updateBurst(latest);
  };

  const describeBurst = (sample) => {
    const rtts = sample.rtt_ms.filter((rtt) => rtt >= 0);
    const peak = rtts.length ? `, peak ${Math.round(Math.max(...rtts))} ms` : "";
    if (sample.lost === 0) return { text: `no pings lost${peak}`, kind: "clean" };
    if (sample.errors === sample.lost) return { text: `probes failed to send${peak}`, kind: "" };
    if (!rtts.length) return { text: "all probes lost", kind: "lost" };
    return { text: `lost ${sample.lost} ${sample.lost === 1 ? "probe" : "probes"}${peak}`, kind: "lost" };
  };

  const updateBurst = (latest) => {
    const element = ui["last-burst"];
    if (!element) return;
    const shown = burst && latest && burst.boundary === Date.parse(latest.slot_start);
    element.hidden = !shown;
    if (!shown) return;
    setText(element, burst.text);
    element.className = `readout-last-burst ${burst.kind ? `is-${burst.kind}` : ""}`;
  };

  const loadBurst = async (slotStart) => {
    const boundary = Date.parse(slotStart);
    try {
      const response = await fetch(`/handovers?range=${HANDOVER_LOOKBACK}`, { cache: "no-store" });
      if (!response.ok) return;
      const payload = await response.json();
      const sample = (payload.samples || []).find((candidate) => Date.parse(candidate.boundary) === boundary);
      burst = sample ? { boundary, ...describeBurst(sample) } : null;
    } catch (error) {
      console.warn("handover burst fetch failed", error);
      burst = null;
    }
    updateLastHandover();
  };

  // The bar runs as one looping animation; each tick only nudges it back onto the wall clock.
  let slotBar = null;
  const updateClock = () => {
    const into = ((Date.now() / 1000 - SLOT_BOUNDARY_OFFSET) % SLOT_SECONDS + SLOT_SECONDS) % SLOT_SECONDS;
    const waiting = Boolean(shared.sky && shared.sky.tracked_count === 0);
    setText(ui.next, waiting ? "—" : `${Math.ceil(SLOT_SECONDS - into)} s`);
    if (!ui.bar || !ui.bar.animate) return;
    if (!slotBar) {
      slotBar = ui.bar.animate([{ transform: "scaleX(0)" }, { transform: "scaleX(1)" }], { duration: SLOT_SECONDS * 1000, iterations: Infinity });
    }
    if (waiting) {
      slotBar.pause();
      slotBar.currentTime = 0;
      return;
    }
    if (slotBar.playState === "paused") slotBar.play();
    slotBar.currentTime = into * 1000;
  };

  // Ticks just after each wall-clock second, when the countdown text changes (handovers fall on whole seconds).
  const startClock = () => {
    updateClock();
    setTimeout(startClock, 1005 - (Date.now() % 1000));
  };

  const updateFoot = () => {
    const location = shared.location;
    if (!location || !location.location_set) {
      setText(ui.foot, "no location set");
      return;
    }
    const lat = location.latitude_deg, lon = location.longitude_deg;
    const where = `Dish at ${Math.abs(lat).toFixed(2)}°${lat >= 0 ? "N" : "S"} ${Math.abs(lon).toFixed(2)}°${lon >= 0 ? "E" : "W"}`;
    const sky = shared.sky;
    if (!sky) {
      setText(ui.foot, where);
      return;
    }
    if (sky.tracked_count === 0) {
      setText(ui.foot, `${where}, waiting on Celestrak`);
      return;
    }
    setText(ui.foot, `${where}. ${sky.in_cone_count} satellites above ${sky.service_floor_deg}°, ${(sky.objects || []).length} above the horizon.`);
  };

  // update redraws the whole panel from the shared state.
  const update = () => {
    const serving = shared.serving;
    const slot = shared.currentSlot();
    const object = shared.location ? shared.servingObject() : null;
    for (const key of ["el", "az", "range", "height", "fit", "one-way"]) setText(ui[key], "—");
    setText(ui.slot, slot ? `Identified for slot ${slotLabel(slot.slot_start)}` : "Slot");

    if (!serving) {
      setStatus("—", "");
      setText(ui.name, "—");
      setText(ui.sub, "waiting for Houston");
    } else if (!serving.enabled) {
      setStatus("Tracking off", "off");
      setText(ui.name, "—");
      setText(ui.sub, "satellite tracking is off (-track-satellite=false)");
    } else if (!slot) {
      setStatus("Waiting", "caution");
      setText(ui.name, "—");
      setText(ui.sub, serving.slot ? "no result for the last three slots" : "waiting for the first slot to finish");
    } else if (slot.status !== "matched" || !slot.best) {
      const [pill, reason] = STATUS_TEXT[slot.status] || [slot.status, slot.status];
      setStatus(pill, "caution");
      setText(ui.name, "—");
      setText(ui.sub, typeof reason === "function" ? reason(slot) : reason);
    } else {
      setStatus("Matched", "matched");
      setText(ui.name, slot.best.satellite);
      setText(ui.fit, `${slot.best.fit_deg.toFixed(2)}°`);
      if (object) {
        setText(ui.sub, `NORAD ${slot.best.norad_id}`);
        setText(ui.el, `${Math.round(object.el)}°`);
        setText(ui.az, `${Math.round(object.az) % 360}° ${COMPASS[Math.round(object.az / 22.5) % 16]}`);
        setText(ui.range, `${Math.round(object.range_km)} km`);
        setText(ui.height, `${Math.round(shared.geo.heightOf(shared.location, object))} km`);
        setText(ui["one-way"], `${(object.range_km / LIGHT_KM_PER_MS).toFixed(1)} ms`);
      } else {
        setText(ui.sub, `NORAD ${slot.best.norad_id}, not in the live sky right now`);
      }
    }

    updateLastHandover();
    updateClock();
    updateFoot();
  };

  const onServing = (serving) => {
    const slot = serving && serving.enabled ? serving.slot : null;
    if (slot && (!slotHistory.length || slotHistory[slotHistory.length - 1].slot_start !== slot.slot_start)) {
      const previous = !slotHistory.length && serving.previous ? [serving.previous] : slotHistory.slice(-1);
      slotHistory = [...previous, slot];
      loadBurst(slot.slot_start);
    }
    update();
  };

  // There is one readout. It moves to the page that shows it and leaves that page's empty place where it was.
  shared.moveReadout = (page) => {
    const place = document.querySelector(`[data-of="${page}"] .readout:not([id])`);
    if (!place) return;
    const mark = document.createComment("");
    root.replaceWith(mark);
    place.replaceWith(root);
    mark.replaceWith(place);
  };

  window.addEventListener("houston:serving", (event) => onServing(event.detail));
  window.addEventListener("houston:sky", update);
  window.addEventListener("houston:location", update);
  onServing(shared.serving);
  startClock();
})();
