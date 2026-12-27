import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import PackageStats from "../PackageStats.vue";

const fetchStats = vi.fn().mockResolvedValue({
  overall: [],
  python_versions: [],
  systems: [],
});

mockNuxtImport("useApi", () => () => ({ fetchStats }));

describe("PackageStats", () => {
  it("fetches stats on mount and refetches with the new period when the toggle is clicked", async () => {
    const wrapper = await mountSuspended(PackageStats, { props: { name: "requests" } });

    await vi.waitFor(() => {
      expect(fetchStats).toHaveBeenCalledWith("requests", "4w");
    });

    const buttons = wrapper.findAll("button");
    const threeMonthsButton = buttons.find((b) => b.text() === "3 months");
    expect(threeMonthsButton).toBeTruthy();
    await threeMonthsButton!.trigger("click");

    await vi.waitFor(() => {
      expect(fetchStats).toHaveBeenCalledWith("requests", "3m");
    });
  });

  // Intent (PYPX-57, audit P14 web-error-states-misreported): a failed stats call shows an
  // error with a retry, not a tab that holds only its period buttons.
  it("shows a load error with a working Retry when the stats request fails", async () => {
    fetchStats.mockClear();
    fetchStats.mockRejectedValueOnce({ statusCode: 429 });

    const wrapper = await mountSuspended(PackageStats, { props: { name: "flaky-stats" } });

    await vi.waitFor(() => expect(wrapper.find('[role="alert"]').exists()).toBe(true));
    expect(wrapper.find('[role="alert"]').text()).toContain("Couldn't load download stats");

    const retry = wrapper.find('[role="alert"] button');
    expect(retry.text()).toBe("Retry");
    await retry.trigger("click");

    await vi.waitFor(() => expect(wrapper.find('[role="alert"]').exists()).toBe(false));
    expect(fetchStats).toHaveBeenCalledTimes(2);
  });
});

describe("PackageStats before the first complete week", () => {
  it("says there is no complete week yet when pypistats answered with nothing", async () => {
    const wrapper = await mountSuspended(PackageStats, { props: { name: "brand-new-pkg" } });

    await vi.waitFor(() => {
      expect(wrapper.find('[data-testid="stats-empty"]').exists()).toBe(true);
    });
  });
});
