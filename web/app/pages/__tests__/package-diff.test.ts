// Intent (PYPX-57, audit P14): the diff page's two version pickers have accessible names.
import { describe, it, expect, vi } from "vitest";
import { mountSuspended, mockNuxtImport } from "@nuxt/test-utils/runtime";
import { clearNuxtData, useNuxtApp } from "#app";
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

// Intent (bug: pypx.app/packages/requests/diff logged "Hydration completed but contains
// mismatches"): the browser's first render of the diff page is the view the server sent. The
// server renders the client-only diff fetch as idle: the prompt for a link without versions,
// the skeleton for a shared link. The browser hydrates with that fetch already pending.
describe("diff page hydration", () => {
  it.each([
    { link: "/packages/django/diff", serverView: "prompt" },
    { link: "/packages/django/diff?from=5.0&to=5.1", serverView: "skeleton" },
  ])("first renders the $serverView the server sent for $link", async ({ link, serverView }) => {
    // beforeUpdate runs before Vue patches the DOM, so the first one sees the first render.
    // Mounted hooks would not: inside Suspense they run a tick later, after the fetch settles.
    let firstRender: string | undefined;
    const captureFirstRender = {
      beforeUpdate(this: { $el: unknown }) {
        const el = this.$el;
        if (firstRender === undefined && el instanceof Element && el.querySelector("select"))
          firstRender = el.outerHTML;
      },
    };

    // As when the browser hydrates server-rendered HTML: no client-only fetch has a result in
    // the payload yet, and Nuxt starts a server: false fetch just before the page's first
    // render instead of during setup.
    clearNuxtData();
    const nuxtApp = useNuxtApp();
    const wasHydrating = nuxtApp.isHydrating;
    const wasServerRendered = nuxtApp.payload.serverRendered;
    nuxtApp.isHydrating = true;
    nuxtApp.payload.serverRendered = true;
    let wrapper: Awaited<ReturnType<typeof mountSuspended>> | undefined;
    try {
      wrapper = await mountSuspended(DiffPage, {
        route: link,
        global: { mixins: [captureFirstRender] },
      });
    } finally {
      nuxtApp.isHydrating = wasHydrating;
      nuxtApp.payload.serverRendered = wasServerRendered;
    }

    const first = new DOMParser().parseFromString(firstRender ?? wrapper.html(), "text/html");
    const view = first.body.textContent?.includes("Select two versions above and press Diff.")
      ? "prompt"
      : first.querySelector(".animate-pulse")
        ? "skeleton"
        : "neither";
    expect(view).toBe(serverView);
    wrapper.unmount();
  });
});
