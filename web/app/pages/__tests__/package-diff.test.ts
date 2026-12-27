// Intent (PYPX-57, audit P14): the diff page's two version pickers have accessible names.
import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import DiffPage from "../packages/[name]/diff.vue";

const fetchVersions = vi.fn().mockResolvedValue([
  {
    version: "5.1",
    install_size: 1,
    module_format: "pure",
    upload_time: "2024-08-07T00:00:00Z",
    files: [],
  },
  {
    version: "5.0",
    install_size: 1,
    module_format: "pure",
    upload_time: "2023-12-04T00:00:00Z",
    files: [],
  },
]);
const fetchDiff = vi.fn().mockResolvedValue(null);

mockNuxtImport("useApi", () => () => ({ fetchVersions, fetchDiff }));

describe("diff page version pickers", () => {
  it("names the two selects From version and To version", async () => {
    const wrapper = await mountSuspended(DiffPage, { route: "/packages/django/diff" });

    const selects = wrapper.findAll("select");
    expect(selects).toHaveLength(2);
    const names = selects.map((select) => {
      const label = wrapper.find(`label[for="${select.attributes("id")}"]`);
      return label.exists() ? label.text() : null;
    });
    expect(names).toEqual(["From version", "To version"]);
  });
});
