(() => {
  "use strict";

  // Opens the sky without leaving the dashboard: the panels move away, the drawn
  // Earth becomes the real globe in place, and the camera flies to the sky view.
  const FLIGHT_MS = 1700;
  // What happens when, as shares of the flight. The way back runs through them in reverse.
  const COVER = [0, 0.06]; // the globe, drawn like the dashboard, covers the drawing
  const TAKE_OVER = [0.06, 0.17]; // the drawing's glow and lines fade out below it
  const TRAVEL = [0.12, 1]; // the camera moves
  const PHOTO = [0.2, 0.86]; // the dots turn into the photo
  const ARRIVE = 0.75; // the sky's controls appear
  const PANELS_RETURN = 0.42; // the dashboard's panels are back from here
  const DOCK = 0.1; // the right-hand panel changes its contents from here; on the way back it does so at once
  const MAX_FRAME_MS = 50; // a slow frame delays the flight instead of skipping part of it
  const SCROLLED_PX = 40; // further down than this, the page fades to the top first
  const FADE_MS = 160;
  const SCRIPTS = ["/vendor/topojson-client.min.js", "/globe.js"];

  const root = document.documentElement;
  const hero = document.getElementById("hero");
  const topbar = hero && hero.querySelector(".topbar");
  const panels = hero && hero.querySelector(".hero-grid");
  const deck = document.querySelector(".deck");
  const drawnLayers = document.querySelectorAll(".scene, .path");
  const readout = document.getElementById("readout");
  const drawing = window.houstonScene;
  if (!hero || !drawing || window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;

  const dashboardTitle = document.title;
  const readoutHome = document.createComment("readout");
  let loading = null;
  let sky = null;
  let boundForSky = false;
  let progress = 0; // 0 is the dashboard, 1 is the sky
  let from = null;
  let scrollbar = 0;
  let frame = 0;
  let lastFrame = 0;
  let sizeAtStart = "";

  const share = ([start, end]) => Math.min(1, Math.max(0, (progress - start) / (end - start)));
  const ease = (t) => (t < 0.5 ? 4 * t ** 3 : 1 - (-2 * t + 2) ** 3 / 2);
  const soften = (t) => t * t * (3 - 2 * t);
  const windowSize = () => `${window.innerWidth}x${window.innerHeight}`;
  const scrollToTop = () => window.scrollTo({ top: 0, behavior: "instant" });

  // ---- Loading ---------------------------------------------------------------

  const loadScript = (src) => new Promise((resolve, reject) => {
    const script = document.createElement("script");
    script.src = src;
    script.onload = resolve;
    script.onerror = () => reject(new Error(`could not load ${src}`));
    document.head.appendChild(script);
  });

  const loadSky = async () => {
    const response = await fetch("/sky");
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    const page = new DOMParser().parseFromString(await response.text(), "text/html");
    const main = document.importNode(page.querySelector(".sky-layout"), true);
    const slot = main.querySelector(".readout"); // the dashboard's own readout moves in here
    slot.replaceChildren();
    slot.removeAttribute("id");
    main.classList.add("is-embedded");
    main.inert = true;
    measureStage(main);
    topbar.appendChild(document.importNode(page.querySelector(".stage-hint"), true));
    hero.appendChild(main);
    for (const src of SCRIPTS) await loadScript(src);
    const globe = window.houstonGlobe;
    if (!globe) throw new Error("the globe needs WebGL");
    const view = pose(main);
    await Promise.all([globe.ready, globe.loadMask(view.look.maskUrl)]);
    globe.fly(view, { travelled: 0, photo: 0.5, lines: 1 }); // draws once, so the textures are in place before the flight
    globe.sleep();
    sky = { main, slot, globe, stage: main.querySelector(".stage-column"), title: page.title };
    return sky;
  };
  const prepare = () => (loading = loading || loadSky());

  const measureStage = (main) => {
    main.style.setProperty("--bar", `${topbar.offsetHeight}px`);
    main.style.setProperty("--hero", `${hero.offsetHeight}px`);
  };

  // The dashboard's view of the Earth, in the globe stage's own pixels.
  const pose = (main) => {
    const view = drawing.view();
    return { ...view, y: view.y - parseFloat(main.style.getPropertyValue("--bar")) };
  };

  // ---- Flight ----------------------------------------------------------------

  const cue = () => {
    root.classList.toggle("dock-sky", boundForSky && progress > DOCK);
    root.classList.toggle("to-sky", boundForSky || progress > PANELS_RETURN);
    root.classList.toggle("sky-arrived", boundForSky && progress > ARRIVE);
  };

  const fly = (now) => {
    const step = Math.min(now - lastFrame, MAX_FRAME_MS) / FLIGHT_MS;
    lastFrame = now;
    progress = Math.min(1, Math.max(0, progress + (boundForSky ? step : -step)));
    const travelled = ease(share(TRAVEL)), lines = share(TAKE_OVER), photo = soften(share(PHOTO));
    sky.globe.fly(from, { travelled, photo, lines });
    sky.stage.style.setProperty("--ground-fade", 1 - photo);
    sky.stage.style.opacity = share(COVER);
    for (const layer of drawnLayers) layer.style.opacity = 1 - lines;
    document.body.style.paddingRight = `${scrollbar * (1 - travelled)}px`;
    cue();
    if (boundForSky && progress === 1) arrive();
    else if (!boundForSky && progress === 0) finish();
    else frame = requestAnimationFrame(fly);
  };
  const start = () => {
    cancelAnimationFrame(frame);
    lastFrame = performance.now();
    frame = requestAnimationFrame(fly);
  };

  // Hides the page's scrollbar without letting the page jump sideways.
  const holdPage = () => {
    scrollbar = window.innerWidth - root.clientWidth;
    root.classList.add("is-moving");
    document.body.style.paddingRight = `${scrollbar}px`;
  };

  const arrive = () => {
    root.classList.replace("is-moving", "is-sky");
    document.body.style.paddingRight = "";
    sky.globe.land();
    sky.main.inert = false;
  };

  const finish = () => {
    root.classList.remove("is-moving", "to-sky", "dock-sky", "sky-arrived");
    for (const layer of drawnLayers) layer.style.opacity = "";
    document.body.style.paddingRight = "";
    panels.inert = deck.inert = false;
    if (sky) {
      sky.globe.sleep();
      sky.main.classList.remove("is-shown");
      if (readoutHome.isConnected) {
        readout.replaceWith(sky.slot);
        readoutHome.replaceWith(readout);
      }
    }
    drawing.release();
    if (windowSize() !== sizeAtStart) window.dispatchEvent(new Event("resize"));
  };

  const fadePage = (opacity) => document.body.animate({ opacity }, { duration: FADE_MS, fill: "forwards" }).finished;

  const toSky = async () => {
    boundForSky = true;
    markPage("/sky");
    if (!root.classList.contains("is-moving")) {
      sizeAtStart = windowSize();
      if (window.scrollY > SCROLLED_PX) {
        const faded = await fadePage([1, 0]);
        root.classList.add("to-sky");
        scrollToTop();
        faded.cancel();
        fadePage([0, 1]).then((animation) => animation.cancel());
        if (!boundForSky) return finish();
      }
      scrollToTop();
      holdPage();
      panels.inert = deck.inert = true;
    }
    root.classList.add("to-sky");
    try {
      await prepare();
    } catch (error) {
      console.warn("opening the sky page instead", error);
      window.location.replace("/sky");
      return;
    }
    if (!boundForSky) return;
    document.title = sky.title;
    if (!readoutHome.isConnected) {
      readout.replaceWith(readoutHome);
      sky.slot.replaceWith(readout);
    }
    if (progress === 0) {
      measureStage(sky.main);
      from = pose(sky.main);
      sky.globe.reset();
    }
    drawing.hold();
    sky.main.classList.add("is-shown");
    sky.globe.wake();
    start();
  };

  const toDashboard = async () => {
    boundForSky = false;
    markPage("/");
    if (progress === 0) return finish();
    if (root.classList.contains("is-sky")) {
      root.classList.remove("sky-arrived", "dock-sky");
      sky.main.inert = true;
      await sky.globe.settle();
      if (boundForSky) return;
      scrollToTop();
      root.classList.remove("is-sky");
      holdPage();
      drawing.refresh();
      from = pose(sky.main);
      document.body.style.paddingRight = "";
    }
    start();
  };

  // ---- Navigation ------------------------------------------------------------

  const markPage = (path) => {
    if (path === "/") document.title = dashboardTitle;
    for (const link of topbar.querySelectorAll(".pages a")) {
      if (link.getAttribute("href") === path) link.setAttribute("aria-current", "page");
      else link.removeAttribute("aria-current");
    }
  };

  document.addEventListener("click", (event) => {
    if (event.defaultPrevented || event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    const link = event.target.closest("a[href]"), path = link && link.getAttribute("href");
    if (path !== "/sky" && !(path === "/" && boundForSky)) return;
    event.preventDefault();
    if ((path === "/sky") === boundForSky) return;
    history.pushState(null, "", path);
    if (path === "/sky") toSky();
    else toDashboard();
  });
  window.addEventListener("popstate", () => {
    const wantsSky = window.location.pathname === "/sky";
    if (wantsSky === boundForSky) return;
    if (wantsSky) toSky();
    else toDashboard();
  });

  // Start loading the globe as soon as someone aims for the link.
  for (const link of document.querySelectorAll('a[href="/sky"]')) {
    for (const kind of ["pointerenter", "touchstart", "focus"]) {
      link.addEventListener(kind, () => prepare().catch(() => {}), { passive: true });
    }
  }
})();
