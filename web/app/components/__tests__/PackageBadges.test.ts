import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import PackageBadges from "../PackageBadges.vue";
import type { PackageData, SecurityData } from "~/types/api";

// Regression: the badge said "2 CVEs" for one advisory that osv.dev
// lists as a GHSA and a PYSEC record, and never said which version it meant.
const pkg = { name: "django", version: "5.2.16" } as PackageData;

function securityWith(count: number): SecurityData {
  return {
    package: "django",
    version: "5.2.16",
    checked_at: "2026-12-27T12:00:00Z",
    vulns: Array.from({ length: count }, (_, i) => ({
      id: `GHSA-test-${i}`,
      ids: [`GHSA-test-${i}`],
      summary: "Test advisory",
      severity: "HIGH",
      affected_range: "<5.2.17",
      fixed_in: ["5.2.17"],
      url: "https://osv.dev/vulnerability/GHSA-test",
    })),
  };
}

describe("PackageBadges security badge", () => {
  it("names the version the advisories affect", async () => {
    const wrapper = await mountSuspended(PackageBadges, {
      props: { pkg, security: securityWith(2) },
    });
    expect(wrapper.text()).toContain("2 advisories affecting v5.2.16");
    expect(wrapper.text()).not.toContain("CVE");
  });

  it("uses the singular for one advisory", async () => {
    const wrapper = await mountSuspended(PackageBadges, {
      props: { pkg, security: securityWith(1) },
    });
    expect(wrapper.text()).toContain("1 advisory affecting v5.2.16");
  });

  it("shows no badge when nothing affects the version", async () => {
    const wrapper = await mountSuspended(PackageBadges, {
      props: { pkg, security: securityWith(0) },
    });
    expect(wrapper.text()).not.toContain("advisor");
  });
});
