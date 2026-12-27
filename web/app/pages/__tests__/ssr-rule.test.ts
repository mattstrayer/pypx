// Intent (PYPX-57, audit P14 web-data-loading-deviations; AGENTS.md "Frontend data loading"):
// only package metadata blocks server rendering. The diff and compare results load after
// hydration, so a slow goopy diff or compare never delays the first byte.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import DiffPage from "../packages/[name]/diff.vue";
import ComparePage from "../compare.vue";

const asyncDataCalls = vi.hoisted(
  () => [] as Array<{ key: string; options: Record<string, unknown> }>,
);

mockNuxtImport("useAsyncData", (original) => {
  return (...args: unknown[]) => {
    const key = typeof args[0] === "function" ? (args[0] as () => string)() : String(args[0]);
    const options = args.find((a, i) => i > 0 && typeof a === "object" && a !== null) ?? {};
    asyncDataCalls.push({ key, options: options as Record<string, unknown> });
    return (original as (...a: unknown[]) => unknown)(...args);
  };
});

const fetchVersions = vi.fn().mockResolvedValue([]);
const fetchDiff = vi.fn().mockResolvedValue(null);
const fetchCompare = vi.fn().mockResolvedValue({ Packages: [], Skipped: [] });
mockNuxtImport("useApi", () => () => ({ fetchVersions, fetchDiff, fetchCompare }));

beforeEach(() => {
  asyncDataCalls.length = 0;
});

function optionsFor(prefix: string) {
  const call = asyncDataCalls.find((c) => c.key.startsWith(prefix));
  expect(call, `a useAsyncData call keyed ${prefix}*`).toBeDefined();
  return call!.options;
}

describe("SSR rule for query-driven pages", () => {
  it("loads the diff result after hydration, not during server rendering", async () => {
    await mountSuspended(DiffPage, { route: "/packages/django/diff?from=5.0&to=5.1" });

    expect(optionsFor("diff-django").server).toBe(false);
  });

  it("loads the compare result after hydration, not during server rendering", async () => {
    await mountSuspended(ComparePage, { route: "/compare?pkgs=flask,django" });

    expect(optionsFor("compare-").server).toBe(false);
  });
});
