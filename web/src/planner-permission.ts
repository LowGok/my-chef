import { validDate } from "./validation";

export type PlannerPointer = { key: string; owner: string; week: string; correction?: true };

export function plannerPath(handle: string): string {
  return `/planner-permissions/${encodeURIComponent(handle)}`;
}

export function readPlannerPointer(
  raw: string | null,
  owner: string,
): PlannerPointer | null {
  if (!raw) return null;
  try {
    const value = JSON.parse(raw) as Partial<PlannerPointer>;
    if (
      value.owner !== owner ||
      typeof value.key !== "string" ||
      !/^[0-9a-f]{32}$/.test(value.key) ||
      typeof value.week !== "string" ||
      !validDate(value.week) ||
      (value.correction !== undefined && value.correction !== true)
    )
      return null;
    return { key: value.key, owner, week: value.week, ...(value.correction ? { correction: true } : {}) };
  } catch {
    return null;
  }
}

export function plannerImageSource(
  url: string | null | undefined,
  suppress: boolean,
) {
  return !suppress &&
    url &&
    (url.startsWith("https://") ||
      /^\/api\/v1\/personal-photos\/[0-9a-f]{32}$/.test(url))
    ? url
    : null;
}
