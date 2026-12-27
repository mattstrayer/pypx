import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import { reactive } from "vue";
import PackagePage from "../packages/[name].vue";
import { packageFixture } from "./packageFixture";

const routeMock = reactive({
  params: { name: "left" },
  path: "/packages/left",
  fullPath: "/packages/left",
  query: {},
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
});
