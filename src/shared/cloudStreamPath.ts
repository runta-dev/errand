// A segment may contain dots, but never be exactly "." or ".." (URL resolution would collapse it).
const SEGMENT = String.raw`(?!\.{1,2}\/)[A-Za-z0-9._-]{1,160}`;
const CLOUD_RUN_EVENTS_PATH = new RegExp(String.raw`^\/v2\/agents\/${SEGMENT}\/runs\/${SEGMENT}\/events(?:\?after=-?\d+)?$`);

export function cloudRunEventsPath(value: unknown): string | undefined {
  return typeof value === "string" && CLOUD_RUN_EVENTS_PATH.test(value) ? value : undefined;
}
