import { describe, it, expect, vi, afterEach } from "vitest";
import { mockNuxtImport } from "@nuxt/test-utils/runtime";

// The headers of the page request being rendered. The browser has none, so the
// real composable returns an empty object there; tests set what the server sees.
const pageRequestHeaders = vi.hoisted(() => ({ current: {} as Record<string, string> }));
mockNuxtImport("useRequestHeaders", () => () => pageRequestHeaders.current);

// Nuxt 4.5's auto-import template resolves `$fetch` to a binding captured
// from `globalThis.$fetch` once, at module load. Stubbing the global after
// `useApi` has already been imported no longer has any effect, so each test
// resets the module registry and re-imports `useApi` after stubbing —
// forcing the capture to happen against that test's mock.
async function importUseApi() {
  vi.resetModules();
  return (await import("../useApi")).useApi;
}

afterEach(() => {
  vi.unstubAllGlobals();
  pageRequestHeaders.current = {};
});

describe("useApi", () => {
  describe("fetchPackage", () => {
    it("calls $fetch with URL ending /packages/requests and returns payload", async () => {
      const mockFetch = vi.fn().mockResolvedValue({ name: "requests" });
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchPackage } = useApi();
      const result = await fetchPackage("requests");

      expect(mockFetch).toHaveBeenCalledOnce();
      const [url] = mockFetch.mock.calls[0] as [string, ...unknown[]];
      expect(url).toMatch(/\/packages\/requests$/);
      expect(result).toEqual({ name: "requests" });
    });
  });

  // Intent (PYPX-57, audit P14 web-data-loading-deviations): ofetch retries a GET once by
  // default, which doubles a slow or rate-limited call. API calls must not retry on their own.
  describe("retries", () => {
    it("asks $fetch not to retry, with or without query params", async () => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchPackage, searchPackages } = useApi();
      await fetchPackage("requests");
      await searchPackages("http", 5);

      for (const [, opts] of mockFetch.mock.calls as Array<[string, { retry?: number }]>) {
        expect(opts.retry).toBe(0);
      }
    });
  });

  describe("fetchDocs", () => {
    it("passes a caller's timeout through to $fetch, and none by default", async () => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchDocs } = useApi();
      await fetchDocs("httpx", { timeout: 2000 });
      await fetchDocs("httpx");

      const calls = mockFetch.mock.calls as Array<[string, { timeout?: number }]>;
      expect(calls[0]![1].timeout).toBe(2000);
      expect(calls[1]![1].timeout).toBeUndefined();
    });
  });

  describe("searchPackages", () => {
    it("passes q and limit params", async () => {
      const mockFetch = vi.fn().mockResolvedValue([]);
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { searchPackages } = useApi();
      await searchPackages("http", 5);

      expect(mockFetch).toHaveBeenCalledOnce();
      const [url, opts] = mockFetch.mock.calls[0] as [string, { params: Record<string, unknown> }];
      expect(url).toMatch(/\/search$/);
      expect(opts.params).toEqual({ q: "http", limit: 5 });
    });
  });

  describe("fetchStats", () => {
    it("omits params when no period given", async () => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchStats } = useApi();
      await fetchStats("requests");

      const [, opts] = mockFetch.mock.calls[0] as [string, { params: unknown }];
      expect(opts.params).toBeUndefined();
    });

    it("passes period param when provided", async () => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchStats } = useApi();
      await fetchStats("requests", "4w");

      const [, opts] = mockFetch.mock.calls[0] as [string, { params: Record<string, unknown> }];
      expect(opts.params).toEqual({ period: "4w" });
    });
  });

  describe("error propagation", () => {
    it("rejects when $fetch rejects (useApi does NOT swallow errors)", async () => {
      const mockFetch = vi.fn().mockRejectedValue(new Error("network error"));
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchPackage } = useApi();
      await expect(fetchPackage("requests")).rejects.toThrow("network error");
    });
  });

  describe("baseURL selection", () => {
    it("uses public.apiBase on the client side (import.meta.server is false in test env)", async () => {
      const mockFetch = vi.fn().mockResolvedValue({ name: "requests" });
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchPackage } = useApi();
      await fetchPackage("requests");

      const [url] = mockFetch.mock.calls[0] as [string, ...unknown[]];
      // In the nuxt test environment, import.meta.server is false so it should
      // use config.public.apiBase ("/api"), not the server-only apiBase.
      expect(url).toMatch(/^\/api\//);
    });
  });

  // Source: server-side renders reach the API from one container address, so
  // the visitor's address must travel with each call or one crawler starves
  // every page render.
  describe("visitor address forwarding", () => {
    it("names the visitor on every API call it makes while rendering a page", async () => {
      pageRequestHeaders.current = { "x-real-ip": "198.51.100.7" };
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      const { fetchPackage, fetchStats } = useApi();
      await fetchPackage("requests");
      await fetchStats("requests", "4w");

      for (const [, opts] of mockFetch.mock.calls as [string, { headers?: unknown }][]) {
        expect(opts.headers).toEqual({ "x-pypx-visitor-ip": "198.51.100.7" });
      }
      const [, statsOpts] = mockFetch.mock.calls[1] as [string, { params: unknown }];
      expect(statsOpts.params).toEqual({ period: "4w" });
    });

    it("sends no visitor header when the page request names none", async () => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);

      const useApi = await importUseApi();
      await useApi().fetchPackage("requests");

      const [, opts] = mockFetch.mock.calls[0] as [string, { headers?: unknown }];
      expect(opts.headers).toBeUndefined();
    });
  });

  // Source: PYPX-49 — /packages/..%2Fhealth made the server fetch other API
  // routes, because the decoded route param was concatenated into the path.
  describe("package name in the path", () => {
    const byName = [
      "fetchPackage",
      "fetchVersions",
      "fetchDependencies",
      "fetchStats",
      "fetchChangelog",
      "fetchSecurity",
      "fetchExtras",
      "fetchDocs",
      "fetchDocsStatus",
    ] as const;
    const hostile = ["../health", "..", "a/b", "requests?x=1", "requests#x", "a%2Fb", "", "a b"];

    it.each(byName)("%s sends no request for a name that could reach another route", async (fn) => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);
      const api = (await importUseApi())();

      for (const name of hostile) {
        await expect(api[fn](name)).rejects.toMatchObject({ statusCode: 404 });
      }
      expect(mockFetch).not.toHaveBeenCalled();
    });

    it("diff sends no request for an invalid name either", async () => {
      const mockFetch = vi.fn().mockResolvedValue({});
      vi.stubGlobal("$fetch", mockFetch);
      const { fetchDiff } = (await importUseApi())();

      await expect(fetchDiff("../health", "1.0", "2.0")).rejects.toMatchObject({ statusCode: 404 });
      expect(mockFetch).not.toHaveBeenCalled();
    });

    it.each(["requests", "zope.interface", "Typing_Extensions", "a", "types-PyYAML"])(
      "keeps the valid name %s as one path segment",
      async (name) => {
        const mockFetch = vi.fn().mockResolvedValue({});
        vi.stubGlobal("$fetch", mockFetch);
        const { fetchVersions } = (await importUseApi())();

        await fetchVersions(name);

        expect(mockFetch.mock.calls[0]![0]).toBe(
          `/api/packages/${encodeURIComponent(name)}/versions`,
        );
      },
    );
  });
});
