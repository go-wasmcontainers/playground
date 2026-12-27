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

  // The files a "not ready" refusal is about, while the dashboard loads.
  let waiting = null;

  // status records the outcome and shows it. A refusal or an error (ok false)
  // goes to the page's header (window.__wctrPageRefusal, app.js), seen whatever
  // the dashboard shows, and to its Topology view (window.__wctrComposeFailed);
  // Go reports its own outcomes there directly. An import (ok true) takes the
  // header's line away; anything else leaves it.
  function status(msg, ok) {
    last = msg;
    if (ok === false && typeof window.__wctrComposeFailed === "function") {
      try { window.__wctrComposeFailed(msg); } catch (_) { /* the view is not up */ }
    }
    if (ok !== undefined) {
      waiting = null;
      if (typeof window.__wctrPageRefusal === "function") window.__wctrPageRefusal(ok ? "" : msg);
    }
    try { window.dispatchEvent(new CustomEvent("wctr-compose", { detail: msg })); } catch (_) { /* ignored */ }
  }
  const refuse = (msg) => status(msg, false);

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

  // The "not ready" line goes when the dashboard is ready, and is replaced when
  // it fails; a dismissed one stays dismissed.
  window.addEventListener("wctr-dashboard", () => {
    const files = waiting;
    const line = document.getElementById("refusal");
    waiting = null;
    if (!files || !line || line.hidden) return;
    if (window.__wctrDashboard === "failed") refuse(unavailable(files));
    else window.__wctrPageRefusal("");
  });

  async function importFiles(list) {
    const files = Array.from(list || []);
    if (files.length === 0) return;
    if (typeof window.__wctrComposeImport !== "function") {
      refuse(unavailable(files));
      if (!window.__wctrDashboard) waiting = files;
      return;
    }
    if (files.length > MAX_FILES) return refuse("import: more than " + MAX_FILES + " files");
    let total = 0;
    for (const f of files) {
      if (f.size > MAX_FILE) return refuse("import: " + quoted(f.name) + " is over " + MAX_FILE + " bytes");
      total += f.size;
    }
    if (total > MAX_TOTAL) return refuse("import: over " + MAX_TOTAL + " bytes in all");
    if (!confirmReplace(files.length)) return refuse("import: cancelled, the files already imported are kept");
    const names = [];
    const texts = [];
    for (const f of files) {
      names.push(f.name);
      texts.push(await f.text());
    }
    const err = await window.__wctrComposeImport(names, texts);
    status(err ? err : "imported " + names.length + " file(s)", !err);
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
      last = String(err);
      try { window.dispatchEvent(new CustomEvent("wctr-compose", { detail: last })); } catch (_) { /* ignored */ }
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
