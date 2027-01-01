(() => {
  "use strict";

  // The move between the diagnostics and the sky. Both show the dish talking to its satellite, so that link is the
  // anchor: the chain's hop up to the satellite becomes the beam on the globe, and the Earth rises out of the line
  // under the chain.
  const ASCENT_MS = 1700;
  // What happens when, as shares of the ascent. The way back runs through them in reverse.
  const EARTH = [0, 0.22]; // the globe fades in under the line, drawn like the dashboard's
  const CHAIN = [0.04, 0.36]; // the rest of the chain fades out
  const TRAVEL = [0.08, 1]; // the camera moves
  const PHOTO = [0.25, 0.88]; // the dots turn into the photo
  const LINK = [0.04, 0.56]; // the link moves to where the satellite really is
  const NAME_UP = [0.04, 0.34]; // the satellite's name moves up first, then over it
  const NAME_OVER = [0.22, 0.56];
  const BEAM = [0.5, 0.6]; // the globe's own beam fades in on top
  const LINK_OUT = [0.58, 0.68];
  const CUES = { diagnostics: { panels: 0.72 }, sky: { panels: 0.75, dock: 0.1 } };

  // What the link looks like when the globe takes over.
  const BEAM_PX = 1.5;
  const DISH_SCALE = 0.43;
  const NAME_SCALE = 15 / 13;
  const NAME_LIFT_PX = 18.7;

  const shared = window.houstonSky;
  const hero = document.getElementById("hero");
  const { moves, diagnostics, sky, share, ease, soften } = window.houstonPages;
  let chain, overlay, copy, link, down, leg, dish, satellite, name;
  let from = null; // the Earth under the chain, turned so that the dish stands where the chain has it
  let start = null; // the chain before it moves
  let target; // where the globe has the satellite, null if it does not know
  let isStale = false; // the chain has changed since it was copied

  const mix = (from, to, t) => from + (to - from) * t;
  const point = (x, y) => ({ x: Number(x), y: Number(y) });
  const centre = ({ mark }) => point(mark.getAttribute("cx"), mark.getAttribute("cy"));
  const put = (node, at, scale) => node.setAttribute("transform", `translate(${at.x} ${at.y}) scale(${scale})`);

  // Copies the chain as it looks now, and takes the link to the satellite out of the copy to move on its own. The way
  // down to the PoP stays in the copy.
  const copyChain = () => {
    const parts = [...chain.svg.children], { satellite: end } = chain;
    const box = chain.svg.getBoundingClientRect(), outer = hero.getBoundingClientRect();
    const corner = point(box.left - outer.left, box.top - outer.top);
    copy = chain.svg.cloneNode(true);
    copy.removeAttribute("id");
    Object.assign(copy.style, { left: `${corner.x}px`, top: `${corner.y}px`, width: `${box.width}px`, height: `${box.height}px` });

    [down, dish, satellite, name] = [chain.hops.space.path, chain.nodes.dish.mark, end.mark, end.line].map((node) => copy.children[parts.indexOf(node)]);
    leg = down.cloneNode();
    link = document.createElementNS(copy.namespaceURI, "svg");
    link.append(leg, dish, satellite, name);
    for (const node of [dish, name]) for (const key of ["cx", "cy", "x", "y"]) node.removeAttribute(key);
    overlay.replaceChildren(copy, link);
    isStale = false;

    const layout = diagnostics.layout(), line = getComputedStyle(chain.hops.space.path);
    start = {
      ...layout,
      corner,
      dish: layout.place(centre(chain.nodes.dish)),
      satellite: layout.place(end.at),
      pop: centre(chain.nodes.pop),
      beside: point(end.line.getAttribute("x") - end.at.x, end.line.getAttribute("y") - end.at.y),
      nameWidth: name.getComputedTextLength(),
      colour: line.stroke,
      width: parseFloat(line.strokeWidth) * layout.scale,
    };

    const { up, right, toward } = shared.earth.axes(), { ground } = start;
    const turn = Math.asin((start.dish.x - ground.x) / ground.radius), cos = Math.cos(turn), sin = Math.sin(turn);
    from = {
      ...ground,
      up: up.map((value, i) => value * cos - right[i] * sin),
      right: right.map((value, i) => value * cos + up[i] * sin),
      toward,
    };
  };
  const markStale = () => (isStale = true);
  const watcher = new MutationObserver(markStale);
  window.addEventListener("resize", markStale);

  const draw = (progress) => {
    if (isStale) copyChain();
    const travelled = ease(share(progress, TRAVEL)), shown = share(progress, EARTH), rest = 1 - share(progress, CHAIN);
    const seen = sky.fly(from, { travelled, shown, haze: shown, photo: soften(share(progress, PHOTO)), link: share(progress, BEAM) });
    if (target !== null) target = seen.satellite || target || null;

    // The chain keeps standing on the dish and shrinks with the Earth.
    const { zoom } = seen, { corner } = start, scale = start.scale * zoom;
    const ride = ({ x, y }) => ({ x: seen.dish.x + (x - start.dish.x) * zoom, y: seen.dish.y + (y - start.dish.y) * zoom });
    const moved = ride(corner);
    copy.style.transform = travelled ? `translate(${moved.x - corner.x}px, ${moved.y - corner.y}px) scale(${zoom})` : "none";
    copy.style.opacity = rest;
    overlay.style.clipPath = diagnostics.cut(rest);

    // The link lets go of it and turns to the satellite's real place.
    const t = target ? soften(share(progress, LINK)) : 0, foot = seen.dish, top = ride(start.satellite);
    const at = target ? { x: mix(top.x, target.x, t), y: mix(top.y, target.y, t) } : top;
    link.style.opacity = target ? 1 - share(progress, LINK_OUT) : rest;
    leg.setAttribute("d", `M${foot.x} ${foot.y}L${at.x} ${at.y}`);
    leg.style.stroke = `color-mix(in srgb, var(--amber) ${100 * t}%, ${start.colour})`;
    leg.style.strokeWidth = `${mix(start.width * zoom, BEAM_PX, t)}px`;
    put(dish, foot, mix(scale, DISH_SCALE, t));
    dish.style.fill = `color-mix(in srgb, var(--text) ${100 * t}%, var(--surface))`;
    put(satellite, at, mix(scale, 1, t));
    const { at: end, bend } = chain.satellite, dx = (at.x - top.x) / scale, dy = (at.y - top.y) / scale;
    down.setAttribute("d", `M${end.x + dx} ${end.y + dy}Q${bend.x + dx} ${bend.y + dy} ${start.pop.x} ${start.pop.y}`);

    const size = mix(scale, NAME_SCALE, t), up = target ? soften(share(progress, NAME_UP)) : 0, over = target ? soften(share(progress, NAME_OVER)) : 0;
    const x = mix(start.beside.x * size, (-start.nameWidth * size) / 2, over), y = mix(start.beside.y * size, -NAME_LIFT_PX, up);
    put(name, { x: at.x + x, y: at.y + y }, size);
  };

  moves.push({
    between: ["diagnostics", "sky"],
    ms: ASCENT_MS,
    cues: CUES,
    begin() {
      chain = window.houstonChain;
      target = undefined;
      overlay = document.createElement("div");
      overlay.className = "ascent";
      overlay.setAttribute("aria-hidden", "true");
      hero.append(overlay);
      copyChain();
      watcher.observe(chain.svg, { subtree: true, childList: true, characterData: true, attributes: true });
    },
    draw,
    finish() {
      watcher.disconnect();
      overlay.remove();
    },
  });
})();
