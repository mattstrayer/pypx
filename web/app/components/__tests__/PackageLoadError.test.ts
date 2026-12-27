import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import PackageLoadError from "../PackageLoadError.vue";

// livetech-utils is quarantined on PyPI: its package JSON is 404, but the Simple
// index still lists it with that status.
describe("PackageLoadError", () => {
  it("explains a 404 for a quarantined project", async () => {
    const wrapper = await mountSuspended(PackageLoadError, {
      props: { status: 404, name: "livetech-utils", projectStatus: { status: "quarantined" } },
    });
    expect(wrapper.text()).toContain("Package quarantined");
    expect(wrapper.find('[data-testid="quarantined-notice"]').text()).toContain("livetech-utils");
    expect(wrapper.text()).not.toContain("Package not found");
  });

  it("keeps the plain not-found message when PyPI reports no status", async () => {
    const wrapper = await mountSuspended(PackageLoadError, {
      props: { status: 404, name: "no-such-project-here" },
    });
    expect(wrapper.text()).toContain("Package not found");
  });

  it("does not call a failed load quarantined just because the status says so", async () => {
    const wrapper = await mountSuspended(PackageLoadError, {
      props: { status: 502, name: "livetech-utils", projectStatus: { status: "quarantined" } },
    });
    expect(wrapper.text()).toContain("Package unavailable");
  });
});
