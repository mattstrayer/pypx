import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import PackageDependencies from "../PackageDependencies.vue";

// pandas 3.1.2 requires_dist, as the API parses it: numpy and tzdata appear
// once per marker, and the tzdata rows differ only by marker.
const dependencies = {
  required: [
    { name: "numpy", constraint: ">=2.0.2", marker: 'python_version < "3.14"' },
    { name: "numpy", constraint: ">=2.3.3", marker: 'python_version >= "3.14"' },
    { name: "python-dateutil", constraint: ">=2.9.0" },
    { name: "tzdata", constraint: "", marker: 'sys_platform == "win32"' },
    { name: "tzdata", constraint: "", marker: 'sys_platform == "emscripten"' },
  ],
  extras: { performance: [{ name: "bottleneck", constraint: ">=1.5.0" }] },
};

describe("PackageDependencies", () => {
  it("shows each requirement's marker and counts projects once", async () => {
    const wrapper = await mountSuspended(PackageDependencies, {
      props: { name: "pandas", dependencies },
    });

    expect(wrapper.text()).toContain("Required (3)");
    const markers = wrapper.findAll('[data-testid="dependency-marker"]').map((m) => m.text());
    expect(markers).toEqual([
      'if python_version < "3.14"',
      'if python_version >= "3.14"',
      'if sys_platform == "win32"',
      'if sys_platform == "emscripten"',
    ]);
    expect(wrapper.findAll("a").map((a) => a.text())).toEqual([
      "numpy",
      "numpy",
      "python-dateutil",
      "tzdata",
      "tzdata",
    ]);
  });
});
