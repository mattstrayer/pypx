import type { Dependency } from "~/types/api";

// Counts the projects a list names. A project listed once per environment
// marker counts once, and names compare by PEP 503 normalization.
export function requiredProjectCount(deps: Dependency[] | undefined | null): number {
  const names = new Set((deps ?? []).map((d) => d.name.toLowerCase().replace(/[-_.]+/g, "-")));
  return names.size;
}
