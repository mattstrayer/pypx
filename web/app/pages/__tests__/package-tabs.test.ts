// Intent (PYPX-57, audit P14 web-a11y-tabs-changelog-diff): the package tab strip tells
// assistive tech which tab is selected, and the selected tab lives in ?tab= so a link or
// the Back button restores it.
import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import type { DOMWrapper, VueWrapper } from "@vue/test-utils";
import PackagePage from "../packages/[name].vue";
import { packageFixture } from "./packageFixture";

const fetchPackage = vi.fn(async (name: string) => packageFixture(name));
const fetchVersions = vi.fn().mockResolvedValue([]);
const fetchStats = vi.fn().mockResolvedValue({ overall: [], python_versions: [], systems: [] });
const fetchSecurity = vi.fn().mockResolvedValue(null);
const fetchExtras = vi.fn().mockResolvedValue(null);
const fetchChangelog = vi.fn().mockResolvedValue(null);
const fetchDocsStatus = vi.fn().mockResolvedValue(null);

mockNuxtImport("useApi", () => () => ({
  fetchPackage,
  fetchVersions,
  fetchStats,
  fetchSecurity,
  fetchExtras,
  fetchChangelog,
  fetchDocsStatus,
}));

vi.stubGlobal("defineOgImage", () => undefined);
vi.stubGlobal("useSchemaOrg", () => undefined);

function tabNamed(wrapper: VueWrapper, label: string) {
  return wrapper
    .findAll('[role="tab"]')
    .find((t: DOMWrapper<Element>) => t.text().startsWith(label));
}

async function mountAt(route: string) {
  const wrapper = await mountSuspended(PackagePage, { route });
  await vi.waitFor(() => expect(wrapper.find('[role="tablist"]').exists()).toBe(true));
  return wrapper;
}

describe("package tabs", () => {
  it("marks the tab from ?tab= as selected and shows its panel", async () => {
    const wrapper = await mountAt("/packages/left?tab=versions");

    expect(wrapper.findAll('[role="tab"]').map((t) => t.attributes("aria-selected"))).toEqual([
      "false",
      "false",
      "true",
      "false",
    ]);

    const panel = wrapper.find('[role="tabpanel"]');
    expect(panel.exists()).toBe(true);
    const versions = tabNamed(wrapper, "Versions")!;
    expect(versions.attributes("aria-controls")).toBe(panel.attributes("id"));
    expect(panel.attributes("aria-labelledby")).toBe(versions.attributes("id"));
  });

  it("falls back to Overview for an unknown ?tab= value", async () => {
    const wrapper = await mountAt("/packages/left?tab=nonsense");

    expect(tabNamed(wrapper, "Overview")!.attributes("aria-selected")).toBe("true");
  });

  it("writes the clicked tab to ?tab= and restores the previous tab on Back", async () => {
    const router = useRouter();
    const wrapper = await mountAt("/packages/left");

    await tabNamed(wrapper, "Stats")!.trigger("click");
    await vi.waitFor(() => expect(router.currentRoute.value.query.tab).toBe("stats"));
    expect(tabNamed(wrapper, "Stats")!.attributes("aria-selected")).toBe("true");

    router.back();
    await vi.waitFor(() => expect(router.currentRoute.value.query.tab).toBeUndefined());
    await vi.waitFor(() =>
      expect(tabNamed(wrapper, "Overview")!.attributes("aria-selected")).toBe("true"),
    );
  });

  it("moves between tabs with the arrow keys and keeps only the selected tab in the tab order", async () => {
    const wrapper = await mountAt("/packages/left");

    expect(wrapper.findAll('[role="tab"]').map((t) => t.attributes("tabindex"))).toEqual([
      "0",
      "-1",
      "-1",
      "-1",
    ]);

    await tabNamed(wrapper, "Overview")!.trigger("keydown", { key: "ArrowRight" });
    await vi.waitFor(() =>
      expect(tabNamed(wrapper, "Dependencies")!.attributes("aria-selected")).toBe("true"),
    );

    await tabNamed(wrapper, "Dependencies")!.trigger("keydown", { key: "End" });
    await vi.waitFor(() =>
      expect(tabNamed(wrapper, "Stats")!.attributes("aria-selected")).toBe("true"),
    );
  });
});
