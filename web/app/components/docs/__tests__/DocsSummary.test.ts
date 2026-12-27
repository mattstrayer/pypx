// Intent (PYPX-57, audit P14 web-docs-page-empty-for-crawlers-and-agents): the summary is
// the docs content that server-rendered HTML and the Markdown twin carry.
import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import DocsSummary from "../DocsSummary.vue";

const summary = {
  total: 3,
  items: [
    {
      path: "httpx.get",
      kind: "function" as const,
      signature: "get(url, **kwargs)",
      summary: "Send a GET request.",
    },
    { path: "httpx.Client", kind: "class" as const, signature: "Client()", summary: "" },
  ],
};

describe("DocsSummary", () => {
  it("lists each symbol with its kind, signature and first docstring line", async () => {
    const wrapper = await mountSuspended(DocsSummary, { props: { name: "httpx", summary } });

    const rows = wrapper.findAll("li");
    expect(rows).toHaveLength(2);
    expect(rows[0]!.text()).toContain("httpx.get");
    expect(rows[0]!.text()).toContain("(function)");
    expect(rows[0]!.text()).toContain("get(url, **kwargs)");
    expect(rows[0]!.text()).toContain("Send a GET request.");
    expect(rows[1]!.text()).toContain("httpx.Client");
  });

  it("says how many of the package's symbols it lists when it lists only some", async () => {
    const wrapper = await mountSuspended(DocsSummary, { props: { name: "httpx", summary } });

    expect(wrapper.find("p").text()).toContain("2 of 3 symbols");
  });

  it("names the heading after the package", async () => {
    const wrapper = await mountSuspended(DocsSummary, { props: { name: "httpx", summary } });

    expect(wrapper.find("h2").text()).toBe("httpx API symbols");
  });
});
