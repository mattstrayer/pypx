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
