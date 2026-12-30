import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import { reactive } from "vue";
import type { VueWrapper } from "@vue/test-utils";
import VersionPage from "../packages/[name]/[version].vue";

// Show the PEP 658 metadata and PEP 740 provenance links PyPI publishes for
// each file of a release. The files and links are packaging 26.4 as PyPI and
// the release file links endpoint answered on 2026-12-30: its sdist has
// provenance but no metadata file.
const routeMock = reactive({
  params: { name: "packaging", version: "26.4" },
  path: "/packages/packaging/26.4",
  fullPath: "/packages/packaging/26.4",
  query: {},
});
mockNuxtImport("useRoute", () => () => routeMock);

const wheel = "packaging-26.4-py3-none-any.whl";
const sdist = "packaging-26.4.tar.gz";
const wheelMetadata =
  "https://files.pythonhosted.org/packages/ba/7b/5504f91c9c2733f693d7759e50ede5d27119d4da7e5836c46d3b5ff81d56/packaging-26.4-py3-none-any.whl.metadata";
const wheelProvenance = `https://pypi.org/integrity/packaging/26.4/${wheel}/provenance`;
const sdistProvenance = `https://pypi.org/integrity/packaging/26.4/${sdist}/provenance`;

const fetchPackage = vi
  .fn()
  .mockResolvedValue({ name: "packaging", summary: "Core utilities for Python packages" });
const fetchVersions = vi.fn().mockResolvedValue([
  {
    version: "26.4",
    install_size: 140049,
    module_format: "py3-none-any",
    upload_time: "2026-11-23T00:00:00Z",
    files: [
      {
        filename: wheel,
        size: 140049,
        upload_time: "2026-11-23T00:00:00Z",
        package_type: "bdist_wheel",
        python_version: "py3",
      },
      {
        filename: sdist,
        size: 355877,
        upload_time: "2026-11-23T00:00:00Z",
        package_type: "sdist",
        python_version: "source",
      },
    ],
  },
]);
const fetchChangelog = vi.fn().mockResolvedValue(null);
const fetchReleaseFileLinks = vi.fn();
mockNuxtImport("useApi", () => () => ({
  fetchPackage,
  fetchVersions,
  fetchChangelog,
  fetchReleaseFileLinks,
}));

function linksOf(wrapper: VueWrapper, filename: string) {
  const row = wrapper.findAll("li").find((li) => li.text().includes(filename));
  return (row?.findAll("a") ?? []).map((a) => ({ text: a.text(), href: a.attributes("href") }));
}

describe("packages/[name]/[version].vue distribution files", () => {
  it("links each file to the metadata and provenance PyPI published for it", async () => {
    vi.stubGlobal("defineOgImage", () => undefined);
    fetchReleaseFileLinks.mockResolvedValueOnce([
      { filename: wheel, metadata_url: wheelMetadata, provenance_url: wheelProvenance },
      { filename: sdist, provenance_url: sdistProvenance },
    ]);
    const wrapper = await mountSuspended(VersionPage);

    await vi.waitFor(() => expect(linksOf(wrapper, sdist)).not.toEqual([]));
    expect(fetchReleaseFileLinks).toHaveBeenCalledWith("packaging", "26.4");
    expect(linksOf(wrapper, wheel)).toEqual([
      { text: "Metadata", href: wheelMetadata },
      { text: "Provenance", href: wheelProvenance },
    ]);
    expect(linksOf(wrapper, sdist)).toEqual([{ text: "Provenance", href: sdistProvenance }]);
    // Unmounting drops the page's cached links, so the next mount fetches again.
    wrapper.unmount();
  });

  it("keeps the file list and offers a retry when the links fail to load", async () => {
    vi.stubGlobal("defineOgImage", () => undefined);
    fetchReleaseFileLinks.mockRejectedValueOnce(new Error("502 Bad Gateway"));
    const wrapper = await mountSuspended(VersionPage);

    await vi.waitFor(() => expect(wrapper.find('[role="alert"]').exists()).toBe(true));
    expect(wrapper.get('[role="alert"]').text()).toContain(
      "Could not load metadata and provenance links.",
    );
    expect(wrapper.text()).toContain(wheel);
    expect(wrapper.text()).toContain(sdist);
    expect(linksOf(wrapper, wheel)).toEqual([]);

    fetchReleaseFileLinks.mockResolvedValueOnce([
      { filename: sdist, provenance_url: sdistProvenance },
    ]);
    await wrapper.get('[role="alert"] button').trigger("click");
    await vi.waitFor(() =>
      expect(linksOf(wrapper, sdist)).toEqual([{ text: "Provenance", href: sdistProvenance }]),
    );
    expect(wrapper.find('[role="alert"]').exists()).toBe(false);
  });
});
