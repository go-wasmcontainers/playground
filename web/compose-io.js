"use strict";
// compose-io.js: the page's side of the Topology view's Import and Export
// compose controls. The dashboard (Go, wasm) calls window.__wctrCompose:
//
//   pick()          opens a file picker (compose files, .env, includes); the
//                   chosen files are read as text, bounded, and handed to the
//                   Go side (window.__wctrComposeImport), which validates the
//                   names and sizes and keeps them in the session's one
//                   compose FS: the same one `wctr compose` reads.
//   export(project) asks Go for the project's resolved compose text
//                   (window.__wctrComposeExport) and saves it as
//                   <project>.compose.yaml.
//
// Dropping files on the page does the same as pick(). Nothing is persisted.
(function () {
  const MAX_FILES = 64;
  const MAX_FILE = 4 << 20;
  const MAX_TOTAL = 16 << 20;

  let last = ""; // the last outcome, for the e2e and the status line

  // The files a refusal about the dashboard's state is about, until the
  // dashboard is ready.
  let waiting = null;

  // Drops and refusals are numbered in the order they happen: an import that
  // succeeds takes away an earlier one's line, not a later one's.
  let seq = 0;
  let refused = 0; // whose refusal was shown last

  // note records the outcome for the page.
  function note(msg) {
    last = msg;
    try { window.dispatchEvent(new CustomEvent("wctr-compose", { detail: msg })); } catch (_) { /* ignored */ }
  }

  // inView shows a refusal in the dashboard's Topology view, if it is up.
  function inView(msg) {
    if (typeof window.__wctrComposeFailed !== "function") return;
    try { window.__wctrComposeFailed(msg); } catch (_) { /* the view is not up */ }
  }

  // status records the outcome and shows it. A refusal or an error (ok false)
  // goes to the page's header (window.__wctrPageRefusal, app.js), seen whatever
  // the dashboard shows, and to its Topology view; Go reports its own outcomes
  // there directly. An import (ok true) takes the header's line away; anything
  // else leaves it.
  function status(msg, ok, by) {
    if (ok === false) {
      refused = by || ++seq;
      inView(msg);
    }
    if (ok !== undefined) {
      waiting = null;
      if (typeof window.__wctrPageRefusal === "function") window.__wctrPageRefusal(ok ? "" : msg);
    }
    note(msg);
  }
  const refuse = (msg, by) => status(msg, false, by);

  // confirmReplace: a drop (or a pick) over files already held replaces them
  // whole, so it asks first. Nothing is read or sent before the answer.
  function confirmReplace(n) {
    const has = typeof window.__wctrComposeHas === "function" && window.__wctrComposeHas();
    if (!has) return true;
    return window.confirm("Replace the compose files already imported with " + n + " new file(s)?");
  }

  // quoted is a file name in a sentence: shown as text only, cut, and isolated
  // so that it cannot reorder the words around it.
  function quoted(name) {
    const plain = String(name).replace(/[\u061c\u200e\u200f\u202a-\u202e\u2066-\u2069]/g, "");
    return "\u2068" + Array.from(plain).slice(0, 64).join("") + "\u2069";
  }

  // unavailable says why nothing can be imported here and now.
  function unavailable(files) {
    const what = "import: " + (files.length === 1 ? quoted(files[0].name) : files.length + " files") + " not imported: ";
    if (/[?&]ui=terminal\b/.test(location.search)) {
      return what + "compose import needs the dashboard UI (the dashboard link in this header)";
    }
    if (window.__wctrDashboard === "failed") return what + "the dashboard failed to load. Reload the page, then drop again.";
    return what + "the dashboard is not ready. Drop again once it shows.";
  }

  // The "not ready" or "failed" line goes when the dashboard is ready, and says
  // "failed" when it fails; a dismissed one stays dismissed.
  window.addEventListener("wctr-dashboard", () => {
    const files = waiting;
    const line = document.getElementById("refusal");
    waiting = null;
    if (!files || !line || line.hidden) return;
    if (window.__wctrDashboard === "ready") {
      window.__wctrPageRefusal("");
      return;
    }
    // The same words again are left alone: a rebuilt line would lose the focus
    // on it and be announced twice.
    const msg = unavailable(files);
    if (document.getElementById("announce").textContent !== msg) refuse(msg);
    waiting = files; // it may yet run, with another engine
  });

  // Drops and picks reach Go in the order they were made, however long each
  // takes to read, so a newer one replaces an older one only where Go itself
  // replaces the files. One the page refuses or the user cancels never
  // reaches Go.
  let turn = Promise.resolve();

  async function importFiles(list) {
    const files = Array.from(list || []);
    if (files.length === 0) return;
    // A failed start is not undone by a dashboard that shows up after it.
    if (typeof window.__wctrComposeImport !== "function" || window.__wctrDashboard === "failed") {
      refuse(unavailable(files));
      if (!/[?&]ui=terminal\b/.test(location.search)) waiting = files;
      return;
    }
    if (files.length > MAX_FILES) return refuse("import: more than " + MAX_FILES + " files");
    let total = 0;
    for (const f of files) {
      if (f.size > MAX_FILE) return refuse("import: " + quoted(f.name) + " is over " + MAX_FILE + " bytes");
      total += f.size;
    }
    if (total > MAX_TOTAL) return refuse("import: over " + MAX_TOTAL + " bytes in all");
    if (!confirmReplace(files.length)) {
      // The user's own answer: said in the view, not kept in the header.
      const msg = "import: cancelled, the files already imported are kept";
      inView(msg);
      return note(msg);
    }
    const mine = ++seq;
    const refuseMine = (msg) => refuse(msg, mine);
    const names = [];
    const texts = [];
    const failed = (e) => refuseMine("import: failed: " + String((e && e.message) || e).slice(0, 200));
    const earlier = turn;
    let ahead = true; // an earlier one has yet to go to Go
    earlier.then(() => { ahead = false; });
    let done;
    turn = Promise.all([earlier, new Promise((r) => (done = r))]);
    let answer;
    try {
      for (const f of files) {
        names.push(f.name);
        try {
          texts.push(await f.text());
        } catch (_) {
          return refuseMine("import: " + quoted(f.name) + " could not be read (a folder, or a file the browser may not read)");
        }
      }
      // No time limit: a slow read that is valid must not be dropped.
      // A later drop's refusal, or a later export's, stays.
      if (ahead && refused <= mine) {
        const msg = "import: " + (names.length === 1 ? quoted(names[0]) : names.length + " files") + " waiting: an earlier drop is still being read";
        if (typeof window.__wctrPageRefusal === "function") window.__wctrPageRefusal(msg);
        note(msg);
      }
      await earlier;
      try {
        answer = window.__wctrComposeImport(names, texts);
      } catch (e) {
        return failed(e);
      }
    } finally {
      done(); // the next one may go: this one is with Go, or never will be
    }
    let err;
    try {
      err = await answer;
    } catch (e) {
      return failed(e);
    }
    if (err) return refuseMine(err);
    // A later drop's refusal, or a later export's, stays.
    status("imported " + names.length + " file(s)", refused <= mine ? true : undefined);
  }

  function pick() {
    const input = document.createElement("input");
    input.type = "file";
    input.multiple = true;
    input.accept = ".yaml,.yml,.env,text/yaml,text/plain";
    input.style.display = "none";
    input.addEventListener("change", () => {
      importFiles(input.files).finally(() => input.remove());
    });
    document.body.appendChild(input);
    input.click();
  }

  function safeName(project) {
    return String(project).replace(/[^a-z0-9_-]/g, "_").slice(0, 64) || "project";
  }

  async function exportProject(project) {
    if (typeof window.__wctrComposeExport !== "function") return refuse("export: the dashboard is not ready");
    try {
      const text = await window.__wctrComposeExport(String(project));
      const a = document.createElement("a");
      a.href = URL.createObjectURL(new Blob([text], { type: "application/yaml" }));
      a.download = safeName(project) + ".compose.yaml";
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(a.href), 60000);
      status("exported " + a.download);
    } catch (err) {
      // Go has already reported the refusal to the view; keep the page's record.
      note(String(err));
    }
  }

  window.addEventListener("dragover", (e) => {
    if (e.dataTransfer && Array.from(e.dataTransfer.types || []).includes("Files")) e.preventDefault();
  });
  window.addEventListener("drop", (e) => {
    if (!e.dataTransfer || !e.dataTransfer.files || e.dataTransfer.files.length === 0) return;
    e.preventDefault();
    importFiles(e.dataTransfer.files);
  });

  window.__wctrCompose = { pick, export: exportProject };
  window.__wctrComposeLast = () => last;
})();
