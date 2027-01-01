(() => {
  "use strict";

  const GAMES_URL = "/games";
  const MARK_URL = "/games/mark";
  const REFRESH_MS = 15000;
  const MIN_RATE_SECONDS = 600; // under 10 min played, a per-hour rate is a guess

  const byId = (id) => document.getElementById(id);
  const card = byId("games-card");
  if (!card) return;

  const status = byId("games-status");
  const markButtons = [...card.querySelectorAll("[data-mark]")];
  const undoButton = byId("games-undo");
  const hint = byId("games-hint");
  const totals = byId("games-totals");
  const rows = byId("games-rows");
  const tabs = byId("games-tabs");
  const recent = byId("games-recent");

  const TIME_FORMAT = new Intl.DateTimeFormat(undefined, { day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false });

  let latest = null;
  let list = "marks";

  function element(tag, className, text) {
    const node = document.createElement(tag);
    if (className) node.className = className;
    if (text != null) node.textContent = text;
    return node;
  }

  function formatPlayed(seconds) {
    const minutes = Math.floor(seconds / 60);
    return minutes < 60 ? `${minutes}m` : `${Math.floor(minutes / 60)}h ${String(minutes % 60).padStart(2, "0")}m`;
  }

  const formatDelay = (ms) => (ms >= 1000 ? `${(ms / 1000).toFixed(1)} s` : `${ms} ms`);

  function countCell(count, seconds) {
    const cell = element("td", "tabular-num", String(count));
    const rate = seconds >= MIN_RATE_SECONDS ? `${((count * 3600) / seconds).toFixed(1)}/h` : "—";
    cell.append(element("span", "games-rate", rate));
    return cell;
  }

  function spikeCell(spikes, seconds) {
    if (!seconds) return element("td", "games-none", "—");
    const cell = countCell(spikes.count, seconds);
    const notes = [];
    if (spikes.disconnects) notes.push(element("span", "is-disconnect", `${spikes.disconnects} dropped you`));
    if (spikes.lags) notes.push(element("span", "is-lag", `${spikes.lags} felt`));
    if (notes.length) {
      const line = element("div", "games-effect");
      line.append(...notes);
      cell.append(line);
    }
    cell.title = `${spikes.handover} of ${spikes.count} began at a satellite handover (about 1 in 15 would by chance), ${spikes.local} came with trouble on your own network`;
    return cell;
  }

  function describeSpike(spike) {
    const size = spike.lost && spike.delay_ms >= 1000 ? `no answer for ${formatDelay(spike.delay_ms)}` : `ping up to ${formatDelay(spike.delay_ms)}`;
    const where = spike.local ? ", on your own network" : spike.handover ? ", at a handover" : "";
    return size + where;
  }

  function describeMark(mark) {
    if (mark.cause) {
      const before = Math.max(0, Math.round((new Date(mark.time) - new Date(mark.cause.start)) / 1000));
      return `${describeSpike(mark.cause)}, ${before} s before`;
    }
    return mark.pinged ? "connection looked fine just before" : "no pings from just before";
  }

  function listLine(time, kind, label, text) {
    const line = element("div", "games-line");
    line.append(element("span", "games-time tabular-num", TIME_FORMAT.format(new Date(time))), element("span", `games-kind ${kind}`, label), element("span", "games-text", text));
    return line;
  }

  function renderList() {
    for (const tab of tabs.querySelectorAll("[data-list]")) {
      tab.classList.toggle("is-selected", tab.dataset.list === list);
      tab.setAttribute("aria-pressed", String(tab.dataset.list === list));
    }
    const lines =
      list === "marks"
        ? latest.marks.map((mark) => listLine(mark.time, `is-${mark.kind}`, mark.kind === "lag" ? "Lag" : "Disconnect", `${mark.game}: ${describeMark(mark)}`))
        : latest.big_spikes.map((spike) => listLine(spike.start, "", "Spike", `${spike.game}: ${describeSpike(spike)}`));
    recent.replaceChildren(...(lines.length ? lines : [element("div", "games-line games-text", list === "marks" ? "Nothing marked yet" : "None yet")]));
  }

  function render(view) {
    latest = view;
    const current = view.current;
    const hotkeys = view.hotkeys || {};
    card.hidden = !view.supported && !view.games.length;
    status.textContent = current ? `Playing ${current.game}${current.normal_ms ? ` · normal ping ${Math.round(current.normal_ms)} ms` : ""}` : view.supported ? "No game running" : "Game detection needs Windows";
    status.classList.toggle("is-playing", Boolean(current));
    for (const button of markButtons) {
      button.hidden = !view.supported;
      button.disabled = !current;
      button.title = hotkeys[button.dataset.mark] ? `${hotkeys[button.dataset.mark]} in game` : "";
    }
    undoButton.hidden = !(current && ((current.disconnects || []).length || (current.lags || []).length));
    hint.textContent = [hotkeys.disconnect && `${hotkeys.disconnect} disconnect`, hotkeys.lag && `${hotkeys.lag} lag`].filter(Boolean).join(" · ");

    totals.hidden = tabs.hidden = recent.hidden = !view.games.length;
    rows.replaceChildren(
      ...view.games.map((game) => {
        const row = element("tr", current && current.game === game.game ? "is-playing" : "");
        const name = element("td", "games-name", game.game);
        name.title = `${game.game}, ${game.sessions} session${game.sessions === 1 ? "" : "s"}`;
        row.append(
          name,
          element("td", "tabular-num", formatPlayed(game.played_s)),
          countCell(game.disconnects, game.played_s),
          countCell(game.lags, game.played_s),
          spikeCell(game.spikes.double, game.pinged_s),
          spikeCell(game.spikes.big, game.pinged_s),
          spikeCell(game.spikes.dropouts, game.pinged_s),
        );
        return row;
      }),
    );
    renderList();
  }

  async function call(url, options) {
    try {
      const response = await fetch(url, { cache: "no-store", ...options });
      if (!response.ok) throw new Error((await response.text()).trim() || response.statusText);
      render(await response.json());
    } catch (error) {
      console.error("games request failed", error);
      status.textContent = `Failed: ${error.message}`;
      status.classList.remove("is-playing");
    }
  }

  const refresh = () => call(GAMES_URL);
  const change = (method, body) => call(MARK_URL, { method, headers: { "Content-Type": "application/json" }, body: body && JSON.stringify(body) });

  for (const button of markButtons) button.addEventListener("click", () => change("POST", { kind: button.dataset.mark }));
  undoButton.addEventListener("click", () => change("DELETE"));
  tabs.addEventListener("click", (event) => {
    const tab = event.target.closest("[data-list]");
    if (!tab || !latest) return;
    list = tab.dataset.list;
    renderList();
  });
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) refresh();
  });
  setInterval(() => {
    if (!document.hidden) refresh();
  }, REFRESH_MS);
  refresh();
})();
