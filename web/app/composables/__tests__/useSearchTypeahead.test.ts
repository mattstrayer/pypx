import { describe, it, expect, vi, beforeEach, afterEach } from "vitest";
import { defineComponent, h } from "vue";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import { flushPromises } from "@vue/test-utils";
import { useSearchTypeahead } from "../useSearchTypeahead";
import type { SearchResult } from "~/types/api";

// ---- Stubs ----

const mockSearchPackages = vi.fn();
mockNuxtImport("useApi", () => () => ({ searchPackages: mockSearchPackages }));

// ---- Helpers ----

function makeResult(name: string, downloads = 1000): SearchResult {
  return { name, summary: "", downloads };
}

/**
 * Mounts a harness that captures the raw composable return value (refs intact).
 * The component `expose`s the composable result so we can access refs via
 * wrapper.vm.$el or wrapper.getCurrentComponent().exposed.
 */
async function mountTypeahead() {
  let composable!: ReturnType<typeof useSearchTypeahead>;

  const Harness = defineComponent({
    setup() {
      composable = useSearchTypeahead();
      return composable;
    },
    render: () => h("div"),
  });

  await mountSuspended(Harness);
  return composable;
}

// ---- Tests ----

describe("useSearchTypeahead", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    mockSearchPackages.mockReset();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("typing a query sets isLoading=true and isOpen=true; after debounce results populate and isLoading=false", async () => {
    const stubResults = [makeResult("requests"), makeResult("httpx")];
    mockSearchPackages.mockResolvedValue(stubResults);

    const c = await mountTypeahead();

    c.query.value = "req";
    await flushPromises();

    expect(c.isLoading.value).toBe(true);
    expect(c.isOpen.value).toBe(true);

    vi.advanceTimersByTime(150);
    await flushPromises();

    expect(c.results.value).toEqual(stubResults);
    expect(c.isLoading.value).toBe(false);
    expect(mockSearchPackages).toHaveBeenCalledWith("req", 5);
  });

  it("clearing the query closes the dropdown and empties results without fetching", async () => {
    const stubResults = [makeResult("requests")];
    mockSearchPackages.mockResolvedValue(stubResults);

    const c = await mountTypeahead();

    // First populate
    c.query.value = "req";
    await flushPromises();
    vi.advanceTimersByTime(150);
    await flushPromises();
    expect(c.results.value).toEqual(stubResults);

    // Then clear
    mockSearchPackages.mockClear();
    c.query.value = "";
    await flushPromises();
    vi.advanceTimersByTime(150);
    await flushPromises();

    expect(c.isOpen.value).toBe(false);
    expect(c.results.value).toEqual([]);
    // searchPackages must NOT be called for empty query
    expect(mockSearchPackages).not.toHaveBeenCalled();
  });

  it("rejection from searchPackages yields results=[], flags the error and does not throw", async () => {
    mockSearchPackages.mockRejectedValue(new Error("network error"));

    const c = await mountTypeahead();

    c.query.value = "err";
    await flushPromises();
    vi.advanceTimersByTime(150);
    await flushPromises();

    expect(c.results.value).toEqual([]);
    expect(c.error.value).toBe(true);
    expect(c.isLoading.value).toBe(false);
  });

  // Intent (PYPX-57, audit P14 web-error-states-misreported): a failed search is not "no results".
  it("retry() searches the current query again and clears the error", async () => {
    const stubResults = [makeResult("requests")];
    mockSearchPackages.mockRejectedValueOnce(new Error("429")).mockResolvedValueOnce(stubResults);

    const c = await mountTypeahead();

    c.query.value = "req";
    await flushPromises();
    vi.advanceTimersByTime(150);
    await flushPromises();
    expect(c.error.value).toBe(true);

    c.retry();
    await flushPromises();
    expect(c.error.value).toBe(false);
    expect(c.isLoading.value).toBe(true);

    vi.advanceTimersByTime(150);
    await flushPromises();
    expect(c.results.value).toEqual(stubResults);
    expect(c.error.value).toBe(false);
    expect(mockSearchPackages).toHaveBeenLastCalledWith("req", 5);
  });

  it("out-of-order responses do not clobber newer results", async () => {
    // Capture the resolve fn for each searchPackages call so we can settle them
    // out of order.
    const resolvers: Array<(v: SearchResult[]) => void> = [];
    mockSearchPackages.mockImplementation(
      () =>
        new Promise<SearchResult[]>((resolve) => {
          resolvers.push(resolve);
        }),
    );

    const c = await mountTypeahead();

    // First query issued (pending).
    c.query.value = "rea";
    await flushPromises();
    vi.advanceTimersByTime(150);
    await flushPromises();

    // Second query issued (pending).
    c.query.value = "react";
    await flushPromises();
    vi.advanceTimersByTime(150);
    await flushPromises();

    expect(resolvers).toHaveLength(2);

    // Resolve the SECOND (newer) call first, then the FIRST (older, stale).
    resolvers[1]!([makeResult("react")]);
    await flushPromises();
    resolvers[0]!([makeResult("rea-stale")]);
    await flushPromises();

    expect(c.results.value).toEqual([makeResult("react")]);
    expect(c.isLoading.value).toBe(false);
  });

  describe("keyboard navigation", () => {
    async function setupWithResults(count: number) {
      const stubResults = Array.from({ length: count }, (_, i) => makeResult(`pkg${i}`));
      mockSearchPackages.mockResolvedValue(stubResults);

      const c = await mountTypeahead();

      c.query.value = "pkg";
      await flushPromises();
      vi.advanceTimersByTime(150);
      await flushPromises();

      return { c, stubResults };
    }

    it("ArrowDown increments selectedIndex within bounds", async () => {
      const { c } = await setupWithResults(3);

      expect(c.selectedIndex.value).toBe(-1);
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      expect(c.selectedIndex.value).toBe(0);
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      expect(c.selectedIndex.value).toBe(1);
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      expect(c.selectedIndex.value).toBe(2);
      // Capped at last index (2 for 3 items)
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      expect(c.selectedIndex.value).toBe(2);
    });

    it("ArrowUp decrements selectedIndex with floor of -1", async () => {
      const { c } = await setupWithResults(3);

      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      expect(c.selectedIndex.value).toBe(1);

      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowUp" }));
      expect(c.selectedIndex.value).toBe(0);
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowUp" }));
      expect(c.selectedIndex.value).toBe(-1);
      // Floor at -1
      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowUp" }));
      expect(c.selectedIndex.value).toBe(-1);
    });

    it("Enter with a selected item calls router.push with the package route", async () => {
      const { c } = await setupWithResults(3);

      const router = useRouter();
      const pushSpy = vi.spyOn(router, "push").mockResolvedValue(undefined);

      c.onKeydown(new KeyboardEvent("keydown", { key: "ArrowDown" }));
      c.onKeydown(new KeyboardEvent("keydown", { key: "Enter" }));

      expect(pushSpy).toHaveBeenCalledWith("/packages/pkg0");
      pushSpy.mockRestore();
    });

    // Source: PYPX-49 — typing a package name and pressing Enter did nothing in
    // the hero, header search and command palette (all share this handler).
    describe("Enter with no item selected", () => {
      async function typeAndSettle(
        c: Awaited<ReturnType<typeof mountTypeahead>>,
        text: string,
        found: SearchResult[],
      ) {
        mockSearchPackages.mockResolvedValue(found);
        c.query.value = text;
        await flushPromises();
        vi.advanceTimersByTime(150);
        await flushPromises();
      }

      function pressEnter(c: Awaited<ReturnType<typeof mountTypeahead>>) {
        const event = new KeyboardEvent("keydown", { key: "Enter", cancelable: true });
        c.onKeydown(event);
        return event;
      }

      it("opens the result whose PEP 503 normalized name equals the query, even when it is not first", async () => {
        const c = await mountTypeahead();
        const pushSpy = vi.spyOn(useRouter(), "push").mockResolvedValue(undefined);
        await typeAndSettle(c, "Typing_Extensions", [
          makeResult("typing-extensions-stubs"),
          makeResult("typing-extensions"),
        ]);

        const event = pressEnter(c);
        await flushPromises();

        expect(event.defaultPrevented).toBe(true);
        expect(pushSpy).toHaveBeenCalledExactlyOnceWith("/packages/typing-extensions");
        pushSpy.mockRestore();
      });

      it("opens the first result when none matches the query exactly", async () => {
        const c = await mountTypeahead();
        const pushSpy = vi.spyOn(useRouter(), "push").mockResolvedValue(undefined);
        await typeAndSettle(c, "reqs", [makeResult("requests"), makeResult("requests-oauthlib")]);

        pressEnter(c);
        await flushPromises();

        expect(pushSpy).toHaveBeenCalledExactlyOnceWith("/packages/requests");
        pushSpy.mockRestore();
      });

      it("waits for the debounce and the in-flight search, then opens the match for the final query", async () => {
        const c = await mountTypeahead();
        const pushSpy = vi.spyOn(useRouter(), "push").mockResolvedValue(undefined);
        let settle!: (v: SearchResult[]) => void;
        mockSearchPackages.mockImplementation(
          () => new Promise<SearchResult[]>((resolve) => (settle = resolve)),
        );

        c.query.value = "httpx";
        await flushPromises();
        // Debounce still pending: no request has been sent yet.
        pressEnter(c);
        await flushPromises();
        expect(pushSpy).not.toHaveBeenCalled();

        vi.advanceTimersByTime(150);
        await flushPromises();
        // Request sent but unanswered.
        expect(mockSearchPackages).toHaveBeenCalledExactlyOnceWith("httpx", 5);
        expect(pushSpy).not.toHaveBeenCalled();

        settle([makeResult("httpx-sse"), makeResult("httpx")]);
        await flushPromises();

        expect(pushSpy).toHaveBeenCalledExactlyOnceWith("/packages/httpx");
        pushSpy.mockRestore();
      });

      it("does nothing for an empty query or when the search finds nothing", async () => {
        const c = await mountTypeahead();
        const pushSpy = vi.spyOn(useRouter(), "push").mockResolvedValue(undefined);

        pressEnter(c);
        await flushPromises();
        expect(mockSearchPackages).not.toHaveBeenCalled();

        await typeAndSettle(c, "zzzzzz", []);
        const event = pressEnter(c);
        await flushPromises();

        expect(event.defaultPrevented).toBe(true);
        expect(pushSpy).not.toHaveBeenCalled();
        pushSpy.mockRestore();
      });

      it("submit() from a form submit opens the same match", async () => {
        const c = await mountTypeahead();
        const pushSpy = vi.spyOn(useRouter(), "push").mockResolvedValue(undefined);
        await typeAndSettle(c, "six", [makeResult("sixer"), makeResult("six")]);

        await c.submit();

        expect(pushSpy).toHaveBeenCalledExactlyOnceWith("/packages/six");
        pushSpy.mockRestore();
      });
    });

    it("Escape closes the dropdown and resets selectedIndex", async () => {
      const { c } = await setupWithResults(2);

      expect(c.isOpen.value).toBe(true);
      c.onKeydown(new KeyboardEvent("keydown", { key: "Escape" }));
      expect(c.isOpen.value).toBe(false);
      expect(c.selectedIndex.value).toBe(-1);
    });
  });
});
