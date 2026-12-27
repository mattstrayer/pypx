import { describe, expect, it } from "vitest";
import { createSSRApp, h } from "vue";
import { renderToString } from "vue/server-renderer";
import PackageMaintainers from "../PackageMaintainers.vue";

// The approved package-page fix must tolerate old cached null maintainer lists.
describe("cached package metadata", () => {
  it("renders when maintainers are null", async () => {
    const app = createSSRApp({
      render: () => h(PackageMaintainers, { maintainers: null as never }),
    });
    expect(await renderToString(app)).not.toContain("Maintainers");
  });
});
