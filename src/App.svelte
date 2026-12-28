<script>
  import { onMount } from "svelte";
  import { stringsFor, format } from "./lib/i18n.js";
  import { formatSize, formatTime, percent, safeDecode } from "./lib/format.js";
  import { sortEntries } from "./lib/sorting.js";
  import { buildUploadKey, downloadEntry, runTransfer, uploadHandle } from "./lib/transfers.js";
  import { parseTarget } from "./lib/path.js";
  import { parseDomainMapText } from "./lib/domains.js";

  const bridge = () => globalThis.window?.dbxPlugin;
  let locale = $state("en");
  let text = $derived(stringsFor(locale));
  const t = (key, values) => format(text[key], values);

  let phase = $state("loading"); // loading | no-connection | error | ready
  let phaseError = $state("");
  let connectionId = $state("");
  let readOnly = $state(false);
  let domain = $state("");

  let buckets = $state([]);
  let bucket = $state("");
  // Effective bucket→domain map from the backend: the workbench's
  // persisted entries on top of the connection form's domain_map. It
  // drives the chip AND every resolution server-side (MCP included).
  let domainMap = $state({});
  let consoleOpening = $state(false);
  let prefix = $state("");
  let entries = $state([]);
  let cursor = $state("");
  let page = $state(1);
  let markerStack = $state([]);
  let pageSize = $state(200);
  let sortKey = $state("name");
  let sortDir = $state(1);
  let loading = $state(false);
  let loadingMore = $state(false);
  let listError = $state("");
  let selected = $state(null);

  let preview = $state(null); // { loading, kind, text, url, contentType, truncated, size, error }
  let previewToken = 0;

  let canTransferFiles = $state(false);
  let fileTransfer = null;
  let dragActive = $state(false);

  let transfers = $state([]);
  let transferSequence = 0;

  let dialog = $state(null); // { kind, ... }
  let busy = $state(false);
  let toast = $state("");
  let toastTimer = 0;
  let pendingSelect = "";
  // Client-side substring filter over the loaded page.
  let filter = $state("");
  // Guards concurrent filesystem/list calls (bucket switch vs. page size
  // change vs. refresh): a stale response must never overwrite the list.
  let loadToken = 0;

  const FILE_TYPES = [
    { test: /\.(jpe?g|png|gif|webp|bmp|svg|ico|avif)$/i, icon: "image", color: "#8b5cf6" },
    { test: /\.(mp4|mov|avi|mkv|webm|flv)$/i, icon: "video", color: "#ec4899" },
    { test: /\.(mp3|wav|flac|aac|ogg|m4a)$/i, icon: "audio", color: "#f59e0b" },
    { test: /\.(zip|gz|tar|bz2|xz|7z|rar|dbxp)$/i, icon: "archive", color: "#d97706" },
    { test: /\.(json|ya?ml|xml|html?|css|js|mjs|ts|jsx|tsx|go|py|java|rs|sh|sql|md|txt|log|csv|ini|conf)$/i, icon: "code", color: "#0ea5e9" },
  ];

  const breadcrumbSegments = $derived.by(() => {
    if (prefix === "/") return ["/"]; // the slash-named pseudo folder
    if (prefix === "") return [];
    return prefix.replace(/\/+$/, "").split("/");
  });
  const visibleEntries = $derived(sortEntries(entries, sortKey, sortDir));
  const filteredEntries = $derived.by(() => {
    const needle = filter.trim().toLowerCase();
    return needle === "" ? visibleEntries : visibleEntries.filter((item) => item.name.toLowerCase().includes(needle));
  });
  // Domains are bucket-scoped. The hand-configured map wins, then the
  // bucket's bound list, and the connection's configured domain backs the
  // default bucket and any bucket whose bound list came back empty.
  const chipDomains = $derived.by(() => {
    const info = buckets.find((item) => item.name === bucket);
    if (!info) return null;
    const mapped = domainMap[bucket];
    const list = mapped
      ? [mapped, ...((info.domains || []).filter((item) => item !== mapped))]
      : [...(info.domains || [])];
    if (domain && !list.includes(domain) && (info.default || list.length === 0)) list.unshift(domain);
    return list;
  });

  function showToast(message) {
    toast = message;
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => (toast = ""), 2600);
  }

  // ---- keyboard & focus ----

  function isTypingTarget(target) {
    const tag = target?.tagName;
    return tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT" || target?.isContentEditable;
  }

  function moveSelection(delta) {
    if (filteredEntries.length === 0) return;
    const index = filteredEntries.findIndex((item) => item.uri === selected?.uri);
    const next = index < 0
      ? delta > 0 ? 0 : filteredEntries.length - 1
      : Math.min(filteredEntries.length - 1, Math.max(0, index + delta));
    select(filteredEntries[next]);
    requestAnimationFrame(() => document.querySelector(".row.selected")?.scrollIntoView({ block: "nearest" }));
  }

  // Global shortcuts. Escape always closes a dialog; otherwise keys drive
  // the file list — unless the user is typing in a field.
  function handleKeydown(event) {
    if (phase !== "ready") return;
    if (event.key === "Escape") {
      if (dialog) {
        dialog = null;
        return;
      }
      if (isTypingTarget(event.target)) return;
      selected = null;
      clearPreview();
      return;
    }
    if (dialog || isTypingTarget(event.target)) return;
    if (event.key === "ArrowDown" || event.key === "ArrowUp") {
      event.preventDefault();
      moveSelection(event.key === "ArrowDown" ? 1 : -1);
    } else if (event.key === "Enter") {
      if (selected?.kind === "directory") enter(selected);
    } else if (event.key === "Backspace") {
      event.preventDefault();
      goUp();
    } else if (event.key === "Delete") {
      if (selected && !readOnly && !busy) askDelete();
    } else if (event.key === "F2") {
      if (selected && !readOnly && !busy) askRename();
    }
  }

  // Dialog action: focus the field on open, selecting its content so the
  // first keystroke replaces it (caret at the end for textareas). Pass
  // `false` to leave a field alone (e.g. all but the first form row).
  function autofocus(node, enabled = true) {
    if (enabled === false) return;
    requestAnimationFrame(() => {
      node.focus();
      if (node.tagName === "TEXTAREA") {
        node.selectionStart = node.selectionEnd = node.value.length;
      } else if (typeof node.select === "function") {
        node.select();
      }
    });
  }

  function fsUri(key) {
    return `qiniu://${bucket}/${key}`;
  }

  function entryKey(entry) {
    const marker = `qiniu://${entry.bucket || bucket}/`;
    return safeDecode(entry.uri.startsWith(marker) ? entry.uri.slice(marker.length) : entry.uri);
  }

  function entryDecoration(entry) {
    if (entry.kind === "directory") return null;
    for (const type of FILE_TYPES) {
      if (type.test.test(entry.name)) return type;
    }
    return null;
  }

  // ---- data loading ----

  async function loadConnection() {
    phase = "loading";
    const context = bridge()?.context || {};
    connectionId = context.connectionId || "";
    if (!connectionId) {
      phase = "no-connection";
      return;
    }
    try {
      const info = await bridge().invoke("qiniu/buckets", { connectionId }, { timeoutMs: 60000 });
      buckets = info.buckets || [];
      domainMap = info.domainMap || {};
      // One-time migration: maps configured before 0.5.0 lived in plugin
      // storage; push them to the backend so MCP/AI tools inherit them.
      if (Object.keys(domainMap).length === 0 && bridge()?.capabilities?.storage) {
        try {
          const legacy = (await bridge().storage.get("domainMap")) || {};
          if (Object.keys(legacy).length > 0) {
            const result = await bridge().invoke("qiniu/domain-map/set", { connectionId, map: legacy }, { timeoutMs: 60000 });
            domainMap = result.domainMap || legacy;
          }
        } catch {
          /* keep the backend map; the dialog can re-save */
        }
      }
      readOnly = Boolean(info.readOnly);
      domain = info.domain || "";
      let restored = {};
      if (bridge()?.capabilities?.storage) {
        restored = (await bridge().storage.get("lastLocation")) || {};
      }
      bucket = restored.bucket && buckets.some((item) => item.name === restored.bucket) ? restored.bucket : buckets[0]?.name || "";
      prefix = restored.bucket === bucket && typeof restored.prefix === "string" ? restored.prefix : "";
      if (["name", "size", "time"].includes(restored.sortKey)) sortKey = restored.sortKey;
      if (restored.sortDir === 1 || restored.sortDir === -1) sortDir = restored.sortDir;
      if ([100, 200, 500].includes(restored.pageSize)) pageSize = restored.pageSize;
      phase = "ready";
      await load("reset");
    } catch (cause) {
      phase = "error";
      phaseError = String(cause?.message || cause);
    }
  }

  function rememberLocation() {
    if (bridge()?.capabilities?.storage) {
      void bridge().storage.set("lastLocation", { bucket, prefix, sortKey, sortDir, pageSize }).catch(() => undefined);
    }
  }

  // Page flow over Qiniu's forward-only marker: "next" pushes the cursor
  // onto a stack, "prev" pops it, "refresh" refetches the current page in
  // place after uploads, deletes and renames.
  async function load(operation) {
    const token = ++loadToken;
    if (!bucket && !prefix) {
      entries = [];
      cursor = "";
      markerStack = [];
      page = 1;
      return;
    }
    let marker = cursor;
    if (operation === "reset") {
      loading = true;
      listError = "";
      selected = null;
      clearPreview();
      cursor = "";
      markerStack = [];
      page = 1;
      marker = "";
    } else if (operation === "next") {
      markerStack = [...markerStack, cursor];
      page += 1;
      marker = cursor;
      loadingMore = true;
      selected = null;
      clearPreview();
    } else if (operation === "prev") {
      markerStack = markerStack.slice(0, -1);
      page -= 1;
      marker = page === 1 ? "" : markerStack[page - 2] ?? "";
      loadingMore = true;
      selected = null;
      clearPreview();
    } else if (operation === "refresh") {
      loading = true;
      listError = "";
      marker = page === 1 ? "" : markerStack[page - 2] ?? "";
    }
    const params = { connectionId, bucket, prefix, limit: pageSize };
    if (marker) params.cursor = marker;
    try {
      // qiniu/list = the filesystem page plus every direct subfolder of
      // the level, so folders stay visible even when file-heavy key
      // order pushes them past the current page.
      const result = await bridge().invoke("qiniu/list", params, { timeoutMs: 60000 });
      if (token !== loadToken) return; // a newer load superseded this one
      // qiniu/list already merges the level's complete folder list into
      // the page, so folders stay visible even when file-heavy key order
      // pushes them past the requested page.
      entries = result.entries || [];
      cursor = result.nextCursor || "";
      if (pendingSelect) {
        const wanted = pendingSelect;
        pendingSelect = "";
        const entry = entries.find((item) => item.kind === "file" && item.name === wanted);
        if (entry) {
          select(entry);
        } else {
          // A slash-less go-to target names a file, but when only a
          // folder of that name exists, go into the folder instead of
          // dead-ending on a missing file. The merged folder stubs make
          // this work even when the folder sorts beyond the page.
          const folder = entries.find((item) => item.kind === "directory" && item.name === wanted);
          if (folder) enter(folder);
        }
      }
    } catch (cause) {
      if (token !== loadToken) return;
      listError = String(cause?.message || cause);
      // Roll the page state back so the pager still matches what is shown.
      if (operation === "next") {
        markerStack = markerStack.slice(0, -1);
        page -= 1;
      } else if (operation === "prev") {
        markerStack = [...markerStack, marker];
        page += 1;
      }
    } finally {
      loading = false;
      loadingMore = false;
    }
  }

  function toggleSort(key) {
    if (sortKey === key) {
      sortDir = -sortDir;
    } else {
      sortKey = key;
      sortDir = key === "name" ? 1 : -1;
    }
    rememberLocation();
  }

  function sortMark(key) {
    if (sortKey !== key) return "";
    return sortDir === 1 ? " ↑" : " ↓";
  }

  function changePageSize(event) {
    pageSize = Number(event.target.value) || 200;
    rememberLocation();
    void load("reset");
  }

  // Jump to a pasted object URL or path: resolve the bucket from the
  // domain when possible, open the folder, and select the file if the
  // target names one.
  async function confirmGoto() {
    const input = dialog.value;
    dialog = null;
    let target;
    try {
      target = parseTarget(input, { buckets, currentBucket: bucket, connectionDomain: domain });
    } catch (cause) {
      showToast(`${t("gotoInvalid")}: ${String(cause?.message || cause)}`);
      return;
    }
    if (target.bucket && target.bucket !== bucket && buckets.some((item) => item.name === target.bucket)) {
      bucket = target.bucket;
    }
    prefix = target.prefix;
    pendingSelect = target.key;
    rememberLocation();
    await load("reset");
    pendingSelect = "";
  }

  function switchBucket(event) {
    bucket = event.target.value;
    prefix = "";
    rememberLocation();
    void load("reset");
  }

  function enter(entry) {
    if (entry.kind !== "directory") return;
    prefix = entryKey(entry);
    rememberLocation();
    void load("reset");
  }

  function jumpTo(index) {
    if (prefix === "/") return; // the pseudo folder is the current level
    const segments = breadcrumbSegments.slice(0, index + 1);
    prefix = segments.length ? `${segments.join("/")}/` : "";
    rememberLocation();
    void load("reset");
  }

  function goUp() {
    if (prefix === "") return;
    jumpTo(breadcrumbSegments.length - 2);
  }

  function select(entry) {
    selected = entry;
    if (entry.kind === "file") {
      void openPreview(entry);
    } else {
      clearPreview();
    }
  }

  // ---- preview ----

  function clearPreview() {
    previewToken += 1;
    if (preview?.url) URL.revokeObjectURL(preview.url);
    preview = null;
  }

  async function openPreview(entry) {
    const token = ++previewToken;
    if (preview?.url) URL.revokeObjectURL(preview.url);
    preview = { loading: true, kind: "text", text: "", url: "", contentType: "", truncated: false, size: entry.size || 0, error: "" };
    try {
      const result = await bridge().invoke(
        "filesystem/read",
        { connectionId, uri: entry.uri, maxBytes: 512 * 1024, domain: domainMap[bucket] || "" },
        { timeoutMs: 60000 }
      );
      if (token !== previewToken) return;
      const contentType = result.contentType || "";
      const bytes = base64ToBytes(result.dataBase64);
      if (/^image\//i.test(contentType)) {
        preview = { loading: false, kind: "image", text: "", url: URL.createObjectURL(new Blob([bytes], { type: contentType })), contentType, truncated: result.truncated, size: entry.size || 0, error: "" };
      } else if (/^(text\/|application\/(json|xml|javascript|x-yaml|sql))/i.test(contentType) || /\.(txt|md|json|ya?ml|xml|html?|css|js|mjs|ts|sql|csv|log|ini|conf)$/i.test(entry.name)) {
        preview = { loading: false, kind: "text", text: new TextDecoder().decode(bytes), url: "", contentType, truncated: result.truncated, size: entry.size || 0, error: "" };
      } else {
        preview = { loading: false, kind: "binary", text: "", url: "", contentType, truncated: result.truncated, size: entry.size || 0, error: "" };
      }
    } catch (cause) {
      if (token !== previewToken) return;
      preview = { loading: false, kind: "error", text: "", url: "", contentType: "", truncated: false, size: entry.size || 0, error: String(cause?.message || cause) };
    }
  }

  function base64ToBytes(value) {
    const raw = atob(value);
    const bytes = new Uint8Array(raw.length);
    for (let index = 0; index < raw.length; index += 1) bytes[index] = raw.charCodeAt(index);
    return bytes;
  }

  // ---- transfers ----

  function addTransfer(kind, name, size) {
    const record = { id: ++transferSequence, kind, name, size, done: 0, status: "running", error: "", controller: new AbortController() };
    transfers = [...transfers, record];
    return record;
  }

  function clearFinishedTransfers() {
    transfers = transfers.filter((record) => record.status === "running");
  }

  function cancelTransfer(record) {
    record.controller?.abort();
  }

  async function startPickUpload() {
    if (!fileTransfer?.pick) {
      showToast(t("uploadNoFileTransfer"));
      return;
    }
    let picked;
    try {
      picked = await fileTransfer.pick({ multiple: true });
    } catch {
      return; // the dialog was cancelled
    }
    for (const handle of picked.files || []) {
      void queueUpload(handle, handle.relativePath || handle.name, false);
    }
  }

  async function queueUpload(handle, relativePath, overwrite) {
    if (readOnly) {
      showToast(t("readOnlyHint"));
      return;
    }
    try {
      buildUploadKey(prefix, relativePath);
    } catch (cause) {
      showToast(String(cause?.message || cause));
      return;
    }
    const name = safeDecode(relativePath.split("/").pop() || relativePath);
    const existing = entries.some((entry) => entry.kind === "file" && entry.name === name);
    if (existing && !overwrite) {
      dialog = { kind: "overwrite", handle, relativePath };
      return;
    }
    const record = addTransfer("upload", name, handle.size || 0);
    await runTransfer(record, async (signal) => {
      await uploadHandle(handle, {
        bucket,
        prefix,
        overwrite,
        invoke: (method, params, options) => bridge().invoke(method, { connectionId, ...params }, options),
        fileTransfer,
        signal,
        onProgress: (done) => (record.done = done),
      });
    });
    if (record.status === "done") {
      showToast(t("uploadDone"));
      void load("refresh");
    } else if (record.status === "error" && /already exists/i.test(record.error || "")) {
      transfers = transfers.filter((item) => item !== record);
      dialog = { kind: "overwrite", handle, relativePath };
    }
  }

  function confirmOverwrite() {
    const { handle, relativePath } = dialog;
    dialog = null;
    void queueUpload(handle, relativePath, true);
  }

  async function startDownload() {
    if (!selected || selected.kind !== "file") return;
    if (!fileTransfer?.beginSave) {
      showToast(t("uploadNoFileTransfer"));
      return;
    }
    const record = addTransfer("download", selected.name, selected.size || 0);
    const entry = { bucket, key: entryKey(selected), domain: domainMap[bucket] || "" };
    await runTransfer(record, async (signal) => {
      await downloadEntry(entry, {
        invoke: (method, params, options) => bridge().invoke(method, { connectionId, ...params }, options),
        fileTransfer,
        signal,
        base64ToBytes,
        onProgress: (done) => (record.done = done),
      });
    });
    if (record.status === "done") showToast(t("downloadDone"));
  }

  // ---- mutations ----

  function askDelete() {
    if (!selected) return;
    dialog = { kind: "delete", entry: selected };
  }

  async function confirmDelete() {
    const entry = dialog.entry;
    dialog = null;
    busy = true;
    try {
      await bridge().invoke(
        "filesystem/delete",
        { connectionId, uri: entry.uri, recursive: entry.kind === "directory" },
        { timeoutMs: 120000 }
      );
      showToast(t("deleted"));
      if (selected?.uri === entry.uri) {
        selected = null;
        clearPreview();
      }
      void load("refresh");
    } catch (cause) {
      showToast(`${t("errorPrefix")}: ${String(cause?.message || cause)}`);
    } finally {
      busy = false;
    }
  }

  function askRename() {
    if (!selected) return;
    dialog = { kind: "rename", entry: selected, value: entryKey(selected) };
  }

  async function confirmRename() {
    const { entry } = dialog;
    const targetKey = dialog.value.trim().replace(/^\/+/, "");
    if (!targetKey || targetKey === entryKey(entry)) {
      dialog = null;
      return;
    }
    const directory = entry.kind === "directory";
    const target = directory && !targetKey.endsWith("/") ? `${targetKey}/` : targetKey;
    dialog = null;
    busy = true;
    try {
      await bridge().invoke(
        "filesystem/rename",
        { connectionId, sourceUri: entry.uri, targetUri: fsUri(target), overwrite: false },
        { timeoutMs: 120000 }
      );
      showToast(t("renamed"));
      if (selected?.uri === entry.uri) {
        selected = null;
        clearPreview();
      }
      void load("refresh");
    } catch (cause) {
      showToast(`${t("errorPrefix")}: ${String(cause?.message || cause)}`);
    } finally {
      busy = false;
    }
  }

  function askMkdir() {
    dialog = { kind: "mkdir", value: "" };
  }

  async function confirmMkdir() {
    const name = dialog.value.trim().replace(/^\/+|\/+$/g, "");
    dialog = null;
    if (!name) return;
    busy = true;
    try {
      await bridge().invoke(
        "filesystem/createDirectory",
        { connectionId, uri: fsUri(`${prefix}${encodeURIComponent(name)}/`) },
        { timeoutMs: 120000 }
      );
      showToast(t("created"));
      void load("refresh");
    } catch (cause) {
      showToast(`${t("errorPrefix")}: ${String(cause?.message || cause)}`);
    } finally {
      busy = false;
    }
  }

  async function askLink() {
    if (!selected || selected.kind !== "file") return;
    dialog = { kind: "link", loading: true, url: "", private: false, expiresAt: "" };
    const current = dialog;
    try {
      const result = await bridge().invoke(
        "qiniu/link",
        { connectionId, bucket, key: entryKey(selected), expires_secs: 3600, domain: domainMap[bucket] || "" },
        { timeoutMs: 60000 }
      );
      // The dialog may have been closed (Esc / backdrop) while loading.
      if (dialog !== current) return;
      dialog = { kind: "link", loading: false, url: result.url, private: result.private, expiresAt: result.expiresAt };
    } catch (cause) {
      if (dialog !== current) return;
      dialog = null;
      showToast(`${t("linkUnavailable")}: ${String(cause?.message || cause)}`);
    }
  }

  async function copyText(value, message) {
    try {
      await navigator.clipboard.writeText(value);
      showToast(message || t("linkCopied"));
    } catch {
      /* clipboard may be blocked; the value stays selectable */
    }
  }

  // One-click jump to the Qiniu web console. The bucket view is the
  // natural target when one is selected; the host shows a consent
  // dialog and opens the system browser. Re-entrant clicks are gated so
  // a double-fire cannot open the URL twice.
  async function openQiniuConsole() {
    if (consoleOpening) return;
    consoleOpening = true;
    const target = bucket
      ? `https://portal.qiniu.com/kodo/bucket/resource-v2?bucketName=${encodeURIComponent(bucket)}`
      : "https://portal.qiniu.com/kodo/bucket";
    try {
      const result = await bridge().openUrl(target);
      if (!result?.opened) showToast(t("consoleBlocked"));
    } catch (cause) {
      showToast(`${t("errorPrefix")}: ${String(cause?.message || cause)}`);
    } finally {
      setTimeout(() => (consoleOpening = false), 1200);
    }
  }

  // ---- domain map settings ----

  // The editor is a per-bucket form: one row per known bucket (plus rows
  // for stored entries pointing at unknown buckets, names editable), so
  // bucket names can't be mistyped. The prefill is the effective map the
  // backend reports; blank domains fall back to auto resolution.
  function openDomainSettings() {
    const known = new Set(buckets.map((item) => item.name));
    const rows = buckets.map((item) => ({ name: item.name, value: domainMap[item.name] || "", fixed: true }));
    for (const [name, value] of Object.entries(domainMap)) {
      if (!known.has(name)) rows.push({ name, value, fixed: false });
    }
    dialog = { kind: "domains", rows };
  }

  // Saving goes through the backend so the map persists plugin-side and
  // applies to MCP/AI tools too — not just the workbench's own calls.
  async function confirmDomainSettings() {
    const map = parseDomainMapText(dialog.rows.map((row) => `${row.name}=${row.value}`).join("\n"));
    dialog = null;
    busy = true;
    try {
      const result = await bridge().invoke(
        "qiniu/domain-map/set",
        { connectionId, map },
        { timeoutMs: 60000 }
      );
      domainMap = result.domainMap || map;
      showToast(t("domainSaved"));
    } catch (cause) {
      showToast(`${t("errorPrefix")}: ${String(cause?.message || cause)}`);
    } finally {
      busy = false;
    }
  }

  async function copyLink() {
    await copyText(dialog.url);
  }

  // ---- drag & drop ----

  function installDropListener() {
    fileTransfer = bridge()?.fileTransfer || null;
    canTransferFiles = Boolean(bridge()?.capabilities?.fileTransfer?.pick && bridge()?.capabilities?.fileTransfer?.read);
    fileTransfer?.onDrop?.((files) => {
      dragActive = false;
      for (const handle of files || []) {
        void queueUpload(handle, handle.relativePath || handle.name, false);
      }
    });
    fileTransfer?.onDragState?.((active) => (dragActive = Boolean(active)));
  }

  function applyTheme(theme) {
    const root = document.documentElement;
    root.style.colorScheme = theme?.appearance === "dark" ? "dark" : "light";
    root.dataset.theme = theme?.appearance === "dark" ? "dark" : "light";
  }

  onMount(() => {
    const plugin = bridge();
    if (!plugin) {
      phase = "error";
      phaseError = "window.dbxPlugin is unavailable";
      return;
    }
    applyTheme(plugin.theme);
    locale = plugin.locale || "en";
    const offContext = plugin.onContext?.((value) => {
      const next = value || {};
      if (next.connectionId && next.connectionId !== connectionId) {
        connectionId = next.connectionId;
        void loadConnection();
      }
    });
    const onEnv = (event) => {
      const detail = event.detail || {};
      if (typeof detail.locale === "string") locale = detail.locale;
      if (detail.theme) applyTheme(detail.theme);
    };
    document.addEventListener("dbx-plugin-env", onEnv);
    window.addEventListener("keydown", handleKeydown);
    plugin.ready.then(() => {
      void loadConnection();
      installDropListener();
    });
    return () => {
      offContext?.();
      document.removeEventListener("dbx-plugin-env", onEnv);
      window.removeEventListener("keydown", handleKeydown);
      clearTimeout(toastTimer);
    };
  });
