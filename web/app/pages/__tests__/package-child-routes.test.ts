// Intent (PYPX-57, audit P14 web-data-loading-deviations): the package page renders its
// child routes (/docs, /diff, /:version), and those pages must not trigger the overview's
// security, extras and docs-status requests that they never show.
import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import PackagePage from "../packages/[name].vue";
import { packageFixture } from "./packageFixture";

const fetchPackage = vi.fn(async (name: string) => packageFixture(name));
const fetchSecurity = vi.fn().mockResolvedValue(null);
const fetchExtras = vi.fn().mockResolvedValue(null);
const fetchDocsStatus = vi.fn().mockResolvedValue(null);

mockNuxtImport("useApi", () => () => ({
  fetchPackage,
  fetchSecurity,
  fetchExtras,
  fetchDocsStatus,
}));

vi.stubGlobal("defineOgImage", () => undefined);
vi.stubGlobal("useSchemaOrg", () => undefined);

// A mounted page keeps watching the route, so each test unmounts its own before the next navigates.
const mounted: Array<{ unmount: () => void }> = [];
afterEach(() => {
  for (const wrapper of mounted.splice(0)) wrapper.unmount();
});

beforeEach(() => {
  fetchSecurity.mockClear();
  fetchExtras.mockClear();
  fetchDocsStatus.mockClear();
});

describe("package page secondary fetches", () => {
  it("fires security, extras and docs-status on the overview", async () => {
    mounted.push(await mountSuspended(PackagePage, { route: "/packages/overview-pkg" }));

    await vi.waitFor(() => expect(fetchSecurity).toHaveBeenCalled());
    expect(fetchExtras).toHaveBeenCalledWith("overview-pkg");
    expect(fetchDocsStatus).toHaveBeenCalledWith("overview-pkg");
  });

  it.each(["docs", "diff", "1.0.0"])("fires none of them on the /%s child route", async (child) => {
    mounted.push(
      await mountSuspended(PackagePage, {
        route: `/packages/child-pkg-${child}/${child}`,
        global: { stubs: { NuxtPage: true } },
      }),
    );

    // The overview's requests start right after setup, so one settled tick is enough to see them.
    await new Promise((resolve) => setTimeout(resolve, 100));
    expect(fetchSecurity).not.toHaveBeenCalled();
    expect(fetchExtras).not.toHaveBeenCalled();
    expect(fetchDocsStatus).not.toHaveBeenCalled();
  });
});
