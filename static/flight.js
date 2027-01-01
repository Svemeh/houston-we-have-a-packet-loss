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
  const SCRIPTS = ["/vendor/topojson-client.min.js", "/globe.js"];

  const root = document.documentElement;
  const hero = document.getElementById("hero");
  const topbar = hero && hero.querySelector(".topbar");
  const drawnLayers = document.querySelectorAll(".scene, .path");
  const readout = document.getElementById("readout");
  const drawing = window.houstonScene;
  const pages = window.houstonPages;
  if (!pages) return;
  const { share, ease, soften } = pages;

  const readoutHome = document.createComment("readout");
  let sky = null;
  let from = null;
  let scrollbar = 0;
  let turns = 0; // counts changes of direction, so a slow start can tell it is out of date

  // ---- Loading ---------------------------------------------------------------

  const load = async () => {
    const page = await pages.fetchPage("/sky");
    const main = document.importNode(page.querySelector(".sky-layout"), true);
    const slot = main.querySelector(".readout"); // the dashboard's own readout moves in here
    slot.replaceChildren();
    slot.removeAttribute("id");
    main.classList.add("is-embedded");
    main.inert = true;
    measureStage(main);
    topbar.appendChild(document.importNode(page.querySelector(".stage-hint"), true));
    hero.appendChild(main);
    for (const src of SCRIPTS) await pages.loadScript(src);
    const globe = window.houstonGlobe;
    if (!globe) throw new Error("the globe needs WebGL");
    const view = pose(main);
    await Promise.all([globe.ready, globe.loadMask(view.look.maskUrl)]);
    globe.fly(view, { travelled: 0, photo: 0.5, lines: 1 }); // draws once, so the textures are in place before the flight
    globe.sleep();
    sky = { main, slot, globe, stage: main.querySelector(".stage-column") };
  };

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

  const cue = (progress) => {
    root.classList.toggle("dock-sky", track.forward && progress > DOCK);
    root.classList.toggle("to-sky", track.forward || progress > PANELS_RETURN);
    root.classList.toggle("sky-arrived", track.forward && progress > ARRIVE);
  };

  const track = pages.track(FLIGHT_MS, (progress) => {
    const travelled = ease(share(progress, TRAVEL)), lines = share(progress, TAKE_OVER), photo = soften(share(progress, PHOTO));
    sky.globe.fly(from, { travelled, photo, lines });
    sky.stage.style.setProperty("--ground-fade", 1 - photo);
    sky.stage.style.opacity = share(progress, COVER);
    for (const layer of drawnLayers) layer.style.opacity = 1 - lines;
    document.body.style.paddingRight = `${scrollbar * (1 - travelled)}px`;
    cue(progress);
    if (track.forward && progress === 1) arrive();
    else if (!track.forward && progress === 0) finish();
  });

  // Hides the page's scrollbar without letting the page jump sideways.
  const holdPage = () => {
    scrollbar = window.innerWidth - root.clientWidth;
    root.classList.add("is-moving", "is-flying");
    document.body.style.paddingRight = `${scrollbar}px`;
  };

  const arrive = () => {
    root.classList.remove("is-moving", "is-flying");
    root.classList.add("is-sky");
    document.body.style.paddingRight = "";
    sky.globe.land();
    sky.main.inert = false;
  };

  const finish = () => {
    root.classList.remove("is-moving", "is-flying", "to-sky", "dock-sky", "sky-arrived");
    for (const layer of drawnLayers) layer.style.opacity = "";
    document.body.style.paddingRight = "";
    if (sky) {
      sky.globe.sleep();
      sky.main.classList.remove("is-shown");
      if (readoutHome.isConnected) {
        readout.replaceWith(sky.slot);
        readoutHome.replaceWith(readout);
      }
    }
    drawing.release();
    pages.done();
  };

  const go = async () => {
    const turn = ++turns;
    track.forward = true;
    if (!root.classList.contains("is-moving")) {
      await pages.goToTop(() => root.classList.add("to-sky"));
      if (turn !== turns) return;
      holdPage();
    }
    root.classList.add("to-sky");
    if (!(await pages.ready("/sky")) || turn !== turns) return;
    if (!readoutHome.isConnected) {
      readout.replaceWith(readoutHome);
      sky.slot.replaceWith(readout);
    }
    if (track.progress === 0) {
      measureStage(sky.main);
      from = pose(sky.main);
      sky.globe.reset();
    }
    drawing.hold();
    sky.main.classList.add("is-shown");
    sky.globe.wake();
    track.start();
  };

  const back = async () => {
    const turn = ++turns;
    track.forward = false;
    if (track.progress === 0) return finish();
    if (root.classList.contains("is-sky")) {
      root.classList.remove("sky-arrived", "dock-sky");
      sky.main.inert = true;
      await sky.globe.settle();
      if (turn !== turns) return;
      await pages.goToTop();
      if (turn !== turns) return;
      root.classList.remove("is-sky");
      holdPage();
      drawing.refresh();
      from = pose(sky.main);
      document.body.style.paddingRight = "";
    }
    track.start();
  };

  pages.add("/sky", { load, go, back });
})();
