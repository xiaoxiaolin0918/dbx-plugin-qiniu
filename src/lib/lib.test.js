import { strict as assert } from "node:assert";
import test from "node:test";
import { format, stringsFor } from "./i18n.js";
import { formatSize, formatTime, percent, safeDecode } from "./format.js";
import { base64ToBytes, buildUploadKey, runTransfer, uploadHandle } from "./transfers.js";
import { sortEntries } from "./sorting.js";
import { parseTarget } from "./path.js";
import { formatDomainMap, parseDomainMapText } from "./domains.js";

test("strings fall back to english and format placeholders", () => {
  assert.equal(stringsFor("zh-CN").title, "七牛云 Kodo");
  assert.equal(stringsFor("en").title, "Qiniu Kodo");
  assert.equal(stringsFor("fr").title, "Qiniu Kodo");
  assert.equal(format("{name} / {count}", { name: "a.txt", count: 3 }), "a.txt / 3");
  assert.equal(format("{missing}", {}), "{missing}");
});

test("formatSize renders human units", () => {
  assert.equal(formatSize(0), "0 B");
  assert.equal(formatSize(1023), "1023 B");
  assert.equal(formatSize(1536), "1.50 KiB");
  assert.equal(formatSize(5 * 1024 * 1024), "5.00 MiB");
  assert.equal(formatSize(-1), "");
});

test("formatTime localizes and tolerates garbage", () => {
  assert.equal(formatTime(""), "");
  assert.equal(formatTime("not-a-date"), "not-a-date");
  assert.match(formatTime("2023-11-14T22:13:20Z"), /2023/);
});

test("percent clamps and reports unknown totals", () => {
  assert.equal(percent(5, 10), 50);
  assert.equal(percent(20, 10), 100);
  assert.equal(percent(-3, 10), 0);
  assert.equal(percent(3, 0), null);
});

test("safeDecode keeps undecodable sequences intact", () => {
  assert.equal(safeDecode("a%20b"), "a b");
  assert.equal(safeDecode("100%"), "100%");
});

test("buildUploadKey encodes segments and rejects traversal", () => {
  assert.equal(buildUploadKey("docs/", "a b.png"), "docs/a%20b.png");
  assert.equal(buildUploadKey("", "folder/nested/a.csv"), "folder/nested/a.csv");
  assert.equal(buildUploadKey("docs", "x.txt"), "docs/x.txt");
  assert.equal(buildUploadKey("docs/", "folder\\win.txt"), "docs/folder/win.txt");
  assert.throws(() => buildUploadKey("", "../etc/passwd"));
  assert.throws(() => buildUploadKey("", ""));
});

test("base64ToBytes decodes ascii payloads", () => {
  const bytes = base64ToBytes(Buffer.from("hello").toString("base64"));
  assert.deepEqual([...bytes], [104, 101, 108, 108, 111]);
});

test("uploadHandle streams chunks then finishes", async () => {
  const calls = { invoke: [], reads: 0 };
  const chunks = ["aGVsbG8=", "d29ybGQ="]; // "hello", "world"
  const invoke = async (method, params) => {
    calls.invoke.push([method, params]);
    if (method === "qiniu/upload/open") return { uploadId: "up1", chunkBytes: 1024 };
    if (method === "qiniu/upload/write") return { received: 10 };
    return { key: "docs/a.txt", hash: "H" };
  };
  const fileTransfer = {
    read: async (handleId, offset) => {
      calls.reads += 1;
      const index = offset === 0 ? 0 : 1;
      return { dataBase64: chunks[index], length: 5, eof: index === 1 };
    },
    cancel: async () => calls.released === undefined,
  };
  const progress = [];
  const result = await uploadHandle(
    { handleId: "h1", name: "a.txt", size: 10 },
    {
      bucket: "b",
      prefix: "docs/",
      overwrite: false,
      invoke,
      fileTransfer,
      signal: null,
      onProgress: (done) => progress.push(done),
    }
  );
  assert.equal(result.key, "docs/a.txt");
  assert.deepEqual(calls.invoke.map(([method]) => method), ["qiniu/upload/open", "qiniu/upload/write", "qiniu/upload/write", "qiniu/upload/finish"]);
  assert.equal(calls.invoke[0][1].key, "docs/a.txt");
  assert.equal(calls.invoke[1][1].dataBase64, "aGVsbG8=");
  assert.equal(calls.invoke[2][1].dataBase64, "d29ybGQ=");
  assert.deepEqual(progress, [5, 10]);
});

test("uploadHandle aborts the session when the signal fires", async () => {
  const controller = new AbortController();
  const aborted = [];
  const invoke = async (method) => {
    if (method === "qiniu/upload/abort") aborted.push(true);
    if (method === "qiniu/upload/open") return { uploadId: "up2", chunkBytes: 1024 };
    return {};
  };
  const fileTransfer = {
    read: async () => {
      controller.abort();
      return { dataBase64: "YQ==", length: 1, eof: false };
    },
    cancel: async () => undefined,
  };
  await assert.rejects(
    uploadHandle({ handleId: "h", name: "x", size: 100 }, { bucket: "b", prefix: "", overwrite: false, invoke, fileTransfer, signal: controller.signal })
  );
  assert.ok(aborted.length >= 1);
});

