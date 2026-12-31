// Uploads with progress, and "select all" in the file list. Listeners sit on
// the document because htmx replaces the page body when navigating.
"use strict";
(() => {
  const PARALLEL = 3;
  const byId = (id) => document.getElementById(id);
  const hasFiles = (e) => e.dataTransfer && e.dataTransfer.types.includes("Files");
  let busy = false;

  document.addEventListener("change", (e) => {
    if (e.target.id === "all") {
      for (const box of e.target.closest("table").querySelectorAll("tbody input[type=checkbox]")) box.checked = e.target.checked;
    } else if (e.target.id === "pick") {
      const files = [...e.target.files].map((file) => ({ file, path: file.name }));
      e.target.value = "";
      start(files);
    }
  });

  document.addEventListener("dragover", (e) => {
    const drop = byId("drop");
    if (!drop || !hasFiles(e)) return;
    e.preventDefault();
    drop.classList.add("over");
  });
  document.addEventListener("dragleave", (e) => {
    if (!e.relatedTarget) byId("drop")?.classList.remove("over");
  });
  document.addEventListener("drop", async (e) => {
    const drop = byId("drop");
    if (!drop || !hasFiles(e)) return;
    e.preventDefault();
    drop.classList.remove("over");
    // Entries must be taken before the first await: the list empties after.
    const items = [...e.dataTransfer.items].map((i) => [i.webkitGetAsEntry?.(), i.getAsFile()]);
    const files = [];
    for (const [entry, file] of items) {
      if (entry) await walk(entry, "", files);
      else if (file) files.push({ file, path: file.name });
    }
    start(files);
  });

  async function walk(entry, folder, out) {
    if (entry.isFile) {
      out.push({ file: await new Promise((ok, no) => entry.file(ok, no)), path: folder + entry.name });
      return;
    }
    const reader = entry.createReader();
    for (;;) { // returns at most 100 entries at a time
      const batch = await new Promise((ok, no) => reader.readEntries(ok, no));
      if (!batch.length) return;
      for (const child of batch) await walk(child, folder + entry.name + "/", out);
    }
  }

  window.addEventListener("beforeunload", (e) => { if (busy) e.preventDefault(); });
  document.addEventListener("htmx:beforeRequest", (e) => {
    if (busy && !confirm("Files are still uploading. Leave this page and stop them?")) e.preventDefault();
    else if (busy) location.assign(e.detail.pathInfo.requestPath);
  });

  async function start(files) {
    const drop = byId("drop"), list = byId("uploads"), summary = byId("upload-summary");
    if (!files.length || busy) return;
    busy = true;
    list.replaceChildren();
    const { base, prefix, max } = drop.dataset;
    let done = 0, failed = 0, skipped = 0;
    const report = () => { summary.textContent = `Uploaded ${done} of ${files.length}` + (failed ? `, ${failed} failed` : "") + (skipped ? `, ${skipped} skipped` : ""); };
    report();
    const queue = files.slice();
    const worker = async () => {
      for (let next; (next = queue.shift()); report()) {
        const key = encodeURIComponent(prefix + next.path);
        const row = document.createElement("li"), name = document.createElement("span"), bar = document.createElement("progress");
        name.textContent = next.path;
        bar.max = 1; bar.value = 0;
        bar.setAttribute("aria-label", "Uploading " + next.path);
        row.append(name, bar);
        list.append(row);
        try {
          if (next.file.size > Number(max)) throw new Error("The file is larger than 5 GiB. Upload it with an S3 client, which sends it in parts.");
          const exists = await fetch(`${base}/download?key=${key}`, { method: "HEAD", redirect: "error" });
          if (exists.ok && !confirm(`${next.path} already exists. Replace it?`)) {
            skipped++;
            row.remove();
            continue;
          }
          await send(`${base}/files?key=${key}`, next.file, bar);
          done++;
          row.remove();
        } catch (err) {
          failed++;
          bar.remove();
          const why = document.createElement("span");
          why.className = "why";
          why.textContent = err instanceof TypeError ? "The connection failed. Check that you are online and signed in." : err.message;
          row.append(why);
        }
      }
    };
    await Promise.all(Array.from({ length: PARALLEL }, worker));
    busy = false;
    report();
    if (!failed && done) location.reload();
    else if (failed && done) summary.append(". Reload the page to see the new files.");
  }

  function send(url, file, bar) {
    return new Promise((ok, no) => {
      const xhr = new XMLHttpRequest(); // fetch cannot report upload progress
      xhr.open("PUT", url);
      xhr.setRequestHeader("Content-Type", file.type || "application/octet-stream");
      xhr.upload.onprogress = (e) => { if (e.lengthComputable && e.total) bar.value = e.loaded / e.total; };
      xhr.onload = () => (xhr.status === 204 ? ok() : no(new Error(xhr.responseText.trim() || `The server answered ${xhr.status}.`)));
      xhr.onerror = () => no(new Error("The connection failed before the upload finished. Nothing was stored."));
      xhr.send(file);
    });
  }
})();
