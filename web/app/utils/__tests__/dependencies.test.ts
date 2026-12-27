import { describe, it, expect } from "vitest";
import { requiredProjectCount } from "../dependencies";

describe("requiredProjectCount", () => {
  // pandas 3.1.2 requires_dist, as parsed by the API: numpy and tzdata appear
  // once per marker.
  it("counts a project listed once per marker as one", () => {
    expect(
      requiredProjectCount([
        { name: "numpy", constraint: ">=2.0.2", marker: 'python_version < "3.14"' },
        { name: "numpy", constraint: ">=2.3.3", marker: 'python_version >= "3.14"' },
        { name: "python-dateutil", constraint: ">=2.9.0" },
        { name: "tzdata", constraint: "", marker: 'sys_platform == "win32"' },
        { name: "tzdata", constraint: "", marker: 'sys_platform == "emscripten"' },
      ]),
    ).toBe(3);
  });

  it("treats names that differ only by case and separators as one project", () => {
    expect(
      requiredProjectCount([
        { name: "Typing_Extensions", constraint: "" },
        { name: "typing-extensions", constraint: ">=4" },
      ]),
    ).toBe(1);
  });

  it("returns 0 when there are no dependencies", () => {
    expect(requiredProjectCount([])).toBe(0);
    expect(requiredProjectCount(undefined)).toBe(0);
  });
});
