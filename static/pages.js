(() => {
  "use strict";

  // Opens other pages inside the dashboard, so the move there and back can be animated.
  // flight.js adds the sky and descent.js the diagnostics, each with load, go (leave the dashboard) and back.
  const MAX_FRAME_MS = 50; // a slow frame delays a move instead of skipping part of it
  const SCROLLED_PX = 40; // further down than this, the page fades to the top first
  const FADE_MS = 160;

  const topbar = document.querySelector(".topbar");
  const aside = [document.querySelector(".hero-grid"), document.querySelector(".deck")];
  if (!window.houstonScene || window.matchMedia("(prefers-reduced-motion: reduce)").matches) return;

  const shared = window.houstonSky;
  const moves = {};
  const titles = { "/": document.title };
  let bound = "/"; // the page on show or on its way in
  let open = null; // the page the dashboard has made way for, until the dashboard is all the way back
  let sizeAtStart = "";

  const pages = (window.houstonPages = {});
  const windowSize = () => `${window.innerWidth}x${window.innerHeight}`;
  const scrollToTop = () => window.scrollTo({ top: 0, behavior: "instant" });
  const fadePage = (opacity) => document.body.animate({ opacity }, { duration: FADE_MS, fill: "forwards" }).finished;

  // ---- For the moves ---------------------------------------------------------

  pages.share = (progress, [start, end]) => Math.min(1, Math.max(0, (progress - start) / (end - start)));
  pages.ease = (t) => (t < 0.5 ? 4 * t ** 3 : 1 - (-2 * t + 2) ** 3 / 2);
  pages.soften = (t) => t * t * (3 - 2 * t);

  // Runs progress between 0 (the dashboard) and 1 (the other page); it can turn round at any moment.
  pages.track = (durationMs, draw) => {
    let frame = 0, lastFrame = 0;
    const track = { progress: 0, forward: false };
    const tick = (now) => {
      const step = Math.min(now - lastFrame, MAX_FRAME_MS) / durationMs;
      lastFrame = now;
      track.progress = Math.min(1, Math.max(0, track.progress + (track.forward ? step : -step)));
      if (track.progress !== (track.forward ? 1 : 0)) frame = requestAnimationFrame(tick);
      draw(track.progress);
    };
    track.start = () => {
      cancelAnimationFrame(frame);
      lastFrame = performance.now();
      frame = requestAnimationFrame(tick);
    };
    return track;
  };

  // Goes to the top of the page, behind a short fade when that is far away.
  pages.goToTop = async (whileFaded) => {
    if (window.scrollY > SCROLLED_PX) {
      const faded = await fadePage([1, 0]);
      if (whileFaded) whileFaded();
      scrollToTop();
      faded.cancel();
      fadePage([0, 1]).then((animation) => animation.cancel());
    }
    scrollToTop();
  };

  pages.fetchPage = async (path) => {
    const response = await fetch(path);
    if (!response.ok) throw new Error(`${response.status} ${response.statusText}`);
    const page = new DOMParser().parseFromString(await response.text(), "text/html");
    titles[path] = page.title;
    if (bound === path) document.title = page.title;
    return page;
  };

  pages.loadScript = (src) => new Promise((resolve, reject) => {
    const script = document.createElement("script");
    script.src = src;
    script.onload = resolve;
    script.onerror = () => reject(new Error(`could not load ${src}`));
    document.head.appendChild(script);
  });

  // Loads a page once. If that fails, the browser opens it the normal way.
  const load = (path) => (moves[path].loading = moves[path].loading || moves[path].load());
  pages.ready = async (path) => {
    try {
      await load(path);
      return true;
    } catch (error) {
      console.warn(`opening ${path} the normal way instead`, error);
      window.location.replace(path);
      return false;
    }
  };

  // A move calls this when the dashboard is all the way back.
  pages.done = () => {
    open = null;
    for (const part of aside) part.inert = false;
    if (windowSize() !== sizeAtStart) window.dispatchEvent(new Event("resize"));
    if (bound !== "/") show(bound);
  };

  // ---- Navigation ------------------------------------------------------------

  const show = (path) => {
    bound = path;
    if (titles[path]) document.title = titles[path];
    for (const link of topbar.querySelectorAll(".pages a")) {
      if (link.getAttribute("href") === path) link.setAttribute("aria-current", "page");
      else link.removeAttribute("aria-current");
    }
    if (path === "/") return moves[open].back();
    if (!open) {
      open = path;
      sizeAtStart = windowSize();
      for (const part of aside) part.inert = true;
    }
    if (open === path) moves[path].go(); // otherwise done() starts it once the dashboard is back
  };
  const canShow = (path) => path === "/" || Boolean(moves[path] && (!open || open === path || bound === "/"));

  document.addEventListener("click", (event) => {
    if (event.defaultPrevented || event.button || event.metaKey || event.ctrlKey || event.shiftKey || event.altKey) return;
    const link = event.target.closest("a[href]"), path = link && link.getAttribute("href");
    if (!path || !canShow(path) || (path === "/" && bound === "/")) return;
    event.preventDefault();
    if (path === bound) return;
    history.scrollRestoration = "manual"; // otherwise back and forward jump to an old position during the move
    history.pushState(null, "", path);
    show(path);
  });
  window.addEventListener("popstate", () => {
    const path = window.location.pathname;
    if (path === bound) return;
    if (canShow(path)) show(path);
    else window.location.reload();
  });

  pages.add = (path, move) => {
    moves[path] = move;
    // Start loading as soon as someone aims for a link to it.
    for (const link of document.querySelectorAll(`a[href="${path}"]`)) {
      for (const kind of ["pointerenter", "touchstart", "focus"]) {
        link.addEventListener(kind, () => load(path).catch(() => {}), { passive: true });
      }
    }
  };
  shared.publish("page", "dashboard");
})();
