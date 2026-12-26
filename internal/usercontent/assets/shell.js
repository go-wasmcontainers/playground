// The shell of a usercontent origin: it shows one published port of a
// playground session, served by this origin's service worker (sw.js), whose
// requests it relays to the view tab that embeds it -- the playground's
// own page -- and whose answers it hands back.
//
// It talks to exactly one origin, ALLOW (the playground, written in at
// build time). A message counts only when it comes from that origin, from
// the framing window itself, and carries the session's nonce, which only
// that view knows: it came in this page's URL fragment. It says nothing
// until that window has sent {t:"hello"}; its answer, {t:"ready"}, goes to
// ALLOW and nowhere else, so another site framing this page hears nothing
// and commands nothing.
//
// Without a session in its URL it answers the handshake and {t:"ping"} only,
// and needs no service worker: that is what a gate drives (fleettools
// secondorigin), in browsers that may have none.
//
// What it is not: a boundary against the container's own pages. They are
// on this origin too and can script this page; what they reach through it
// is what the view relays -- HTTP to this session's published ports, bounded
// and checked -- and nothing of the playground itself.
"use strict";
(() => {
  const ALLOW = "{{ALLOW}}";
  const ID = /^[A-Za-z0-9_-]{22,64}$/;
  const MAX_PENDING = 256;
  const HINT_AFTER = 10000;

  const sid = new URLSearchParams(location.search).get("s") || "";
  const nonce = location.hash.slice(1);

  function refuse(why) {
    document.body.textContent = "This page shows a container's port, inside the playground (" + ALLOW + "). Refused: " + why;
    throw new Error(why);
  }
  if ((sid !== "" && !ID.test(sid)) || !ID.test(nonce)) {
    refuse("no session");
  }
  // The fragment is read: it leaves the URL, so nothing on this origin
  // reads it again from location or history.
  history.replaceState(null, "", location.pathname + location.search);
  if (window.parent === window) {
    refuse("it is not embedded");
  }

  // greeted: the playground said hello. usable: a port can be opened (the
  // service worker is up), or there is no session and none will be. "ready"
  // is said once both hold.
  let greeted = false;
  let usable = sid === "";
  const ready = () => parent.postMessage({ t: "ready", sid }, ALLOW);

  // A playground of an older build never says hello: this page then stays
  // empty, so it says why.
  let hint = null;
  setTimeout(() => {
    if (!greeted) {
      hint = document.createElement("p");
      hint.textContent = "Waiting for the playground. If this stays, its page is out of date: in the playground tab, choose \"Reload to update\" (or close all of its tabs), then open the port again.";
      document.body.appendChild(hint);
    }
  }, HINT_AFTER);

  // request id -> {port: the service worker's, deadline}. An entry leaves
  // when the view ends it, when the service worker gives the request up
  // ("abort", sw.js), or when nothing came for IDLE: without that, requests
  // nobody answered would fill MAX_PENDING and every later one get a 503.
  const pending = new Map();
  const IDLE = 65000; // the service worker gives up after 60 s
  const frame = document.createElement("iframe");
  frame.title = "container";

  // drop forgets a request, and tells the view so that the playground can
  // forget it too.
  const drop = (id) => {
    const e = pending.get(id);
    if (!e) {
      return;
    }
    pending.delete(id);
    e.port.onmessage = null;
    parent.postMessage({ t: "abort", sid, id }, ALLOW);
  };
  const sweep = () => {
    const now = Date.now();
    for (const [id, e] of pending) {
      if (e.deadline <= now) {
        e.port.postMessage({ t: "error", status: 504 });
        drop(id);
      }
    }
  };
  setInterval(sweep, 10000);

  // From the service worker: a request of the container's page. relay is
  // called once there is a session.
  const relay = (workers) => {
    workers.addEventListener("message", (e) => {
      if (e.origin !== location.origin || !(e.source instanceof ServiceWorker)) {
        return;
      }
      const m = e.data;
      const port = e.ports && e.ports[0];
      if (!port) {
        return;
      }
      if (pending.size >= MAX_PENDING) {
        sweep(); // room may be held by requests long given up
      }
      if (!greeted || !m || m.t !== "req" || m.sid !== sid || !ID.test(m.id || "") || pending.has(m.id) || pending.size >= MAX_PENDING) {
        port.postMessage({ t: "error", status: 503 });
        return;
      }
      const id = m.id;
      pending.set(id, { port, deadline: Date.now() + IDLE });
      port.onmessage = (ev) => {
        if (ev.data && ev.data.t === "abort") {
          drop(id);
        }
      };
      const transfer = m.body instanceof ArrayBuffer ? [m.body] : [];
      parent.postMessage({ t: "req", sid, id: m.id, port: m.port, method: m.method, path: m.path, headers: m.headers, body: m.body || null }, ALLOW, transfer);
    });
  };

  // From the view: hello, then ping, open a port, or an answer.
  window.addEventListener("message", (e) => {
    if (e.origin !== ALLOW || e.source !== window.parent) {
      return;
    }
    const m = e.data;
    if (!m || m.nonce !== nonce) {
      return;
    }
    if (m.t === "hello") {
      greeted = true;
      if (hint) {
        hint.remove();
      }
      if (usable) {
        ready();
      }
      return;
    }
    if (!greeted) {
      return;
    }
    if (m.t === "ping") {
      if (typeof m.id === "string" && m.id.length <= 64) {
        parent.postMessage({ t: "ping", sid, id: m.id }, ALLOW);
      }
      return;
    }
    if (m.t === "open") {
      const port = Number(m.port);
      const path = typeof m.path === "string" ? m.path : "/";
      if (!sid || !Number.isInteger(port) || port < 1 || port > 65535 || path[0] !== "/" || path.length > 8192) {
        return;
      }
      frame.src = "/s/" + sid + "/" + port + path;
      if (!frame.isConnected) {
        document.body.appendChild(frame);
      }
      return;
    }
    const entry = pending.get(m.id);
    if (!entry) {
      return;
    }
    const port = entry.port;
    if (m.t === "head") {
      entry.deadline = Date.now() + IDLE;
      port.postMessage({ t: "head", status: m.status, headers: m.headers });
    } else if (m.t === "chunk" && m.data instanceof ArrayBuffer) {
      entry.deadline = Date.now() + IDLE;
      port.postMessage({ t: "chunk", data: m.data }, [m.data]);
    } else if (m.t === "end" || m.t === "error") {
      port.postMessage({ t: m.t, status: m.status });
      pending.delete(m.id);
      port.onmessage = null;
    }
  });

  if (sid === "") {
    return;
  }
  (async () => {
    relay(navigator.serviceWorker);
    await navigator.serviceWorker.register("sw.js", { scope: "./" });
    await navigator.serviceWorker.ready;
    usable = true;
    if (greeted) {
      ready();
    }
  })().catch((err) => refuse("the service worker: " + err));
})();