test("sortEntries groups directories first and honours key plus direction", () => {
  const rows = [
    { name: "b.txt", kind: "file", size: 30, modifiedAt: "2024-01-02T00:00:00Z" },
    { name: "folder", kind: "directory" },
    { name: "a.txt", kind: "file", size: 10, modifiedAt: "2024-03-01T00:00:00Z" },
    { name: "a2.txt", kind: "file", size: 20, modifiedAt: "2024-02-01T00:00:00Z" },
    { name: "another", kind: "directory" },
  ];
  const byName = sortEntries(rows, "name", 1).map((row) => row.name);
  assert.deepEqual(byName, ["another", "folder", "a.txt", "a2.txt", "b.txt"]);
  const byNameDesc = sortEntries(rows, "name", -1).map((row) => row.name);
  assert.deepEqual(byNameDesc, ["folder", "another", "b.txt", "a2.txt", "a.txt"]);
  const bySize = sortEntries(rows, "size", -1).map((row) => row.name);
  assert.deepEqual(bySize, ["folder", "another", "b.txt", "a2.txt", "a.txt"]);
  const byTime = sortEntries(rows, "time", -1).map((row) => row.name);
  assert.deepEqual(byTime.slice(0, 2), ["folder", "another"]);
  assert.deepEqual(byTime.slice(2), ["a.txt", "a2.txt", "b.txt"]);
  // Numeric collation keeps a2 after a in a plain ascending sort.
  const numeric = sortEntries(rows.filter((row) => row.kind === "file"), "name", 1).map((row) => row.name);
  assert.deepEqual(numeric, ["a.txt", "a2.txt", "b.txt"]);
});

test("parseTarget resolves object URLs, bare domains and plain paths", () => {
  const buckets = [
    { name: "prod", default: true, domains: ["cdn.zhiyimes.com"] },
    { name: "other", domains: ["cdn.other.com"] },
  ];
  const options = { buckets, currentBucket: "prod", connectionDomain: "" };

  const url = parseTarget("https://cdn.zhiyimes.com//zhiyi-iipmes/md89fiqkldgdol.jpg", options);
  assert.deepEqual(url, { bucket: "prod", prefix: "zhiyi-iipmes/", key: "md89fiqkldgdol.jpg" });

  const bare = parseTarget("cdn.zhiyimes.com/zhiyi-iipmes/", options);
  assert.deepEqual(bare, { bucket: "prod", prefix: "zhiyi-iipmes/", key: "" });

  const plain = parseTarget("docs/a b.jpg", options);
  assert.deepEqual(plain, { bucket: "prod", prefix: "docs/", key: "a b.jpg" });

  const leading = parseTarget("/docs/sub/", options);
  assert.deepEqual(leading, { bucket: "prod", prefix: "docs/sub/", key: "" });

  const encoded = parseTarget("https://cdn.other.com/a%20b/%E4%B8%AD.png", options);
  assert.deepEqual(encoded, { bucket: "other", prefix: "a b/", key: "中.png" });

  const named = parseTarget("qiniu://other/x/y.png", options);
  assert.deepEqual(named, { bucket: "other", prefix: "x/", key: "y.png" });

  const configured = parseTarget("https://my-cdn.example.com/a/b.jpg", { ...options, connectionDomain: "my-cdn.example.com" });
  assert.deepEqual(configured, { bucket: "prod", prefix: "a/", key: "b.jpg" });

  const unknownHost = parseTarget("https://stranger.example.com/a/b.jpg", options);
  assert.deepEqual(unknownHost, { bucket: "prod", prefix: "a/", key: "b.jpg" });

  const root = parseTarget("/", options);
  assert.deepEqual(root, { bucket: "prod", prefix: "", key: "" });

  assert.throws(() => parseTarget("docs/../secret", options));
  assert.throws(() => parseTarget("   ", options));
});

test("runTransfer settles records into done, cancelled and error", async () => {
  const done = { status: "running", size: 10, done: 0, controller: new AbortController() };
  await runTransfer(done, async () => undefined);
  assert.equal(done.status, "done");
  assert.equal(done.done, 10);

  const cancelled = { status: "running", size: 10, done: 0, controller: new AbortController() };
  await runTransfer(cancelled, async () => {
    throw new DOMException("cancelled", "AbortError");
  });
  assert.equal(cancelled.status, "cancelled");
  assert.equal(cancelled.error, "");

  const failed = { status: "running", size: 10, done: 0, controller: new AbortController() };
  await runTransfer(failed, async () => {
    throw new Error("boom");
  });
  assert.equal(failed.status, "error");
  assert.equal(failed.error, "boom");
});

test("parseDomainMapText reads the connection-field pair format leniently", () => {
  assert.deepEqual(parseDomainMapText("a-bucket=cdn.example.com;\nother:cdn2.example.com"), {
    "a-bucket": "cdn.example.com",
    other: "cdn2.example.com",
  });
  assert.deepEqual(parseDomainMapText("Bucket = HTTPS://CDN.Example.COM/path/"), { bucket: "cdn.example.com" });
  // Blank and malformed lines are skipped, not fatal.
  assert.deepEqual(parseDomainMapText("\n  \nno-separator\n=domain.com\nbucket="), {});
  assert.deepEqual(parseDomainMapText(""), {});
  assert.deepEqual(parseDomainMapText(null), {});
});

test("formatDomainMap round-trips through the text format", () => {
  const map = { "a-bucket": "cdn.example.com", other: "cdn2.example.com" };
  assert.deepEqual(parseDomainMapText(formatDomainMap(map)), map);
  assert.equal(formatDomainMap({}), "");
  assert.equal(formatDomainMap(null), "");
});
