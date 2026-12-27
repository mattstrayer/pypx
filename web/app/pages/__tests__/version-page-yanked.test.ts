import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import { reactive } from "vue";
import VersionPage from "../packages/[name]/[version].vue";

const routeMock = reactive({
  params: { name: "requests", version: "2.32.0" },
  path: "/packages/requests/2.32.0",
  fullPath: "/packages/requests/2.32.0",
  query: {},
});
mockNuxtImport("useRoute", () => () => routeMock);

const fetchPackage = vi.fn().mockResolvedValue({ name: "requests", summary: "HTTP for Humans" });
const fetchVersions = vi.fn().mockResolvedValue([
  {
    version: "2.32.0",
    install_size: 63695,
    module_format: "py3-none-any",
    upload_time: "2024-05-20T16:08:19Z",
    files: [],
    yanked: true,
    yanked_reason: "Yanked due to conflicts with CVE-2024-35195 mitigation",
  },
  {
    version: "2.32.3",
    install_size: 63000,
    module_format: "py3-none-any",
    upload_time: "2024-05-29T15:37:47Z",
    files: [],
  },
]);
const fetchChangelog = vi.fn().mockResolvedValue(null);
mockNuxtImport("useApi", () => () => ({ fetchPackage, fetchVersions, fetchChangelog }));

describe("packages/[name]/[version].vue", () => {
  // requests 2.32.0 was yanked; the page used to offer its install command
  // exactly as for a good release.
  it("warns on a yanked version, with the reason", async () => {
    vi.stubGlobal("defineOgImage", () => undefined);
    const wrapper = await mountSuspended(VersionPage);

    await vi.waitFor(() => {
      expect(wrapper.find('[data-testid="yanked-notice"]').exists()).toBe(true);
    });
    const notice = wrapper.get('[data-testid="yanked-notice"]').text();
    expect(notice).toContain("yanked from PyPI");
    expect(notice).toContain("Yanked due to conflicts with CVE-2024-35195 mitigation");
  });

  it("shows no warning on a version PyPI did not yank", async () => {
    routeMock.params.version = "2.32.3";
    const wrapper = await mountSuspended(VersionPage);

    await vi.waitFor(() => {
      expect(wrapper.text()).toContain("2.32.3");
    });
    expect(wrapper.find('[data-testid="yanked-notice"]').exists()).toBe(false);
  });
});
