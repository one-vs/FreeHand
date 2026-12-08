// What the page cannot do by itself: ask the system for a folder, hear the application menu, raise a hand when a
// turn ends in the background, show a notice and come to the front when it is clicked. The app answers on the
// page's own origin, behind the same sign-in as the rest of the local API.
(() => {
  "use strict";
  const PLATFORM = "__PLATFORM__", SMOKE = __SMOKE__;
  const call = async (method, ...args) => {
    const reply = await fetch("/desktop/call", { method: "POST", headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ method, args }) });
    const data = await reply.json().catch(() => ({}));
    if (!reply.ok) throw new Error(data.error || "The desktop app refused this operation.");
    return data.result;
  };
  const send = (method, ...args) => { call(method, ...args).catch(() => {}); };
  const orNull = (value) => (value ? value : null);
  const external = (href) => {
    try {
      const url = new URL(href, location.href);
      return /^https?:$/.test(url.protocol) && url.origin !== location.origin ? url.href : "";
    } catch { return ""; }
  };

  // the menu's commands: one stream, opened on first use, reopened by the browser when the service restarts
  const listeners = [];
  let commands = null;
  const listen = () => {
    if (commands) return;
    commands = new EventSource("/desktop/events");
    commands.onmessage = (event) => {
      let name, value;
      try { [name, value] = JSON.parse(event.data); } catch { return; }
      for (const listener of listeners) listener(name, value);
    };
  };

  window.freehandDesktop = Object.freeze({
    platform: PLATFORM,
    pickFolder: () => call("PickFolder").then(orNull),
    lastFolder: () => call("LastFolder").then(orNull),
    setShortcuts: (keys) => call("SetShortcuts", keys),
    saveAs: (name) => call("SaveAs", String(name)).then(orNull),
    restartService: () => call("RestartService"),
    checkUpdates: () => call("CheckUpdates"),
    saveUIState: (changes) => call("SaveUIState", changes),
    ackUIState: (changes) => call("AckUIState", changes),
    rememberFolder: (folder) => send("RememberFolder", folder === null ? null : String(folder)),
    attention: () => send("Attention"),
    focus: () => send("Focus"),
    notify: (title, body, id, look) => send("Notify", String(title || ""), String(body || ""), String(id || ""),
      { ok: Boolean(look && look.ok), dark: Boolean(look && look.dark), lang: String((look && look.lang) || "") }),
    // the system WebView does not say where a dropped file is on disk: the page reads its contents instead
    pathFor: () => "",
    thumbnailFor: async (file) => {
      const path = window.freehandDesktop.pathFor(file);
      return path ? call("FileThumbnail", path).catch(() => "") : "";
    },
    onCommand: (listener) => { listeners.push(listener); listen(); },
  });

  // The window shows Freehand's own page and nothing else: links the model writes open in the browser.
  addEventListener("click", (event) => {
    const link = event.target && event.target.closest && event.target.closest("a[href]");
    const url = link && external(link.getAttribute("href"));
    if (url) { event.preventDefault(); send("OpenURL", url); }
  }, true);
  const open = window.open.bind(window);
  window.open = (target, ...rest) => {
    const url = external(String(target || ""));
    if (url) { send("OpenURL", url); return null; }
    return open(target, ...rest);
  };

  if (SMOKE) {
    addEventListener("load", () => {
      const started = Date.now();
      const ready = () => typeof view !== "undefined" && Boolean(view.overview);
      const check = () => {
        if (!ready() && Date.now() - started < 10000) { setTimeout(check, 100); return; }
        const names = ["pickFolder", "lastFolder", "setShortcuts", "saveAs", "restartService", "checkUpdates",
          "saveUIState", "ackUIState", "thumbnailFor", "rememberFolder", "attention", "focus", "notify"];
        const bridge = names.filter((name) => typeof window.freehandDesktop[name] === "function");
        const report = { title: document.title, page: Boolean(document.getElementById("app")),
          ready: ready(), bridge: bridge.length, origin: location.origin,
          signedIn: !location.search.includes("token=") };
        const within = (ms, promise) => Promise.race([promise,
          new Promise((resolve) => setTimeout(() => resolve(-1), ms))]);
        // a session's event stream, and a command from the app, must arrive while their streams are open
        const stream = call("SmokeSession").then((id) => within(5000, new Promise((resolve) => {
          const opened = Date.now(), events = new EventSource(`/api/sessions/${id}/events`);
          events.onmessage = () => { events.close(); resolve(Date.now() - opened); };
        }))).catch((error) => { report.streamError = String(error); return -1; });
        const command = within(5000, new Promise((resolve) => {
          const asked = Date.now();
          window.freehandDesktop.onCommand((name) => { if (name === "smoke") resolve(Date.now() - asked); });
          setTimeout(() => send("SmokeTell"), 300);
        }));
        Promise.all([stream, command]).then(([streamMs, commandMs]) =>
          send("SmokeReport", { ...report, stream: streamMs, command: commandMs }));
      };
      check();
    });
  }
})();
