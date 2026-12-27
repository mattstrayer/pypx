import { describe, it, expect, vi, afterEach } from "vitest";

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

      const [[, withTimeout], [, withoutTimeout]] = mockFetch.mock.calls as Array<
        [string, { timeout?: number }]
      >;
      expect(withTimeout.timeout).toBe(2000);
      expect(withoutTimeout.timeout).toBeUndefined();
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
});
