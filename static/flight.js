(() => {
  "use strict";

  // The move between the dashboard and the sky: the drawn Earth becomes the real globe in place, and the camera flies
  // to the sky view.
  const FLIGHT_MS = 1700;
  // What happens when, as shares of the flight. The way back runs through them in reverse.
  const COVER = [0, 0.06]; // the globe, drawn like the dashboard, covers the drawing
  const TAKE_OVER = [0.06, 0.17]; // the drawing's glow and lines fade out below it
  const TRAVEL = [0.12, 1]; // the camera moves
  const PHOTO = [0.2, 0.86]; // the dots turn into the photo
  const CUES = { dashboard: { panels: 0.58, dock: 0 }, sky: { panels: 0.75, dock: 0.1 } };

  const { moves, sky, share, ease, soften } = window.houstonPages;
  let drawnLayers = [];

  moves.push({
    between: ["dashboard", "sky"],
    ms: FLIGHT_MS,
    cues: CUES,
    begin() {
      drawnLayers = document.querySelectorAll(".scene, .path");
    },
    draw(progress) {
      const lines = share(progress, TAKE_OVER);
      sky.fly(window.houstonScene.view(), {
        travelled: ease(share(progress, TRAVEL)),
        photo: soften(share(progress, PHOTO)),
        haze: lines,
        link: lines,
        shown: share(progress, COVER),
      });
      for (const layer of drawnLayers) layer.style.opacity = 1 - lines;
    },
    finish() {
      for (const layer of drawnLayers) layer.style.opacity = "";
    },
  });
})();
