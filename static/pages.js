(() => {
  "use strict";

  // Holds the dashboard, the sky and the diagnostics in one tab, so the way from one to another can be animated.
  // On <html>, data-page is the page whose layout is in force ("moving" on the way between two), data-panels the page
  // whose panels are in, and data-dock what the glass on the right holds.
  const MAX_FRAME_MS = 50; // a slow frame delays a move instead of skipping part of it
  const SCROLLED_PX = 40; // further down than this, the page fades to the top first
  const FADE_MS = 160;

  // A page's own script can add: load (once, before its first move), leave (before a move away from it), and start and
  // stop (at both ends of every move it is part of, told whether it is the page we are on).
  const pages = {
    dashboard: { path: "/", dock: "incidents" },
    sky: { path: "/sky", dock: "satellite" },
    diagnostics: { path: "/diagnostics", dock: "none" },
  };

  // flight.js, descent.js and ascent.js add a move each: between which pages, for how long (ms), how much of the way is
  // done when the panels and the dock of either page come in (cues), and begin, draw (from 0 to 1) and finish.
  const moves = [];

  window.houstonPages = {
    ...pages,
    moves,
    share: (progress, [start, end]) => Math.min(1, Math.max(0, (progress - start) / (end - start))),
    ease: (t) => (t < 0.5 ? 4 * t ** 3 : 1 - (-2 * t + 2) ** 3 / 2),
    soften: (t) => t * t * (3 - 2 * t),
  };

  const root = document.documentElement;
  const hero = document.getElementById("hero"), topbar = hero.querySelector(".topbar"), dock = hero.querySelector(".dock");
  const shared = window.houstonSky;
  const host = root.dataset.page; // the page this tab was opened on
  let here = host; // the page we are on, or were on last
  let bound = host; // the page that is wanted
  let travelling = false;
  let turn = () => {};

  shared.publish("page", host);
  pages[host].title = document.title;

  // ---- Loading ---------------------------------------------------------------

  const scripts = new Map([...document.querySelectorAll("script[src]")].map((script) => [script.getAttribute("src"), null]));
  const addScript = (src) => {
    if (!scripts.has(src)) {
      scripts.set(src, new Promise((resolve, reject) => {
        const script = document.createElement("script");
        script.src = src;
        script.async = false; // they run in the order they are added
        script.onload = resolve;
        script.onerror = () => reject(new Error(`could not load ${src}`));
        document.head.append(script);
      }));
    }
    return scripts.get(src);
  };

  // Brings in what another page marks as its own with data-of, and the scripts that are not here yet.
  const bringIn = async (name) => {
    const response = await fetch(pages[name].path);
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    const source = new DOMParser().parseFromString(await response.text(), "text/html");
    pages[name].title = source.title;
    if (bound === name) document.title = source.title;
    for (const part of source.querySelectorAll("[data-of]")) {
      // The satellite readout exists once, so a second one comes in as an empty place for it.
      for (const twin of part.querySelectorAll("[id]")) {
        if (!document.getElementById(twin.id)) continue;
        twin.replaceChildren();
        twin.removeAttribute("id");
      }
      part.classList.add("is-away");
      part.inert = true;
      const place = part.closest(".topbar") ? topbar : part.closest(".hero") ? hero : document.body;
      place.append(document.importNode(part, true));
    }
    await Promise.all([...source.querySelectorAll("script[src]")].map((script) => addScript(script.getAttribute("src"))));
  };

  const ready = (name) => {
    const page = pages[name];
    page.ready = page.ready || (name === host ? Promise.resolve() : bringIn(name)).then(() => page.load && page.load());
    return page.ready;
  };

  // ---- Moving ----------------------------------------------------------------

  const mark = (key, value) => {
    if (root.dataset[key] !== value) root.dataset[key] = value;
  };

  // The glass keeps the size of what it held last. Coming back in, it takes its new size before it can be seen.
  const fillDock = (content) => {
    if (content !== "none") dock.dataset.holds = content;
    if (root.dataset.dock === "none") dock.getBoundingClientRect();
    mark("dock", content);
  };

  // Brings in the panels and the dock of the page that is wanted once it is near enough, and takes the others out.
  const cue = (cues, near) => {
    const { panels = Infinity, dock: docked = Infinity } = cues[bound] || {}, content = pages[bound].dock;
    mark("panels", near >= panels ? bound : "none");
    if (content !== root.dataset.dock && (content === "none" || near >= docked)) fillDock(content);
  };

  // Lets one page be used, if any, and the named ones be seen.
  const arrange = (usable, seen) => {
    for (const part of document.querySelectorAll("[data-of]")) {
      part.inert = part.dataset.of !== usable;
      part.classList.toggle("is-away", !seen.includes(part.dataset.of));
    }
  };

  const fadePage = (opacity) => document.body.animate({ opacity }, { duration: FADE_MS, fill: "forwards" }).finished;
  const goToTop = async () => {
    const jump = () => window.scrollTo({ top: 0, behavior: "instant" });
    if (window.scrollY > SCROLLED_PX) {
      const faded = await fadePage([1, 0]);
      jump();
      faded.cancel();
      fadePage([0, 1]).then((animation) => animation.cancel());
    }
    jump();
  };

  // Runs a move frame by frame and resolves with the end it reached. It turns round whenever another page is wanted;
  // for a page this move does not lead to, it takes the nearest way out.
  const follow = (move, start) => new Promise((resolve) => {
    let progress = start, last = performance.now();
    const frame = (now) => {
      const wanted = move.between.indexOf(bound), end = wanted < 0 ? Math.round(progress) : wanted;
      const step = Math.min(Math.max(0, now - last), MAX_FRAME_MS) / move.ms;
      last = now;
      progress = end ? Math.min(1, progress + step) : Math.max(0, progress - step);
      cue(move.cues, end ? progress : 1 - progress);
      move.draw(progress);
      if (progress === end) resolve(end);
      else requestAnimationFrame(frame);
    };
    frame(last);
  });

  const run = async (move) => {
    const start = move.between.indexOf(here), ends = move.between.map((name) => pages[name]);
    if (ends[start].leave) await ends[start].leave();
    await goToTop();
    arrange(null, move.between);
    mark("page", "moving");
    ends.forEach((page, i) => page.start && page.start(i === start));
    move.begin();
    const end = await follow(move, start);
    move.finish();
    here = move.between[end];
    arrange(here, [here]);
    mark("page", here);
    ends.forEach((page, i) => page.stop && page.stop(i === end));
  };

  // Goes to the page that is wanted. A click on the way only changes which one that is.
  const travel = async () => {
    if (travelling) return;
    travelling = true;
    try {
      while (here !== bound) {
        const goal = bound, move = moves.find(({ between }) => between.includes(here) && between.includes(goal));
        cue(move.cues, 0);
        arrange(null, [here]);
        const changed = new Promise((resolve) => (turn = resolve));
        await Promise.race([Promise.all([ready(here), ready(goal)]), changed]);
        if (bound === goal) await run(move);
      }
      cue({ [here]: { panels: 0, dock: 0 } }, 1);
      arrange(here, [here]);
    } catch (error) {
      console.warn(`opening the ${bound} the normal way instead`, error);
      window.location.replace(pages[bound].path);
    }
    travelling = false;
  };

  // ---- Navigation ------------------------------------------------------------

  const want = (name) => {
    if (name === bound) return;
    bound = name;
    if (pages[name].title) document.title = pages[name].title;
    for (const link of topbar.querySelectorAll(".pages a")) {
      if (link.getAttribute("href") === pages[name].path) link.setAttribute("aria-current", "page");
      else link.removeAttribute("aria-current");
    }
    shared.publish("page", name);
    turn();
    travel();
  };

  const nameOf = (path) => Object.keys(pages).find((name) => pages[name].path === path);
  const linked = (event) => {
    const link = event.target.closest && event.target.closest("a[href]");
    return link && nameOf(link.getAttribute("href"));
  };

  // Waits for the scripts after this one, which add what the pages and the moves need.
  const install = () => {
    document.addEventListener("click", (event) => {
      const name = linked(event);
      if (!name || event.defaultPrevented || event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
      event.preventDefault();
      if (name === bound) return;
      history.scrollRestoration = "manual"; // otherwise back and forward jump to an old position during the move
      history.pushState(null, "", pages[name].path);
      want(name);
    });
    window.addEventListener("popstate", () => want(nameOf(window.location.pathname) || bound));
    // Starts loading as soon as someone aims for a link to another page.
    for (const kind of ["pointerover", "touchstart", "focusin"]) {
      document.addEventListener(kind, (event) => {
        const name = linked(event);
        if (name && name !== bound) Promise.all([ready(here), ready(name)]).catch(() => {});
      }, { passive: true });
    }
  };
  if (!window.matchMedia("(prefers-reduced-motion: reduce)").matches) document.addEventListener("DOMContentLoaded", install);
})();
