import { safeDecode } from "./format.js";

// parseTarget resolves a pasted object URL or path into a navigation
// target: which bucket, which folder prefix, and optionally a file to
// select once the folder loads. Tolerates double slashes, URL-encoding,
// schemes, bare "domain/path" strings and plain key paths.
//
//   https://cdn.example.com//docs/a.jpg  -> bucket via bound domain, docs/, a.jpg
//   cdn.example.com/docs/a.jpg           -> same, matched by bare domain
//   docs/a.jpg                           -> current bucket
//   /docs/sub/                           -> current bucket, folder docs/sub/
//   qiniu://bucket/docs/a.jpg            -> named bucket
export function parseTarget(input, { buckets = [], currentBucket = "", connectionDomain = "" } = {}) {
  const raw = String(input || "").trim().replace(/^["'<（【]+|["'>）】]+$/g, "");
  if (!raw) throw new Error("empty input");

  let bucket = "";
  let rest = raw;
  const defaultBucket = (buckets.find((item) => item.default) || {}).name || currentBucket;

  if (/^qiniu:\/\//i.test(raw)) {
    const after = raw.slice(8);
    const slash = after.indexOf("/");
    bucket = slash >= 0 ? after.slice(0, slash) : after;
    rest = slash >= 0 ? after.slice(slash + 1) : "";
  } else if (/^[a-z][a-z0-9+.-]*:\/\//i.test(raw)) {
    const after = raw.slice(raw.indexOf("://") + 3);
    const slash = after.indexOf("/");
    const host = (slash >= 0 ? after.slice(0, slash) : after).split(":")[0].toLowerCase();
    rest = slash >= 0 ? after.slice(slash + 1) : "";
    const match = buckets.find((item) => (item.domains || []).some((candidate) => candidate.toLowerCase() === host));
    if (match) {
      bucket = match.name;
    } else if (connectionDomain && host === connectionDomain.toLowerCase()) {
      bucket = defaultBucket;
    } else {
      // An unknown host cannot select a bucket; browse the current one.
      bucket = currentBucket;
    }
  } else {
    const slash = raw.indexOf("/");
    const head = slash >= 0 ? raw.slice(0, slash) : raw;
    const looksLikeHost = /^[a-z0-9-]+(\.[a-z0-9-]+)+$/i.test(head);
    const match = looksLikeHost
      ? buckets.find((item) => (item.domains || []).some((candidate) => candidate.toLowerCase() === head.toLowerCase()))
      : null;
    if (match) {
      bucket = match.name;
      rest = slash >= 0 ? raw.slice(slash + 1) : "";
    } else {
      rest = raw;
    }
  }

  const hadTrailingSeparator = /[/\\]$/.test(rest);
  const segments = rest
    .replace(/\\+/g, "/")
    .split("/")
    .map((segment) => safeDecode(segment))
    .filter((segment) => segment.length > 0);
  for (const segment of segments) {
    if (segment === "." || segment === "..") throw new Error(`invalid path segment: ${segment}`);
  }

  if (!bucket) bucket = currentBucket;
  if (segments.length === 0) return { bucket, prefix: "", key: "" };
  if (hadTrailingSeparator) return { bucket, prefix: `${segments.join("/")}/`, key: "" };
  return {
    bucket,
    prefix: segments.length > 1 ? `${segments.slice(0, -1).join("/")}/` : "",
    key: segments[segments.length - 1],
  };
}
