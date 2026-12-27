import { describe, it, expect } from "vitest";
import { describeProjectStatus } from "../projectStatus";

// PYPX-18 audit, P12: PyPI's Simple API reports typed-ast as archived and
// livetech-utils as quarantined; requests is active.
describe("describeProjectStatus", () => {
  it("names the statuses that need a notice", () => {
    expect(describeProjectStatus({ status: "archived" })?.label).toBe("Archived");
    expect(describeProjectStatus({ status: "deprecated" })?.label).toBe("Deprecated");
    expect(describeProjectStatus({ status: "quarantined" })?.label).toBe("Quarantined");
  });

  it("gives no notice for an active project, a missing status or an unknown one", () => {
    expect(describeProjectStatus({ status: "active" })).toBeUndefined();
    expect(describeProjectStatus(null)).toBeUndefined();
    expect(describeProjectStatus(undefined)).toBeUndefined();
    expect(describeProjectStatus({ status: "withdrawn" })).toBeUndefined();
  });
});
