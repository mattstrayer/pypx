// Intent (PYPX-57, audit P14 web-error-states-misreported): a failed docs request is shown as
// a failure with a retry. Only the API's own "available: false" answer says docs do not exist.
import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import DocsPage from "../packages/[name]/docs.vue";
import { packageFixture } from "./packageFixture";

const fetchPackage = vi.fn(async (name: string) => packageFixture(name));
const fetchDocs = vi.fn();

mockNuxtImport("useApi", () => () => ({ fetchPackage, fetchDocs }));

vi.stubGlobal("defineOgImage", () => undefined);
vi.stubGlobal("useSchemaOrg", () => undefined);

describe("docs page request failures", () => {
  it("shows a load error and Retry, not 'not available', when the docs request fails", async () => {
    fetchDocs
      .mockRejectedValueOnce({ statusCode: 502 })
      .mockResolvedValueOnce({ available: false, reason: "no_artifact", modules: [] });

    const wrapper = await mountSuspended(DocsPage, { route: "/packages/flaky/docs" });

    await vi.waitFor(() => expect(wrapper.find('[role="alert"]').exists()).toBe(true));
    expect(wrapper.find('[role="alert"]').text()).toContain("Couldn't load API documentation");
    expect(wrapper.text()).not.toContain("not available for this package");

    await wrapper.find('[role="alert"] button').trigger("click");

    await vi.waitFor(() =>
      expect(wrapper.text()).toContain("API documentation is not available for this package."),
    );
    expect(wrapper.find('[role="alert"]').exists()).toBe(false);
    expect(fetchDocs).toHaveBeenCalledTimes(2);
  });
});
