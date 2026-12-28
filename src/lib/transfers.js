// Upload and download orchestration over the host fileTransfer API and the
// sidecar's chunked transfer methods. The dependencies (invoke,
// fileTransfer, decodeBase64) are injected so the flows stay testable
// without a DBX host.

// buildUploadKey joins a folder prefix with a picked file's path. Dropped
// folders carry a relativePath ("folder/nested/a.csv"); every segment is
// percent-encoded to match the URIs the backend's listing returns.
export function buildUploadKey(prefix, relativePath) {
  const path = String(relativePath || "").replace(/\\/g, "/");
  const segments = path.split("/").filter((segment) => segment.length > 0);
  if (segments.length === 0) throw new Error("empty upload path");
  for (const segment of segments) {
    if (segment === "." || segment === "..") throw new Error(`invalid upload path: ${relativePath}`);
  }
  const base = prefix.endsWith("/") ? prefix : prefix === "" ? "" : `${prefix}/`;
  return base + segments.map(encodeURIComponent).join("/");
}

// base64ToBytes decodes a base64 payload through atob in slices, so multi-
// megabyte chunks do not build one giant binary string.
export function base64ToBytes(value) {
  const raw = atob(value);
  const bytes = new Uint8Array(raw.length);
  for (let index = 0; index < raw.length; index += 1) {
    bytes[index] = raw.charCodeAt(index);
  }
  return bytes;
}

const THROW_ABORT = () => {
  throw new DOMException("cancelled", "AbortError");
};

export function throwIfAborted(signal) {
  if (signal?.aborted) THROW_ABORT();
}

// uploadHandle streams one picked file (an open read handle from
// fileTransfer.pick or onDrop) into the sidecar's upload session.
export async function uploadHandle(handle, { bucket, prefix, overwrite, invoke, fileTransfer, onProgress, signal }) {
  throwIfAborted(signal);
  const key = buildUploadKey(prefix, handle.relativePath || handle.name);
  const opened = await invoke(
    "qiniu/upload/open",
    {
      bucket,
      key,
      size: handle.size || 0,
      contentType: handle.contentType || "",
      overwrite: Boolean(overwrite),
    },
    { timeoutMs: 120000 }
  );
  const onAbort = () => {
    void invoke("qiniu/upload/abort", { uploadId: opened.uploadId }, { timeoutMs: 30000 }).catch(() => undefined);
  };
  signal?.addEventListener("abort", onAbort, { once: true });
  const releaseHandle = () => fileTransfer?.cancel?.(handle.handleId)?.catch?.(() => undefined);
  try {
    const chunkBytes = Math.max(64 * 1024, Number(opened.chunkBytes) || 1024 * 1024);
    let offset = 0;
    for (;;) {
      throwIfAborted(signal);
      const chunk = await fileTransfer.read(handle.handleId, offset, chunkBytes);
      if (chunk.dataBase64 && chunk.length > 0) {
        await invoke("qiniu/upload/write", { uploadId: opened.uploadId, dataBase64: chunk.dataBase64 });
      }
      offset += chunk.length || 0;
      onProgress?.(Math.min(offset, handle.size || offset));
      if (chunk.eof) break;
    }
    const result = await invoke("qiniu/upload/finish", { uploadId: opened.uploadId }, { timeoutMs: 120000 });
    return { key, result };
  } catch (cause) {
    onAbort();
    throwIfAborted(signal);
    throw cause;
  } finally {
    signal?.removeEventListener("abort", onAbort);
    releaseHandle();
  }
}

// downloadEntry streams one object into a host save target chosen by the
// user. Resolves the saved name; rejects when the dialog is cancelled.
export async function downloadEntry(entry, { invoke, fileTransfer, onProgress, signal, base64ToBytes: decode = base64ToBytes }) {
  throwIfAborted(signal);
  const key = decodeURIComponent(entry.key);
  const opened = await invoke(
    "qiniu/download/open",
    { bucket: entry.bucket, key, domain: entry.domain || "" },
    { timeoutMs: 120000 }
  );
  const onAbort = () => {
    void invoke("qiniu/download/close", { downloadId: opened.downloadId }, { timeoutMs: 30000 }).catch(() => undefined);
  };
  signal?.addEventListener("abort", onAbort, { once: true });
  try {
    throwIfAborted(signal);
    const target = await fileTransfer.beginSave({ name: key.split("/").pop() || "download", size: opened.size, contentType: opened.contentType || undefined });
    if (!target) {
      onAbort();
      throw new DOMException("save cancelled", "AbortError");
    }
    const chunkBytes = Math.max(64 * 1024, Number(target.chunkBytes) || 512 * 1024);
    let offset = 0;
    for (;;) {
      throwIfAborted(signal);
      const chunk = await invoke("qiniu/download/read", { downloadId: opened.downloadId, length: chunkBytes }, { timeoutMs: 120000 });
      if (chunk.length > 0) {
        await fileTransfer.write(target.handleId, offset, decode(chunk.dataBase64));
      }
      offset += chunk.length || 0;
      onProgress?.(Math.min(offset, opened.size || offset));
      if (chunk.eof) break;
    }
    await fileTransfer.finish(target.handleId);
    return { name: key.split("/").pop(), size: offset };
  } catch (cause) {
    onAbort();
    throwIfAborted(signal);
    throw cause;
  } finally {
    signal?.removeEventListener("abort", onAbort);
  }
}

// runTransfer drives one entry of the transfers panel: it reports progress
// through onUpdate and settles into "done" / "error" / "cancelled".
export async function runTransfer(record, worker) {
  record.status = "running";
  try {
    await worker(record.controller.signal);
    record.status = "done";
    record.done = record.size;
  } catch (cause) {
    record.status = cause?.name === "AbortError" ? "cancelled" : "error";
    record.error = cause?.name === "AbortError" ? "" : String(cause?.message || cause);
  }
}
