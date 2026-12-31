(() => {
  "use strict";

  const GAMES_URL = "/games";
  const DISCONNECT_URL = "/games/disconnect";
  const REFRESH_MS = 15000;
  const MIN_RATE_SECONDS = 600; // under 10 min played, a per-hour rate is a guess
  const BAD_PEAK_MS = 150;

  const byId = (id) => document.getElementById(id);
  const card = byId("games-card");
  if (!card) return;

  const status = byId("games-status");
  const markButton = byId("games-mark");
  const undoButton = byId("games-undo");
  const hint = byId("games-hint");
  const table = byId("games-table");
  const rows = byId("games-rows");
  const recent = byId("games-recent");

  const TIME_FORMAT = new Intl.DateTimeFormat(undefined, { day: "2-digit", month: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false });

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

  function countCell(count, seconds) {
    const cell = element("td", "tabular-num", String(count));
    const rate = seconds >= MIN_RATE_SECONDS ? `${((count * 3600) / seconds).toFixed(1)}/h` : "—";
    cell.append(element("span", "games-rate", rate));
    return cell;
  }

  function describeConnection(disconnect) {
    if (!disconnect.measured_s) return "no ping data in the minute before";
    const parts = [];
    if (disconnect.lost_s) parts.push(`${disconnect.lost_s} s of pings lost`);
    if (disconnect.peak_rtt_ms >= BAD_PEAK_MS) parts.push(`ping up to ${Math.round(disconnect.peak_rtt_ms)} ms`);
    return parts.length ? `${parts.join(", ")} in the minute before` : "connection looked fine in the minute before";
  }

  function render(view) {
    card.hidden = !view.supported && !view.games.length;
    const current = view.current;
    status.textContent = current ? `Playing ${current.game}` : view.supported ? "No game running" : "Game detection needs Windows";
    status.classList.toggle("is-playing", Boolean(current));
    markButton.hidden = !view.supported;
    markButton.disabled = !current;
    undoButton.hidden = !(current && current.disconnects && current.disconnects.length);
    hint.textContent = view.hotkey ? `or ${view.hotkey} in game` : "";

    table.hidden = !view.games.length;
    rows.replaceChildren(
      ...view.games.map((game) => {
        const row = element("tr", current && current.game === game.game ? "is-playing" : "");
        const name = element("td", "games-name", game.game);
        name.title = `${game.game}, ${game.sessions} session${game.sessions === 1 ? "" : "s"}`;
        row.append(
          name,
          element("td", "tabular-num", formatPlayed(game.played_s)),
          countCell(game.disconnects, game.played_s),
          countCell(game.connection_drops, game.measured_s),
          countCell(game.lag_spikes, game.measured_s),
        );
        return row;
      }),
    );

    recent.hidden = !view.disconnects.length;
    recent.replaceChildren(
      ...view.disconnects.map((disconnect) => {
        const line = element("div", "games-disconnect");
        line.append(
          element("span", "games-time tabular-num", TIME_FORMAT.format(new Date(disconnect.time))),
          element("span", "games-text", `${disconnect.game}: ${describeConnection(disconnect)}`),
        );
        return line;
      }),
    );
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
  const change = (method) => call(DISCONNECT_URL, { method, headers: { "Content-Type": "application/json" }, body: "{}" });

  markButton.addEventListener("click", () => change("POST"));
  undoButton.addEventListener("click", () => change("DELETE"));
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) refresh();
  });
  setInterval(() => {
    if (!document.hidden) refresh();
  }, REFRESH_MS);
  refresh();
})();
