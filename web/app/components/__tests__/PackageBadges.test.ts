import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import PackageBadges from "../PackageBadges.vue";
import type { PackageData, SecurityData, ExtrasData } from "~/types/api";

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

// typed-ast 1.5.5 as PyPI lists it; PyPI's Simple API marks the project archived.
const typedAst = {
  name: "typed-ast",
  version: "1.5.5",
  license: "Apache License 2.0",
  install_size: 310000,
  module_format: "cp311-manylinux",
  python_versions: { constraint: ">=3.6", min_version: "3.6" },
  dependencies: { required: [], extras: {} },
} as unknown as PackageData;

const extras = (status: string): ExtrasData => ({
  package: "typed-ast",
  type_support: { status: "untyped" },
  project_status: { status },
  conda_forge: null,
});

describe("PackageBadges PEP 792 project status", () => {
  it("shows a badge for an archived project", async () => {
    const wrapper = await mountSuspended(PackageBadges, {
      props: { pkg: typedAst, extras: extras("archived") },
    });
    const badge = wrapper.find('[data-testid="project-status-badge"]');
    expect(badge.text()).toBe("Archived on PyPI");
    expect(badge.attributes("title")).toContain("read-only");
  });

  it("shows no badge for an active project", async () => {
    const wrapper = await mountSuspended(PackageBadges, {
      props: { pkg: typedAst, extras: extras("active") },
    });
    expect(wrapper.find('[data-testid="project-status-badge"]').exists()).toBe(false);
  });
});
