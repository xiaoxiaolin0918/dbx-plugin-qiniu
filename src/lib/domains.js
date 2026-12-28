// The workbench keeps a hand-configured bucket→domain map in plugin
// storage. parseDomainMapText reads the same "bucket=domain" text format
// as the connection field (pairs split on ; or newlines, separator = or
// :), skipping blank and malformed lines instead of failing wholesale.
export function parseDomainMapText(text) {
  const map = {};
  for (const rawLine of String(text || "").split(/[\n;]+/)) {
    const line = rawLine.trim();
    if (!line) continue;
    let name = "";
    let domain = "";
    const equals = line.indexOf("=");
    const colon = line.indexOf(":");
    // A colon can also be a scheme separator, so prefer "=" when present.
    if (equals >= 0 && (colon < 0 || equals < colon)) {
      name = line.slice(0, equals);
      domain = line.slice(equals + 1);
    } else if (colon >= 0) {
      name = line.slice(0, colon);
      domain = line.slice(colon + 1);
    } else {
      continue;
    }
    name = name.trim().toLowerCase();
    // Domains are hosts only: drop any scheme and path a pasted URL carries.
    domain = domain.trim().toLowerCase().replace(/^https?:\/\//, "").split("/")[0];
    if (!name || !domain) continue;
    map[name] = domain;
  }
  return map;
}

export function formatDomainMap(map) {
  return Object.entries(map || {})
    .map(([bucket, domain]) => `${bucket}=${domain}`)
    .join("\n");
}
