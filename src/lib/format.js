const UNIT = 1024;
const UNITS = ["KiB", "MiB", "GiB", "TiB", "PiB", "EiB"];

export function formatSize(bytes) {
  const value = Number(bytes);
  if (!Number.isFinite(value) || value < 0) return "";
  if (value < UNIT) return `${Math.round(value)} B`;
  let size = value;
  let index = -1;
  do {
    size /= UNIT;
    index += 1;
  } while (size >= UNIT && index < UNITS.length - 1);
  return `${size.toFixed(size >= 100 ? 0 : size >= 10 ? 1 : 2)} ${UNITS[index]}`;
}

// formatTime renders an RFC 3339 timestamp in the viewer's locale, or ""
// when the value is missing or unparseable.
export function formatTime(value) {
  if (!value) return "";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return String(value);
  return date.toLocaleString(undefined, { year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit" });
}

// percent of done/total, clamped to 0-100; null when the total is unknown.
export function percent(done, total) {
  const doneNumber = Number(done) || 0;
  const totalNumber = Number(total);
  if (!Number.isFinite(totalNumber) || totalNumber <= 0) return null;
  return Math.max(0, Math.min(100, Math.round((doneNumber / totalNumber) * 100)));
}

// decodeURIComponent that survives raw names; object keys arrive
// percent-encoded inside URIs, names should render as the user typed them.
export function safeDecode(value) {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}
