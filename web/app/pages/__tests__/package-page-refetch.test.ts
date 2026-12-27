import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import { reactive } from "vue";
import PackagePage from "../packages/[name].vue";
import { packageFixture } from "./packageFixture";

// `matched` holds one record per nested route level, as vue-router reports it:
// the package page alone for /packages/left, plus a child for /packages/left/docs.
const routeMock = reactive({
  params: { name: "left" },
  path: "/packages/left",
  fullPath: "/packages/left",
  query: {},
  matched: [{}] as object[],
});

mockNuxtImport("useRoute", () => () => routeMock);

const fetchPackage = vi.fn(async (name: string) => packageFixture(name));
const fetchSecurity = vi.fn().mockResolvedValue(null);
const fetchExtras = vi.fn().mockResolvedValue(null);
const fetchChangelog = vi.fn().mockResolvedValue(null);
const fetchDocsStatus = vi.fn().mockResolvedValue(null);

mockNuxtImport("useApi", () => () => ({
  fetchPackage,
  fetchSecurity,
  fetchExtras,
  fetchChangelog,
  fetchDocsStatus,
}));

describe("packages/[name].vue refetch on client-side navigation", () => {
  it("refetches package data when the route name param changes", async () => {
    vi.stubGlobal("defineOgImage", () => undefined);
    vi.stubGlobal("useSchemaOrg", () => undefined);

    const wrapper = await mountSuspended(PackagePage);

    await vi.waitFor(() => {
      expect(wrapper.text()).toContain("left");
    });

    routeMock.params.name = "right";
    routeMock.path = "/packages/right";
    routeMock.fullPath = "/packages/right";

    await vi.waitFor(() => {
      expect(fetchPackage).toHaveBeenCalledWith("right");
    });

    await vi.waitFor(() => {
      expect(wrapper.text()).toContain("right");
    });
  });

  // Bug source: https://pypx.app/packages/requests/ answered a blank 200 page
  // because the page compared route.path to /packages/{name} as a string.
  it("renders the package for a URL with a trailing slash", async () => {
    vi.stubGlobal("defineOgImage", () => undefined);
    vi.stubGlobal("useSchemaOrg", () => undefined);
    routeMock.params.name = "requests";
    routeMock.path = "/packages/requests/";
    routeMock.fullPath = "/packages/requests/";
    routeMock.matched = [{}];

    const wrapper = await mountSuspended(PackagePage);

    await vi.waitFor(() => {
      expect(wrapper.text()).toContain("v1.0.0");
    });
  });

  it("leaves a nested route such as /docs to its own page", async () => {
    vi.stubGlobal("defineOgImage", () => undefined);
    vi.stubGlobal("useSchemaOrg", () => undefined);
    routeMock.params.name = "requests";
    routeMock.path = "/packages/requests/docs";
    routeMock.fullPath = "/packages/requests/docs";
    routeMock.matched = [{}, {}];

    const wrapper = await mountSuspended(PackagePage);

    expect(wrapper.text()).not.toContain("v1.0.0");
  });
});
