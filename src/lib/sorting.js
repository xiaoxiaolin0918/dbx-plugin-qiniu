// Client-side sorting of one loaded page of filesystem entries. Qiniu's
// listing is key-ascending on the server, so sorting applies to the loaded
// page; directories always group ahead of files.

export function sortEntries(entries, key = "name", dir = 1) {
  const factor = dir >= 0 ? 1 : -1;
  const collator = new Intl.Collator("zh-Hans-CN", { numeric: true });
  return [...entries].sort((a, b) => {
    if (a.kind !== b.kind) return a.kind === "directory" ? -1 : 1;
    let result;
    if (key === "size") {
      result = (Number(a.size) || 0) - (Number(b.size) || 0);
    } else if (key === "time") {
      result = String(a.modifiedAt || "").localeCompare(String(b.modifiedAt || ""));
    } else {
      result = collator.compare(String(a.name), String(b.name));
    }
    if (result === 0) result = collator.compare(String(a.name), String(b.name));
    return result * factor;
  });
}
