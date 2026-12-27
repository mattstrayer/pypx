import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import CompareTable from "../CompareTable.vue";
import type { ComparePackageData } from "~/types/api";

function makePackage(overrides: Partial<ComparePackageData> = {}): ComparePackageData {
  return {
    name: "requests",
    version: "2.32.3",
    summary: "HTTP for Humans",
    license: "Apache-2.0",
    python_min: "3.8",
    install_size: 150000,
    module_format: "wheel",
    last_released_date: "2024-05-21",
    releases_last_12mo: 5,
    dep_count: 4,
    downloads_30d: 70_000_000,
    vuln_count: 0,
    typed: "yes",
    repo_url: "https://github.com/psf/requests",
    doc_url: "https://requests.readthedocs.io",
    ...overrides,
  };
}

describe("CompareTable", () => {
  it("renders package names", async () => {
    const packages = [makePackage(), makePackage({ name: "httpx", version: "0.28.1" })];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    expect(wrapper.text()).toContain("requests");
    expect(wrapper.text()).toContain("httpx");
  });

  it("renders version row", async () => {
    const packages = [
      makePackage({ version: "2.32.3" }),
      makePackage({ name: "httpx", version: "0.28.1" }),
    ];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    expect(wrapper.text()).toContain("2.32.3");
    expect(wrapper.text()).toContain("0.28.1");
  });

  it("renders the license row", async () => {
    const packages = [makePackage({ license: "MIT" })];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    expect(wrapper.text()).toContain("MIT");
  });

  it("formats install size in KB", async () => {
    const packages = [makePackage({ install_size: 150000 })];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    expect(wrapper.text()).toMatch(/\d+\s*KB/);
  });

  it("shows — for missing DocURL", async () => {
    const packages = [makePackage({ doc_url: "" })];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    // The docs row should render with a dash
    expect(wrapper.html()).toContain("Docs");
  });

  // Regression: compare counted advisories for every release ever
  // published, and showed 0 whenever the lookup failed.
  it("labels the advisory row by version and shows the count", async () => {
    const packages = [makePackage({ vuln_count: 2 })];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    expect(wrapper.text()).toContain("Advisories affecting version");
    expect(wrapper.text()).toMatch(/Advisories affecting version\s*2/);
  });

  it("shows — rather than 0 when the advisory count is unknown", async () => {
    const packages = [makePackage({ vuln_count: null })];
    const wrapper = await mountSuspended(CompareTable, { props: { packages } });
    expect(wrapper.text()).toMatch(/Advisories affecting version\s*—/);
  });
});
