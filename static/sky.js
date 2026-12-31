(() => {
  "use strict";

  const LOCATION_URL = "/location";
  const SLOT_SECONDS = 15;
  const SLOT_BOUNDARY_OFFSET = 12; // handovers at :12/:27/:42/:57 UTC
  const SERVING_STATUS_TEXT = {
    ambiguous: "no clear match this slot",
    stale_elements: "elements too old to match",
    few_pixels: "arc too short this slot",
    no_location: "set your location",
    no_elements: "waiting on satellite elements",
    unsupported_frame: "not supported on this dish",
    error: "dish did not answer",
  };
  const TO_RADIANS = Math.PI / 180;

  // Zenith, the 25° service floor and the horizon mean something on their own;
  // 15° and 30° rings would crowd the floor label.
  const ELEVATION_RINGS = [45, 60];
  const CARDINAL_POINTS = [
    { label: "N", azimuth: 0 },
    { label: "E", azimuth: 90 },
    { label: "S", azimuth: 180 },
    { label: "W", azimuth: 270 },
  ];

  const canvas = document.getElementById("sky-scope");
  if (!canvas) return;
  const drawing = canvas.getContext("2d");

  const elements = {
    strip: document.getElementById("sky-strip"),
    headline: document.getElementById("sky-headline"),
    subtext: document.getElementById("sky-subtext"),
    inCone: document.getElementById("count-in-cone"),
    above: document.getElementById("count-above"),
    coneNote: document.getElementById("cone-note"),
    locationPanel: document.getElementById("location-panel"),
    useMyLocation: document.getElementById("use-my-location"),
    geolocationHint: document.getElementById("geolocation-hint"),
    locationForm: document.getElementById("location-form"),
    latitudeInput: document.getElementById("latitude-input"),
    longitudeInput: document.getElementById("longitude-input"),
    locationStatus: document.getElementById("location-status"),
    changeLocation: document.getElementById("change-location"),
    servingLine: document.getElementById("serving-line"),
    servingName: document.getElementById("serving-name"),
    servingDetail: document.getElementById("serving-detail"),
  };

  const setText = (element, text) => {
    if (element) element.textContent = text;
  };

  let latestSnapshot = null;
  let latestServing = null;

  // feed.js owns the stream and the polls; every panel reads from it.
  const shared = (window.houstonSky = window.houstonSky || {});

  const readVariable = (name, fallback) => {
    const value = getComputedStyle(document.documentElement).getPropertyValue(name).trim();
    return value || fallback;
  };

  const theme = {
    grid: readVariable("--line", "rgba(158, 200, 240, 0.13)"),
    edge: readVariable("--line-strong", "rgba(158, 200, 240, 0.28)"),
    amber: readVariable("--amber", "#ffc45c"),
    labelDim: readVariable("--label-dim", "#7389a1"),
    label: readVariable("--label", "#a3b7cc"),
    surface: readVariable("--surface", "#0a111c"),
    type: readVariable("--type", "sans-serif"),
    aboveHorizon: "#46617f",
    usable: "#dff1ff",
    field: "rgba(146, 209, 255, 0.07)",
    floor: "rgba(146, 209, 255, 0.5)",
  };
  const RING_FONT_PX = 12;
  const COMPASS_FONT_PX = 14;
  const COMPASS_ROOM_PX = 20;
  const ABOVE_DOT_PX = 1.8;
  const USABLE_DOT_PX = 3;
  const SERVING_DOT_PX = 4.5;

  // ---- Projection ------------------------------------------------------
  // Zenith at the centre, horizon at the rim, north up, azimuth clockwise.
  // Radius is linear in zenith angle: equidistant, so a satellite crossing
  // overhead moves at a believable rate rather than piling up at the edge.
  const project = (azimuthDeg, elevationDeg, centreX, centreY, radius) => {
    const distanceFromZenith = ((90 - elevationDeg) / 90) * radius;
    const azimuthRadians = azimuthDeg * TO_RADIANS;
    return {
      x: centreX + distanceFromZenith * Math.sin(azimuthRadians),
      y: centreY - distanceFromZenith * Math.cos(azimuthRadians),
    };
  };

  const radiusForElevation = (elevationDeg, radius) => ((90 - elevationDeg) / 90) * radius;

  // ---- Drawing ---------------------------------------------------------

  const resizeCanvas = () => {
    const pixelRatio = window.devicePixelRatio || 1;
    const cssSize = canvas.clientWidth;
    canvas.width = Math.round(cssSize * pixelRatio);
    canvas.height = Math.round(cssSize * pixelRatio);
    drawing.setTransform(pixelRatio, 0, 0, pixelRatio, 0, 0);
  };

  const drawGraticule = (centreX, centreY, radius) => {
    drawing.lineWidth = 1;

    drawing.strokeStyle = theme.grid;
    for (const elevation of ELEVATION_RINGS) {
      drawing.beginPath();
      drawing.arc(centreX, centreY, radiusForElevation(elevation, radius), 0, Math.PI * 2);
      drawing.stroke();
    }

    for (let azimuth = 0; azimuth < 360; azimuth += 45) {
      const outer = project(azimuth, 0, centreX, centreY, radius);
      drawing.beginPath();
      drawing.moveTo(centreX, centreY);
      drawing.lineTo(outer.x, outer.y);
      drawing.stroke();
    }

    drawing.strokeStyle = theme.edge;
    drawing.beginPath();
    drawing.arc(centreX, centreY, radius, 0, Math.PI * 2);
    drawing.stroke();

    // Zenith crosshair.
    drawing.strokeStyle = theme.labelDim;
    drawing.beginPath();
    drawing.moveTo(centreX - 4, centreY);
    drawing.lineTo(centreX + 4, centreY);
    drawing.moveTo(centreX, centreY - 4);
    drawing.lineTo(centreX, centreY + 4);
    drawing.stroke();

    drawing.fillStyle = theme.labelDim;
    drawing.font = `${RING_FONT_PX}px ${theme.type}`;

    drawing.textAlign = "left";
    drawing.textBaseline = "middle";
    for (const elevation of ELEVATION_RINGS) {
      drawing.fillText(`${elevation}°`, centreX + 4, centreY - radiusForElevation(elevation, radius));
    }

    // Centred on the north spoke and sitting above its own ring, so the text
    // never straddles the line it describes.
    if (latestSnapshot && latestSnapshot.service_floor_deg > 0) {
      drawing.textAlign = "center";
      drawing.textBaseline = "bottom";
      drawing.fillText(
        `${latestSnapshot.service_floor_deg}° floor${latestSnapshot.service_floor_measured ? " (measured)" : ""}`,
        centreX,
        centreY - radiusForElevation(latestSnapshot.service_floor_deg, radius) - 4
      );
      drawing.textBaseline = "middle";
    }

    drawing.fillStyle = theme.label;
    drawing.font = `500 ${COMPASS_FONT_PX}px ${theme.type}`;
    drawing.textAlign = "center";
    for (const cardinal of CARDINAL_POINTS) {
      const point = project(cardinal.azimuth, 0, centreX, centreY, radius + 11);
      drawing.fillText(cardinal.label, point.x, point.y);
    }
  };

  // The sky the dish actually serves from: everything above the service floor,
  // measured from which satellites it used. The cross marks where the panel faces.
  const drawFieldOfView = (snapshot, centreX, centreY, radius) => {
    drawing.save();
    drawing.beginPath();
    drawing.arc(centreX, centreY, radiusForElevation(snapshot.service_floor_deg, radius), 0, Math.PI * 2);
    drawing.fillStyle = theme.field;
    drawing.fill();
    drawing.strokeStyle = theme.floor;
    drawing.lineWidth = 1;
    drawing.stroke();

    if (!snapshot.cone_is_assumed) {
      const aim = project(snapshot.cone_azimuth_deg, snapshot.cone_elevation_deg, centreX, centreY, radius);
      drawing.strokeStyle = theme.floor;
      drawing.beginPath();
      drawing.moveTo(aim.x - 5, aim.y);
      drawing.lineTo(aim.x + 5, aim.y);
      drawing.moveTo(aim.x, aim.y - 5);
      drawing.lineTo(aim.x, aim.y + 5);
      drawing.stroke();
    }
    drawing.restore();
  };

  const drawSatellites = (objects, centreX, centreY, radius) => {
    for (const object of objects) {
      if (object.in_cone) continue;
      const point = project(object.az, object.el, centreX, centreY, radius);
      drawing.beginPath();
      drawing.arc(point.x, point.y, ABOVE_DOT_PX, 0, Math.PI * 2);
      drawing.fillStyle = theme.aboveHorizon;
      drawing.fill();
    }

    for (const object of objects) {
      if (!object.in_cone) continue;
      const point = project(object.az, object.el, centreX, centreY, radius);
      drawing.beginPath();
      drawing.arc(point.x, point.y, USABLE_DOT_PX, 0, Math.PI * 2);
      drawing.fillStyle = theme.usable;
      drawing.fill();
    }
  };

  const servingSlot = () => shared.currentSlot();

  const drawServing = (objects, centreX, centreY, radius) => {
    const slot = servingSlot();
    if (!slot || slot.status !== "matched") return;
    const object = objects.find((candidate) => candidate.name === slot.best.satellite);
    if (!object) return;
    const point = project(object.az, object.el, centreX, centreY, radius);
    drawing.save();
    drawing.strokeStyle = theme.amber;
    drawing.fillStyle = theme.amber;
    drawing.lineWidth = 1.5;
    drawing.beginPath();
    drawing.moveTo(centreX, centreY);
    drawing.lineTo(point.x, point.y);
    drawing.stroke();
    drawing.beginPath();
    drawing.arc(point.x, point.y, SERVING_DOT_PX, 0, Math.PI * 2);
    drawing.fill();
    drawing.strokeStyle = theme.surface;
    drawing.lineWidth = 2;
    drawing.stroke();
    drawing.restore();
  };

  const render = () => {
    const size = canvas.clientWidth;
    if (!size) return;

    drawing.clearRect(0, 0, size, size);

    const centreX = size / 2;
    const centreY = size / 2;
    const radius = size / 2 - COMPASS_ROOM_PX;

    if (latestSnapshot && latestSnapshot.service_floor_deg > 0) {
      drawFieldOfView(latestSnapshot, centreX, centreY, radius);
    }
    drawGraticule(centreX, centreY, radius);
    if (latestSnapshot) {
      drawSatellites(latestSnapshot.objects || [], centreX, centreY, radius);
      drawServing(latestSnapshot.objects || [], centreX, centreY, radius);
    }
  };

  // ---- Readouts --------------------------------------------------------

  const setStripState = (state) => {
    if (!elements.strip) return;
    elements.strip.classList.remove("state-nominal", "state-caution", "state-alarm");
    if (state) elements.strip.classList.add(state);
  };

  const describeCone = (snapshot) => {
    const usable = snapshot.service_floor_measured
      ? `Dish serves from above ${snapshot.service_floor_deg}° (measured)`
      : `Dish uses the sky above ${snapshot.service_floor_deg}°`;
    if (snapshot.cone_is_assumed) return `${usable}, panel aim not reported yet`;
    const tiltDeg = Math.round(90 - snapshot.cone_elevation_deg);
    const compass = ["N", "NE", "E", "SE", "S", "SW", "W", "NW"][Math.round(snapshot.cone_azimuth_deg / 45) % 8];
    return `${usable}, panel tilted ${tiltDeg}° toward ${compass}`;
  };


  const applySnapshot = (snapshot) => {
    latestSnapshot = snapshot;

    const aboveHorizon = (snapshot.objects || []).length;
    setText(elements.inCone, snapshot.in_cone_count);
    setText(elements.above, aboveHorizon);

    setText(elements.coneNote, describeCone(snapshot));
    if (elements.coneNote) elements.coneNote.classList.toggle("is-assumed", Boolean(snapshot.cone_is_assumed));

    if (!snapshot.location_set) {
      setStripState("state-caution");
      setText(elements.headline, "No location set");
      setText(elements.subtext, "set it below");
    } else if (snapshot.tracked_count === 0) {
      setStripState("state-caution");
      setText(elements.headline, "No satellite elements yet");
      setText(elements.subtext, "waiting on Celestrak");
    } else if (snapshot.in_cone_count === 0) {
      setStripState("state-caution");
      setText(elements.headline, `Nothing above ${snapshot.service_floor_deg}°`);
      setText(elements.subtext, `${aboveHorizon} above the horizon`);
    } else {
      setStripState("state-nominal");
      setText(elements.headline,
        `${snapshot.in_cone_count} satellite${snapshot.in_cone_count === 1 ? "" : "s"} in view`);
      setText(elements.subtext, `${aboveHorizon} above the horizon, ${snapshot.tracked_count.toLocaleString("en-US")} tracked`);
    }

    render();
  };

  // ---- Location --------------------------------------------------------
  // Until the server knows where the dish is, the sky card asks. The browser's
  // own location only works on a secure page (http://localhost counts; a LAN
  // address like http://192.168.1.20:2101 doesn't), so typing it in is always
  // offered too.

  let locationSource = "";

  const setLocationStatus = (text, isError = false) => {
    setText(elements.locationStatus, text);
    if (elements.locationStatus) elements.locationStatus.classList.toggle("is-error", isError);
  };

  const showLocationPanel = (visible) => {
    if (!elements.locationPanel) return;
    elements.locationPanel.hidden = !visible;
    // Only a location saved from here can be changed from here.
    if (elements.changeLocation) {
      elements.changeLocation.hidden = locationSource !== "settings";
      elements.changeLocation.textContent = visible ? "Cancel" : "Change location";
    }
  };

  const applyLocation = (location) => {
    locationSource = location.source || "";
    if (location.location_set && elements.latitudeInput && elements.longitudeInput) {
      elements.latitudeInput.value = location.latitude_deg;
      elements.longitudeInput.value = location.longitude_deg;
    }
    showLocationPanel(!location.location_set);
  };

  const saveLocation = async (latitude, longitude) => {
    setLocationStatus("Saving…");
    try {
      const response = await fetch(LOCATION_URL, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ latitude_deg: latitude, longitude_deg: longitude }),
      });
      if (!response.ok) {
        setLocationStatus((await response.text()).trim() || `Failed (${response.status})`, true);
        return;
      }
      shared.publish("location", await response.json());
      setLocationStatus("");
    } catch (error) {
      setLocationStatus("Could not reach Houston", true);
    }
  };

  const roundCoordinate = (value) => Math.round(value * 100) / 100;

  const setUpLocationPanel = () => {
    if (!elements.locationPanel) return;

    if (!navigator.geolocation || !window.isSecureContext) {
      elements.useMyLocation.disabled = true;
      elements.geolocationHint.hidden = false;
      elements.geolocationHint.textContent =
        `Browser location only works on http://localhost:${window.location.port || 80}. Type it in below instead.`;
    } else {
      elements.useMyLocation.addEventListener("click", () => {
        setLocationStatus("Asking the browser…");
        navigator.geolocation.getCurrentPosition(
          (position) => {
            const latitude = roundCoordinate(position.coords.latitude);
            const longitude = roundCoordinate(position.coords.longitude);
            elements.latitudeInput.value = latitude;
            elements.longitudeInput.value = longitude;
            saveLocation(latitude, longitude);
          },
          (error) => {
            const reason = error.code === error.PERMISSION_DENIED ? "Location permission denied" : "Browser could not find a location";
            setLocationStatus(`${reason}. Type it in below instead.`, true);
          },
          { enableHighAccuracy: false, timeout: 15000, maximumAge: 600000 },
        );
      });
    }

    elements.locationForm.addEventListener("submit", (event) => {
      event.preventDefault();
      saveLocation(Number(elements.latitudeInput.value), Number(elements.longitudeInput.value));
    });

    if (elements.changeLocation) {
      elements.changeLocation.addEventListener("click", () => showLocationPanel(elements.locationPanel.hidden));
    }
  };

  // ---- Serving satellite ------------------------------------------------

  const secondsToHandover = () => {
    const into = ((Date.now() / 1000 - SLOT_BOUNDARY_OFFSET) % SLOT_SECONDS + SLOT_SECONDS) % SLOT_SECONDS;
    return Math.ceil(SLOT_SECONDS - into);
  };

  const updateServingReadout = () => {
    if (!elements.servingLine) return;
    const enabled = Boolean(latestServing && latestServing.enabled);
    elements.servingLine.hidden = !enabled;
    if (!enabled) return;

    const slot = servingSlot();
    const handover = `handover in ${secondsToHandover()} s`;
    if (slot && slot.status === "matched") {
      const live = ((latestSnapshot && latestSnapshot.objects) || []).find((object) => object.name === slot.best.satellite);
      const position = live || slot.best;
      setText(elements.servingName, slot.best.satellite);
      setText(elements.servingDetail, `${Math.round(position.el)}° up, bearing ${Math.round(position.az)}°, ${handover}`);
    } else {
      setText(elements.servingName, "");
      const reason = slot ? SERVING_STATUS_TEXT[slot.status] || slot.status : "waiting for the first slot";
      setText(elements.servingDetail, `${reason}, ${handover}`);
    }
  };

  window.addEventListener("resize", () => {
    resizeCanvas();
    render();
  });

  resizeCanvas();
  render();
  setUpLocationPanel();
  window.addEventListener("houston:sky", (event) => applySnapshot(event.detail));
  window.addEventListener("houston:location", (event) => applyLocation(event.detail));
  window.addEventListener("houston:serving", (event) => {
    latestServing = event.detail;
    render();
    updateServingReadout();
  });
  if (shared.location) applyLocation(shared.location);
  if (shared.sky) applySnapshot(shared.sky);
  if (shared.serving) latestServing = shared.serving;
  setInterval(updateServingReadout, 1000);
})();