</script>

<div class="app" class:dragging={dragActive}>
  {#if phase === "no-connection"}
    <div class="center"><p class="muted">{t("noConnection")}</p></div>
  {:else if phase === "error"}
    <div class="center">
      <p class="error-text">{phaseError}</p>
      <button class="btn" type="button" onclick={() => void loadConnection()}>{t("retry")}</button>
    </div>
  {:else if phase === "loading"}
    <div class="center"><p class="muted">{t("loading")}</p></div>
  {:else if phase === "ready"}
    <header class="toolbar">
      <label class="bucket-label">
        <span class="muted">{t("bucketLabel")}</span>
        <select class="bucket-select" value={bucket} onchange={switchBucket}>
          {#each buckets as item (item.name)}
            <option value={item.name}>{item.name}{item.default ? " ★" : ""}</option>
          {/each}
        </select>
      </label>
      <span class="badge" class:ro={readOnly}>{readOnly ? t("readOnlyBadge") : t("readWriteBadge")}</span>
      <span class="spacer"></span>
      <button class="btn" type="button" disabled={!canTransferFiles || readOnly} title={readOnly ? t("readOnlyHint") : ""} onclick={() => void startPickUpload()}>⬆ {t("upload")}</button>
      <button class="btn" type="button" onclick={() => void askMkdir()} disabled={readOnly}>{t("newFolder")}</button>
      <button class="btn" type="button" onclick={() => (dialog = { kind: "goto", value: "" })}>{t("goto")}</button>
      <button class="btn" type="button" title={t("domainSettingsTip")} onclick={() => void openDomainSettings()}>🌐 {t("domainSettings")}</button>
      {#if bridge()?.capabilities?.openUrl}
        <button class="btn" type="button" disabled={consoleOpening} title={t("consoleTip")} onclick={() => void openQiniuConsole()}>↗ {t("console")}</button>
      {/if}
      <button class="btn icon" type="button" disabled={prefix === "" || loading} title={t("parentDirectory")} onclick={goUp}>↑</button>
      <button class="btn icon" type="button" disabled={loading} title={t("refresh")} onclick={() => void load("reset")}>⟳</button>
    </header>

    <nav class="pathbar">
      <button class="crumb" type="button" onclick={() => { prefix = ""; rememberLocation(); void load("reset"); }}>{bucket}</button>
      {#each breadcrumbSegments as segment, index}
        <span class="crumb-sep">/</span>
        <button class="crumb" type="button" onclick={() => jumpTo(index)}>{safeDecode(segment)}</button>
      {/each}
      {#if chipDomains?.length}
        <button
          class="domain-chip"
          type="button"
          title={`${chipDomains.join("\n")}\n${t("domainChipTip")}`}
          onclick={() => void copyText(chipDomains[0], t("domainCopied"))}
        >🔗 {chipDomains[0]}</button>
      {:else if chipDomains !== null}
        <span class="domain-chip muted">{t("noDomain")}</span>
      {/if}
      <span class="spacer"></span>
      {#if entries.length > 0}
        <input class="filter" type="search" bind:value={filter} placeholder={t("filterPlaceholder")} spellcheck="false" onkeydown={(event) => event.key === "Escape" && (filter = "")} />
      {/if}
      <span class="muted small">{t("itemsCount", { count: filter.trim() ? `${filteredEntries.length}/${entries.length}` : entries.length })}</span>
    </nav>

    <div class="columns">
      <section class="list-pane">
        <div class="list-scroll">
        {#if loading}
          <div class="placeholder muted">{t("loading")}</div>
        {:else if listError}
          <div class="placeholder error-text">
            <div>
              <p>{listError}</p>
              <div class="empty-actions"><button class="btn" type="button" onclick={() => void load("reset")}>{t("retry")}</button></div>
            </div>
          </div>
        {:else if entries.length === 0}
          <div class="placeholder muted">
            <div>
              <p>{t("emptyDirectory")}</p>
              <div class="empty-actions">
                <button class="btn" type="button" disabled={!canTransferFiles || readOnly} onclick={() => void startPickUpload()}>⬆ {t("upload")}</button>
                <button class="btn" type="button" disabled={readOnly} onclick={() => void askMkdir()}>{t("newFolder")}</button>
              </div>
            </div>
          </div>
        {:else}
          <div class="head-row row">
            <button class="col-name head-btn" type="button" onclick={() => toggleSort("name")}>{t("name")}{sortMark("name")}</button>
            <button class="col-size head-btn" type="button" onclick={() => toggleSort("size")}>{t("size")}{sortMark("size")}</button>
            <button class="col-time head-btn" type="button" onclick={() => toggleSort("time")}>{t("modified")}{sortMark("time")}</button>
          </div>
          <div class="rows">
            {#each filteredEntries as entry (entry.uri)}
              <div
                class="row"
                class:selected={selected?.uri === entry.uri}
                role="button"
                tabindex="0"
                aria-selected={selected?.uri === entry.uri}
                onclick={() => select(entry)}
                ondblclick={() => enter(entry)}
                onkeydown={(event) => (event.key === "Enter" ? (entry.kind === "directory" ? enter(entry) : select(entry)) : null)}
              >
                <span class="col-name name-cell">
                  {#if entry.kind === "directory"}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><path d="M1.5 3.5A1.5 1.5 0 0 1 3 2h3.2l1.5 1.8H13a1.5 1.5 0 0 1 1.5 1.5v7.2A1.5 1.5 0 0 1 13 14H3a1.5 1.5 0 0 1-1.5-1.5z" fill="#f5b83d"/></svg>
                  {:else if entryDecoration(entry)?.icon === "image"}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><rect x="1.5" y="2.5" width="13" height="11" rx="1.5" fill="none" stroke="#8b5cf6" stroke-width="1.4"/><circle cx="5.6" cy="6.2" r="1.3" fill="#8b5cf6"/><path d="m2.5 12 3.2-3.2 2.4 2.4 2.6-2.6 2.8 2.8" fill="none" stroke="#8b5cf6" stroke-width="1.4"/></svg>
                  {:else if entryDecoration(entry)?.icon === "video"}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><rect x="1.5" y="3" width="13" height="10" rx="1.5" fill="none" stroke="#ec4899" stroke-width="1.4"/><path d="m6.5 6 4 2-4 2z" fill="#ec4899"/></svg>
                  {:else if entryDecoration(entry)?.icon === "audio"}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><path d="M6 12.5V4l6-1v8.4" fill="none" stroke="#f59e0b" stroke-width="1.4"/><circle cx="4.7" cy="12.6" r="1.6" fill="#f59e0b"/><circle cx="10.7" cy="11.4" r="1.6" fill="#f59e0b"/></svg>
                  {:else if entryDecoration(entry)?.icon === "archive"}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><rect x="2.5" y="2.5" width="11" height="11" rx="1.5" fill="none" stroke="#d97706" stroke-width="1.4"/><path d="M6 2.5v2.5h4V2.5M8 7v4" fill="none" stroke="#d97706" stroke-width="1.4"/></svg>
                  {:else if entryDecoration(entry)?.icon === "code"}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><path d="m5.5 5-3 3 3 3M10.5 5l3 3-3 3" fill="none" stroke="#0ea5e9" stroke-width="1.5" stroke-linecap="round"/></svg>
                  {:else}
                    <svg class="icon" viewBox="0 0 16 16" aria-hidden="true"><path d="M4 1.5h5.2L12.8 5v9.5a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1v-12a1 1 0 0 1 1-1z" fill="none" stroke="var(--color-muted-foreground, #888)" stroke-width="1.3"/><path d="M9 1.8V5h3.4" fill="none" stroke="var(--color-muted-foreground, #888)" stroke-width="1.3"/></svg>
                  {/if}
                  <span class="name-text" title={entry.name}>{entry.name}</span>
                </span>
                <span class="col-size muted">{entry.kind === "directory" ? "" : formatSize(entry.size)}</span>
                <span class="col-time muted">{formatTime(entry.modifiedAt)}</span>
              </div>
            {/each}
          </div>
        {/if}
        </div>
        {#if !loading && (entries.length > 0 || page > 1)}
          <div class="pager">
            <button class="btn" type="button" disabled={page === 1 || loadingMore} onclick={() => void load("prev")}>‹ {t("prevPage")}</button>
            <span class="muted small">{t("pageInfo", { page })}</span>
            <button class="btn" type="button" disabled={!cursor || loadingMore} onclick={() => void load("next")}>{t("nextPage")} ›</button>
            <span class="muted small">{t("perPage")}</span>
            <select class="page-size" value={pageSize} onchange={changePageSize}>
              <option value={100}>100</option>
              <option value={200}>200</option>
              <option value={500}>500</option>
            </select>
          </div>
        {/if}
      </section>

      <aside class="preview-pane">
        {#if !preview}
          <div class="placeholder muted">{selected ? "" : t("preview")}</div>
        {:else if preview.loading}
          <div class="placeholder muted">{t("loading")}</div>
        {:else if preview.kind === "error"}
          <div class="placeholder error-text">{preview.error}</div>
        {:else if preview.kind === "image"}
          <img class="preview-image" src={preview.url} alt={selected?.name || ""} />
        {:else if preview.kind === "text"}
          <pre class="preview-text">{preview.text}</pre>
        {:else}
          <div class="placeholder muted">{t("previewBinary")}</div>
        {/if}
        {#if preview && !preview.loading && selected}
          <div class="preview-meta">
            <span class="meta-name" title={selected.name}>{selected.name}</span>
            <span class="muted small">{formatSize(selected.size)} · {preview.contentType || "—"}</span>
            {#if preview.truncated}<span class="badge">{t("previewTruncated", { size: formatSize(512 * 1024) })}</span>{/if}
          </div>
        {/if}
      </aside>
    </div>

    {#if selected}
      <footer class="actions">
        <span class="muted selection-name" title={entryKey(selected)}>{selected.name}</span>
        <button class="btn" type="button" title={entryKey(selected)} onclick={() => void copyText(entryKey(selected), t("pathCopied"))}>{t("copyPath")}</button>
        <button class="btn" type="button" disabled={selected.kind !== "file" || !canTransferFiles} title={selected.kind !== "file" ? t("fileOnlyHint") : ""} onclick={() => void startDownload()}>⬇ {t("download")}</button>
        <button class="btn" type="button" disabled={selected.kind !== "file"} title={selected.kind !== "file" ? t("fileOnlyHint") : ""} onclick={() => void askLink()}>{t("copyLink")}</button>
        <button class="btn" type="button" disabled={readOnly} onclick={askRename}>{t("rename")}</button>
        <button class="btn danger" type="button" disabled={readOnly || busy} onclick={askDelete}>{t("delete")}</button>
      </footer>
    {/if}

    {#if transfers.length}
      <section class="transfers">
        <div class="transfers-head">
          <span>{t("transfers")}</span>
          <button class="btn ghost" type="button" onclick={clearFinishedTransfers}>{t("clearFinished")}</button>
        </div>
        {#each transfers as record (record.id)}
          <div class="transfer">
            <span class="transfer-kind">{record.kind === "upload" ? "⬆" : "⬇"}</span>
            <span class="transfer-name" title={record.name}>{record.name}</span>
            <span class="transfer-bar"><span class="transfer-fill" class:done={record.status === "done"} style={`width:${percent(record.done, record.size) ?? 0}%`}></span></span>
            <span class="muted small transfer-size">{formatSize(record.done)} / {formatSize(record.size)}</span>
            {#if record.status === "running"}
              <button class="btn ghost" type="button" onclick={() => cancelTransfer(record)}>{t("cancel")}</button>
            {:else if record.status === "done"}
              <span class="status done-text">✓</span>
            {:else if record.status === "cancelled"}
              <span class="muted small">{t("cancelled")}</span>
            {:else}
              <span class="status error-text" title={record.error}>✕</span>
            {/if}
          </div>
        {/each}
      </section>
    {/if}

    {#if dragActive}
      <div class="drop-overlay"><div class="drop-card">{t("dropToUpload")}</div></div>
    {/if}
  {/if}

  {#if toast}
    <div class="toast">{toast}</div>
  {/if}

  {#if dialog?.kind === "delete"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal">
        <h3>{t("delete")}</h3>
        <p>{format(dialog.entry.kind === "directory" ? text.confirmDeleteFolder : text.confirmDeleteFile, { name: dialog.entry.name })}</p>
        <div class="modal-actions">
          <button class="btn" type="button" onclick={() => (dialog = null)}>{t("cancel")}</button>
          <button class="btn danger" type="button" disabled={busy} onclick={() => void confirmDelete()}>{t("confirm")}</button>
        </div>
      </div>
    </div>
  {:else if dialog?.kind === "overwrite"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal">
        <h3>{t("overwriteTitle")}</h3>
        <p>{t("overwriteQuestion", { name: safeDecode(dialog.relativePath.split("/").pop() || dialog.relativePath) })}</p>
        <div class="modal-actions">
          <button class="btn" type="button" onclick={() => (dialog = null)}>{t("keepBoth")}</button>
          <button class="btn" type="button" onclick={confirmOverwrite}>{t("overwrite")}</button>
        </div>
      </div>
    </div>
  {:else if dialog?.kind === "rename"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal">
        <h3>{t("rename")}</h3>
        <input class="field" bind:value={dialog.value} spellcheck="false" placeholder={t("newName")} use:autofocus onkeydown={(event) => event.key === "Enter" && void confirmRename()} />
        <p class="muted small">{t("renameHint")}</p>
        <div class="modal-actions">
          <button class="btn" type="button" onclick={() => (dialog = null)}>{t("cancel")}</button>
          <button class="btn" type="button" disabled={busy} onclick={() => void confirmRename()}>{t("save")}</button>
        </div>
      </div>
    </div>
  {:else if dialog?.kind === "mkdir"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal">
        <h3>{t("newFolder")}</h3>
        <input class="field" bind:value={dialog.value} spellcheck="false" placeholder={t("folderName")} use:autofocus onkeydown={(event) => event.key === "Enter" && void confirmMkdir()} />
        <div class="modal-actions">
          <button class="btn" type="button" onclick={() => (dialog = null)}>{t("cancel")}</button>
          <button class="btn" type="button" disabled={busy} onclick={() => void confirmMkdir()}>{t("create")}</button>
        </div>
      </div>
    </div>
  {:else if dialog?.kind === "goto"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal wide">
        <h3>{t("goto")}</h3>
        <input class="field mono" bind:value={dialog.value} spellcheck="false" placeholder={t("gotoPlaceholder")} use:autofocus onkeydown={(event) => event.key === "Enter" && void confirmGoto()} />
        <p class="muted small">{t("gotoHint")}</p>
        <div class="modal-actions">
          <button class="btn" type="button" onclick={() => (dialog = null)}>{t("cancel")}</button>
          <button class="btn" type="button" onclick={() => void confirmGoto()}>{t("goto")}</button>
        </div>
      </div>
    </div>
  {:else if dialog?.kind === "link"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal wide">
        <h3>{t("link")}</h3>
        {#if dialog.loading}
          <p class="muted">{t("loading")}</p>
        {:else}
          <p class="muted small">{dialog.private ? t("linkPrivate", { expires: dialog.expiresAt }) : t("linkPublic")}</p>
          <div class="link-row">
            <input class="field mono" readonly value={dialog.url} use:autofocus onfocus={(event) => event.target.select()} />
            <button class="btn" type="button" onclick={() => void copyLink()}>{t("copyLink")}</button>
          </div>
          <div class="modal-actions">
            <button class="btn" type="button" onclick={() => (dialog = null)}>{t("cancel")}</button>
          </div>
        {/if}
      </div>
    </div>
  {:else if dialog?.kind === "domains"}
    <div class="modal-backdrop" onclick={(event) => event.target === event.currentTarget && (dialog = null)}>
      <div class="modal wide">
        <h3>{t("domainSettings")}</h3>
        <div class="domain-rows">
          {#each dialog.rows as row, index}
            <label class="domain-row">
              {#if row.fixed}
                <span class="domain-bucket mono" title={row.name}>{row.name}</span>
              {:else}
                <input class="field mono domain-bucket-input" bind:value={row.name} spellcheck="false" placeholder={t("domainBucketPlaceholder")} />
              {/if}
              <span class="domain-eq">=</span>
              <input class="field mono" bind:value={row.value} spellcheck="false" placeholder={t("domainAuto")} use:autofocus={index === 0} onkeydown={(event) => event.key === "Enter" && void confirmDomainSettings()} />
            </label>
          {/each}
        </div>
        <p class="muted small">{t("domainMapHint")}</p>
        <div class="modal-actions">
          <button class="btn" type="button" onclick={() => (dialog = null)}>{t("cancel")}</button>
          <button class="btn" type="button" onclick={() => void confirmDomainSettings()}>{t("save")}</button>
        </div>
      </div>
    </div>
  {/if}
</div>

<style>
  :global(html) {
    color-scheme: light dark;
  }
  .app {
    height: 100%;
    display: flex;
    flex-direction: column;
    background: var(--color-background, #fff);
    color: var(--color-foreground, #111);
    font-size: 13px;
  }
  .muted { color: var(--color-muted-foreground, #777); }
  .small { font-size: 11px; }
  .spacer { flex: 1; }
  .center { flex: 1; display: flex; flex-direction: column; align-items: center; justify-content: center; gap: 12px; }
  .error-text { color: var(--color-destructive, #c62828); }

  .toolbar {
    display: flex; align-items: center; gap: 8px;
    padding: 10px 14px;
    border-bottom: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff);
  }
  .bucket-label { display: flex; align-items: center; gap: 6px; font-size: 12px; }
  .bucket-select {
    font: inherit; padding: 4px 8px; border-radius: 6px;
    border: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff); color: inherit;
  }
  .badge {
    font-size: 11px; padding: 2px 8px; border-radius: 999px;
    background: var(--color-muted, #f5f5f5); color: var(--color-muted-foreground, #777);
  }
  .badge.ro { color: var(--color-destructive, #c62828); }

  .btn {
    font: inherit; font-size: 12px; padding: 5px 10px; border-radius: 6px; cursor: pointer;
    border: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff); color: inherit;
    white-space: nowrap;
  }
  .btn:hover:not(:disabled) { background: var(--color-muted, #f5f5f5); }
  .btn:disabled { opacity: 0.45; cursor: default; }
  .btn.icon { padding: 5px 9px; }
  .btn.danger { color: var(--color-destructive, #c62828); border-color: color-mix(in srgb, var(--color-destructive, #c62828) 40%, transparent); }
  .btn.danger:hover:not(:disabled) { background: color-mix(in srgb, var(--color-destructive, #c62828) 10%, transparent); }
  .btn.ghost { border-color: transparent; background: transparent; }

  .pathbar {
    display: flex; align-items: center; gap: 4px;
    padding: 6px 14px;
    border-bottom: 1px solid var(--color-border, #e5e5e5);
    overflow: hidden; white-space: nowrap;
  }
  .crumb { font: inherit; font-size: 12px; border: none; background: none; color: inherit; cursor: pointer; padding: 2px 4px; border-radius: 4px; }
  .crumb:hover { background: var(--color-muted, #f5f5f5); }
  .crumb-sep { color: var(--color-muted-foreground, #777); }
  .domain-chip {
    font-size: 11px; padding: 2px 9px; border-radius: 999px; margin-left: 6px;
    max-width: 280px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    background: var(--color-muted, #f5f5f5);
    border: none; color: var(--color-muted-foreground, #777);
    font-family: var(--font-mono, Consolas, monospace);
  }
  button.domain-chip { cursor: pointer; }
  button.domain-chip:hover { color: var(--color-foreground, #111); }

  .columns { flex: 1; display: flex; min-height: 0; }
  .list-pane { flex: 1.4; min-width: 0; display: flex; flex-direction: column; overflow: hidden; }
  .list-scroll { flex: 1; min-height: 0; overflow: auto; }
  .preview-pane {
    flex: 1; min-width: 260px; display: flex; flex-direction: column;
    border-left: 1px solid var(--color-border, #e5e5e5);
    overflow: auto; position: relative;
  }
  .placeholder { flex: 1; display: flex; align-items: center; justify-content: center; padding: 24px; text-align: center; }
  .placeholder p { margin: 0 0 10px; }
  .empty-actions { display: flex; justify-content: center; gap: 8px; }
  .filter {
    width: 150px; font: inherit; font-size: 12px; padding: 3px 8px; border-radius: 6px;
    border: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff); color: inherit;
  }
  .filter:focus { outline: none; border-color: var(--color-accent, #888); }

  .head-row { position: sticky; top: 0; z-index: 1; background: var(--color-background, #fff); border-bottom: 1px solid var(--color-border, #e5e5e5); font-size: 11px; }
  .head-row span { color: var(--color-muted-foreground, #777); font-weight: 500; }
  .row {
    display: grid; grid-template-columns: minmax(0, 1fr) 84px 132px;
    align-items: center; gap: 8px;
    padding: 6px 14px; border-bottom: 1px solid color-mix(in srgb, var(--color-border, #e5e5e5) 55%, transparent);
    cursor: pointer;
  }
  .row:hover { background: var(--color-muted, #f5f5f5); }
  .row.selected { background: color-mix(in srgb, var(--color-accent, #efefef) 70%, transparent); }
  .col-time { font-size: 11px; }
  .name-cell { display: flex; align-items: center; gap: 8px; min-width: 0; }
  .name-text { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .icon { width: 16px; height: 16px; flex: none; }
  .head-btn {
    font: inherit; font-size: 11px; font-weight: 500;
    color: var(--color-muted-foreground, #777);
    border: none; background: none; cursor: pointer; padding: 0; text-align: left;
  }
  .head-btn:hover { color: var(--color-foreground, #111); }
  .pager {
    display: flex; align-items: center; justify-content: flex-end; gap: 8px;
    padding: 8px 14px; border-top: 1px solid var(--color-border, #e5e5e5);
  }
  .page-size {
    font: inherit; font-size: 12px; padding: 3px 6px; border-radius: 6px;
    border: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff); color: inherit;
  }

  .preview-pane :global(.preview-image) { margin: auto; max-width: 92%; max-height: 70%; object-fit: contain; }
  .preview-text {
    margin: 0; padding: 12px 14px; font: 11px/1.5 var(--font-mono, Consolas, monospace);
    white-space: pre-wrap; word-break: break-all; overflow: auto; flex: 1;
  }
  .preview-meta {
    display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
    padding: 8px 14px; border-top: 1px solid var(--color-border, #e5e5e5);
  }
  .meta-name { font-weight: 500; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; max-width: 50%; }

  .actions {
    display: flex; align-items: center; gap: 8px;
    padding: 8px 14px;
    border-top: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff);
  }
  .selection-name { max-width: 30%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }

  .transfers {
    border-top: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff);
    max-height: 168px; overflow: auto;
  }
  .transfers-head { display: flex; align-items: center; justify-content: space-between; padding: 6px 14px 2px; font-weight: 500; }
  .transfer { display: flex; align-items: center; gap: 8px; padding: 4px 14px; }
  .transfer-kind { width: 16px; text-align: center; }
  .transfer-name { width: 22%; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
  .transfer-bar {
    flex: 1; height: 6px; border-radius: 999px; overflow: hidden;
    background: var(--color-muted, #f0f0f0);
  }
  .transfer-fill { display: block; height: 100%; background: var(--color-primary, #2563eb); transition: width 0.2s; }
  .transfer-fill.done { background: #16a34a; }
  .transfer-size { width: 130px; text-align: right; }
  .status { width: 16px; text-align: center; }
  .done-text { color: #16a34a; }

  .drop-overlay {
    position: absolute; inset: 0; z-index: 30;
    display: flex; align-items: center; justify-content: center;
    background: color-mix(in srgb, var(--color-background, #fff) 55%, transparent);
    backdrop-filter: blur(2px);
    pointer-events: none;
  }
  .drop-card {
    padding: 18px 30px; border-radius: 12px; font-size: 14px;
    border: 2px dashed var(--color-primary, #2563eb);
    background: var(--color-background, #fff);
  }

  .toast {
    position: absolute; left: 50%; bottom: 46px; transform: translateX(-50%);
    z-index: 50; padding: 8px 16px; border-radius: 8px;
    background: color-mix(in srgb, var(--color-foreground, #111) 88%, transparent);
    color: var(--color-background, #fff); font-size: 12px;
  }

  .modal-backdrop {
    position: absolute; inset: 0; z-index: 60;
    display: flex; align-items: center; justify-content: center;
    background: color-mix(in srgb, var(--color-foreground, #111) 32%, transparent);
  }
  .modal {
    width: min(420px, 92%); padding: 16px 18px; border-radius: 10px;
    background: var(--color-background, #fff);
    box-shadow: 0 18px 44px rgba(0, 0, 0, 0.22);
  }
  .modal.wide { width: min(560px, 94%); }
  .modal h3 { margin: 0 0 10px; font-size: 14px; }
  .modal p { margin: 0 0 10px; }
  .modal-actions { display: flex; justify-content: flex-end; gap: 8px; margin-top: 12px; }
  .field {
    width: 100%; font: inherit; font-size: 12px; padding: 6px 9px; border-radius: 6px;
    border: 1px solid var(--color-border, #e5e5e5);
    background: var(--color-background, #fff); color: inherit;
    box-sizing: border-box;
  }
  .field.mono { font-family: var(--font-mono, Consolas, monospace); font-size: 11px; }
  .domain-rows { display: flex; flex-direction: column; gap: 8px; max-height: 260px; overflow: auto; }
  .domain-row { display: flex; align-items: center; gap: 6px; }
  .domain-bucket {
    flex: 0 0 auto; max-width: 170px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap;
    font-weight: 600;
  }
  .domain-bucket-input { width: 170px; flex: 0 0 auto; }
  .domain-eq { color: var(--color-muted-foreground, #777); }
  .domain-row .field { flex: 1; width: auto; }
  .link-row { display: flex; gap: 8px; }
</style>
