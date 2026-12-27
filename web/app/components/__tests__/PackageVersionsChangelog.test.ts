// Intent (PYPX-57, audit P14 web-a11y-tabs-changelog-diff): a version's changelog opens from
// a focusable button that reports whether it is expanded, not only by clicking the row.
import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import PackageVersions from "../PackageVersions.vue";

const fetchVersions = vi.fn().mockResolvedValue([
  {
    version: "0.28.1",
    install_size: 123456,
    module_format: "pure",
    upload_time: "2024-12-06T15:00:00Z",
    files: [],
  },
  {
    version: "0.28.0",
    install_size: 123000,
    module_format: "pure",
    upload_time: "2024-11-28T09:00:00Z",
    files: [],
  },
]);
// Only 0.28.1 has a changelog entry, so only its row can expand.
const fetchChangelog = vi.fn().mockResolvedValue({
  package: "httpx",
  source: "github_changelog_file",
  repo_url: "https://github.com/encode/httpx",
  entries: [
    {
      version: "0.28.1",
      tag_name: "0.28.1",
      title: "0.28.1 (6th December, 2024)",
      body: "Fix SSL case where verify=False together with client side certificates.",
      body_html: "",
      published_at: "2024-12-06T15:00:00Z",
      url: "https://github.com/encode/httpx/releases/tag/0.28.1",
    },
  ],
});

mockNuxtImport("useApi", () => () => ({ fetchVersions, fetchChangelog }));

describe("PackageVersions changelog toggle", () => {
  it("opens and closes a version's changelog from a button that reports aria-expanded", async () => {
    const wrapper = await mountSuspended(PackageVersions, { props: { name: "httpx" } });

    await vi.waitFor(() => expect(wrapper.find("button[aria-expanded]").exists()).toBe(true));

    const toggles = wrapper.findAll("button[aria-expanded]");
    expect(toggles).toHaveLength(1);
    const toggle = toggles[0]!;
    expect(toggle.attributes("aria-expanded")).toBe("false");
    expect(toggle.attributes("aria-label")).toBe("Show changelog for 0.28.1");
    expect(wrapper.text()).not.toContain("Fix SSL case");

    await toggle.trigger("click");
    expect(toggle.attributes("aria-expanded")).toBe("true");
    expect(toggle.attributes("aria-label")).toBe("Hide changelog for 0.28.1");
    expect(wrapper.text()).toContain("Fix SSL case");
    const panel = wrapper.find(`[id="${toggle.attributes("aria-controls")}"]`);
    expect(panel.text()).toContain("Fix SSL case");

    await toggle.trigger("click");
    expect(toggle.attributes("aria-expanded")).toBe("false");
    expect(wrapper.text()).not.toContain("Fix SSL case");
  });

  it("still opens the changelog when the row is clicked, once per click", async () => {
    const wrapper = await mountSuspended(PackageVersions, { props: { name: "httpx" } });
    await vi.waitFor(() => expect(wrapper.find("button[aria-expanded]").exists()).toBe(true));

    await wrapper.find("tbody tr").trigger("click");
    expect(wrapper.find("button[aria-expanded]").attributes("aria-expanded")).toBe("true");
  });
});
