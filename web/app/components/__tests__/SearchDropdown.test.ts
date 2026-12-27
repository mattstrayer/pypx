import { describe, it, expect } from "vitest";
import { mountSuspended } from "@nuxt/test-utils/runtime";
import SearchDropdown from "../SearchDropdown.vue";
import type { SearchResult } from "~/types/api";

function makeResult(name: string): SearchResult {
  return { name, summary: `${name} summary`, downloads: 1000 };
}

describe("SearchDropdown", () => {
  it("wires listbox and option ids and aria-selected from listboxId", async () => {
    const results = [makeResult("requests"), makeResult("httpx")];
    const wrapper = await mountSuspended(SearchDropdown, {
      props: {
        results,
        selectedIndex: 0,
        loading: false,
        hasQuery: true,
        listboxId: "test-lb",
      },
    });

    const listbox = wrapper.find('[role="listbox"]');
    expect(listbox.exists()).toBe(true);
    expect(listbox.attributes("id")).toBe("test-lb");

    const options = wrapper.findAll('[role="option"]');
    expect(options).toHaveLength(2);
    expect(options[0]!.attributes("id")).toBe("test-lb-opt-0");
    expect(options[1]!.attributes("id")).toBe("test-lb-opt-1");
    expect(options[0]!.attributes("aria-selected")).toBe("true");
    expect(options[1]!.attributes("aria-selected")).toBe("false");
  });

  it("omits ids when no listboxId is provided", async () => {
    const wrapper = await mountSuspended(SearchDropdown, {
      props: {
        results: [makeResult("requests")],
        selectedIndex: -1,
        loading: false,
        hasQuery: true,
      },
    });

    const listbox = wrapper.find('[role="listbox"]');
    expect(listbox.attributes("id")).toBeUndefined();
    const option = wrapper.find('[role="option"]');
    expect(option.attributes("id")).toBeUndefined();
  });

  // Intent (PYPX-57, audit P14 web-error-states-misreported): a failed search is not "no results".
  it("says search is unavailable, not 'No packages found', when the search failed, and offers retry", async () => {
    const wrapper = await mountSuspended(SearchDropdown, {
      props: { results: [], selectedIndex: -1, loading: false, hasQuery: true, error: true },
    });

    expect(wrapper.text()).toContain("Search is unavailable");
    expect(wrapper.text()).not.toContain("No packages found");

    await wrapper.find("button").trigger("click");
    expect(wrapper.emitted("retry")).toHaveLength(1);
  });

  it("still says 'No packages found' when the search succeeded with no results", async () => {
    const wrapper = await mountSuspended(SearchDropdown, {
      props: { results: [], selectedIndex: -1, loading: false, hasQuery: true, error: false },
    });

    expect(wrapper.text()).toContain("No packages found");
    expect(wrapper.text()).not.toContain("Search is unavailable");
  });

  // Intent (PYPX-57, audit P14): a listbox may hold only options, so the status messages and
  // the key hints sit beside it, where assistive tech reads them.
  describe("status text outside the listbox", () => {
    const base = { selectedIndex: -1, hasQuery: true, listboxId: "lb" };

    it.each([
      ["Searching", { results: [], loading: true, error: false }, "Searching..."],
      ["the error", { results: [], loading: false, error: true }, "Search is unavailable"],
      ["no results", { results: [], loading: false, error: false }, "No packages found"],
      [
        "the key hints",
        { results: [makeResult("requests")], loading: false, error: false },
        "esc close",
      ],
    ])("puts %s outside the listbox", async (_state, props, text) => {
      const wrapper = await mountSuspended(SearchDropdown, { props: { ...base, ...props } });

      expect(wrapper.find('[role="listbox"]').text()).not.toContain(text);
      expect(wrapper.text()).toContain(text);
    });

    it("announces the error and the empty and loading states", async () => {
      const failed = await mountSuspended(SearchDropdown, {
        props: { ...base, results: [], loading: false, error: true },
      });
      expect(failed.find('[role="alert"]').text()).toContain("Search is unavailable");

      const empty = await mountSuspended(SearchDropdown, {
        props: { ...base, results: [], loading: false, error: false },
      });
      expect(empty.find('[role="status"]').text()).toBe("No packages found");

      const loading = await mountSuspended(SearchDropdown, {
        props: { ...base, results: [], loading: true, error: false },
      });
      expect(loading.find('[role="status"]').text()).toBe("Searching...");
    });
  });
});
