import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import PackageVersions from "../PackageVersions.vue";

const fetchVersions = vi.fn().mockResolvedValue([]);
const fetchChangelog = vi.fn().mockResolvedValue({ entries: [] });

mockNuxtImport("useApi", () => () => ({ fetchVersions, fetchChangelog }));

describe("PackageVersions", () => {
  it("refetches versions and changelog when the name prop changes", async () => {
    const wrapper = await mountSuspended(PackageVersions, { props: { name: "left" } });

    await vi.waitFor(() => {
      expect(fetchVersions).toHaveBeenCalledWith("left");
    });

    await wrapper.setProps({ name: "right" });

    await vi.waitFor(() => {
      expect(fetchVersions).toHaveBeenCalledWith("right");
    });
  });

  // Intent (PYPX-57, audit P14 web-error-states-misreported): a failed versions call shows an
  // error with a retry, not a table with only its header row.
  it("shows a load error with a working Retry when the versions request fails", async () => {
    fetchVersions.mockClear();
    fetchVersions.mockRejectedValueOnce({ statusCode: 502 });

    const wrapper = await mountSuspended(PackageVersions, { props: { name: "flaky-versions" } });

    await vi.waitFor(() => expect(wrapper.find('[role="alert"]').exists()).toBe(true));
    expect(wrapper.find('[role="alert"]').text()).toContain("Couldn't load versions");
    expect(wrapper.find("table").exists()).toBe(false);

    await wrapper.find('[role="alert"] button').trigger("click");

    await vi.waitFor(() => expect(wrapper.find('[role="alert"]').exists()).toBe(false));
    expect(wrapper.find("table").exists()).toBe(true);
    expect(fetchVersions).toHaveBeenCalledTimes(2);
  });
});

// requests 2.32.0 is yanked on PyPI with this reason; 2.32.3 is not.
describe("PackageVersions yanked releases", () => {
  it("tags a yanked release with its reason and leaves other releases alone", async () => {
    fetchVersions.mockResolvedValueOnce([
      {
        version: "2.32.3",
        install_size: 63000,
        module_format: "py3-none-any",
        upload_time: "2024-05-29T15:37:47Z",
        files: [],
      },
      {
        version: "2.32.0",
        install_size: 63695,
        module_format: "py3-none-any",
        upload_time: "2024-05-20T16:08:19Z",
        files: [],
        yanked: true,
        yanked_reason: "Yanked due to conflicts with CVE-2024-35195 mitigation",
      },
    ]);
    const wrapper = await mountSuspended(PackageVersions, { props: { name: "requests-yank" } });

    await vi.waitFor(() => {
      expect(wrapper.findAll("tbody tr")).toHaveLength(2);
    });
    const rows = wrapper.findAll("tbody tr");
    expect(rows[0]!.find('[data-testid="yanked-tag"]').exists()).toBe(false);
    const tag = rows[1]!.find('[data-testid="yanked-tag"]');
    expect(tag.text()).toBe("yanked");
    expect(tag.attributes("title")).toBe("Yanked due to conflicts with CVE-2024-35195 mitigation");
  });
});
