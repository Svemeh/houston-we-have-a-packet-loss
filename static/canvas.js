(() => {
  "use strict";

  const shared = (window.houstonSky = window.houstonSky || {});
  const EARLY_PX = 200; // how far outside the window a canvas is already kept up to date

  // Fits a canvas to its size on screen and clears it. Everything is drawn in CSS pixels.
  shared.prepareCanvas = (canvas) => {
    const ratio = window.devicePixelRatio || 1, { width, height } = canvas.getBoundingClientRect();
    const fine = [width, height].map((px) => Math.round(px * ratio));
    if (canvas.width !== fine[0] || canvas.height !== fine[1]) [canvas.width, canvas.height] = fine;
    const context = canvas.getContext("2d");
    context.setTransform(ratio, 0, 0, ratio, 0, 0);
    context.clearRect(0, 0, width, height);
    return { context, width, height };
  };

  // Returns a function that asks for a canvas to be drawn. That happens once, before the next frame, and not while the
  // canvas is out of view. A new size asks for it too.
  shared.painter = (canvas, draw) => {
    let inView = false, wanted = true, frame = 0;
    const paint = () => {
      frame = 0;
      if (!inView || !canvas.clientWidth) return;
      wanted = false;
      draw(shared.prepareCanvas(canvas));
    };
    const ask = () => {
      wanted = true;
      if (inView && !frame) frame = requestAnimationFrame(paint);
    };
    new ResizeObserver(ask).observe(canvas);
    new IntersectionObserver((entries) => {
      inView = entries[entries.length - 1].isIntersecting;
      if (wanted) ask();
    }, { rootMargin: `${EARLY_PX}px` }).observe(canvas);
    return ask;
  };
})();
