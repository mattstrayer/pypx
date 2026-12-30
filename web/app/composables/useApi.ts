import type {
  PackageData,
  VersionInfo,
  ReleaseFileLinks,
  DependencyTree,
  StatsData,
  SearchResult,
  ChangelogData,
  SecurityData,
  ExtrasData,
  DocsData,
  CompareData,
  DiffData,
} from "~/types/api";

export function useApi() {
  const config = useRuntimeConfig();
  // Server-side: use private apiBase (http://api:8080 inside Docker network).
  // Client-side: use public apiBase (relative /api path proxied by Nuxt dev server or Caddy).
  const baseURL = import.meta.server
    ? (config.apiBase as string) || config.public.apiBase
    : config.public.apiBase;

  // Read while the page's setup is running; the request context is gone after
  // an await. The browser has no incoming request headers, so this is empty there.
  const headers = visitorHeaders(useRequestHeaders(["x-real-ip"]));

  async function request<T>(
    path: string,
    params?: Record<string, unknown>,
    options?: { timeout?: number },
  ): Promise<T> {
    try {
      // ofetch retries a GET once by default. That doubles a slow or rate-limited call, and a
      // retried 60s docs or diff request outlasts the proxy's write timeout.
      return await $fetch<T>(`${baseURL}${path}`, {
        retry: 0,
        ...(params ? { params } : {}),
        ...(headers ? { headers } : {}),
        ...options,
      });
    } catch (err) {
      if (!import.meta.server) throw err;
      // The full error, with its URL, stays in the server log.
      // oxlint-disable-next-line no-console
      console.error(`[api] ${path}:`, err);
      throw toPublicApiError(err);
    }
  }

  // The name comes from a route param that Vue Router has already decoded, so
  // "..%2Fhealth" arrives as "../health" and would address another API route.
  // A name the API would reject can only be a missing package: fail it as a 404
  // here, before any request, and encode the segment for good measure.
  function packagePath(name: string, suffix = ""): string {
    if (!isValidPackageName(name)) {
      throw createError({ statusCode: 404, statusMessage: "Package not found" });
    }
    return `/packages/${encodeURIComponent(name)}${suffix}`;
  }

  async function fetchPackage(name: string): Promise<PackageData> {
    return request(packagePath(name));
  }

  async function fetchVersions(name: string): Promise<VersionInfo[]> {
    return request(packagePath(name, "/versions"));
  }

  async function fetchReleaseFileLinks(name: string, version: string): Promise<ReleaseFileLinks[]> {
    return request(packagePath(name, `/versions/${encodeURIComponent(version)}/files`));
  }

  async function fetchDependencies(name: string): Promise<DependencyTree> {
    return request(packagePath(name, "/dependencies"));
  }

  async function fetchStats(name: string, period?: string): Promise<StatsData> {
    return request(packagePath(name, "/stats"), period ? { period } : undefined);
  }

  async function searchPackages(query: string, limit = 20): Promise<SearchResult[]> {
    return request("/search", { q: query, limit });
  }

  async function fetchChangelog(name: string): Promise<ChangelogData> {
    return request(packagePath(name, "/changelog"));
  }

  async function fetchSecurity(name: string, version?: string): Promise<SecurityData> {
    return request(packagePath(name, "/security"), version ? { version } : undefined);
  }

  async function fetchExtras(name: string): Promise<ExtrasData> {
    return request(packagePath(name, "/extras"));
  }

  async function fetchDocs(name: string, options?: { timeout?: number }): Promise<DocsData> {
    return request(packagePath(name, "/docs"), undefined, options);
  }

  async function fetchDocsStatus(name: string): Promise<{ available: boolean }> {
    return request(packagePath(name, "/docs/status"));
  }

  async function fetchPopular(
    limit = 24,
  ): Promise<Array<{ name: string; summary: string; downloads: number }>> {
    return request("/popular", { limit });
  }

  async function fetchCompare(pkgs: string[]): Promise<CompareData> {
    return request("/compare", { pkgs: pkgs.join(",") });
  }

  async function fetchDiff(name: string, from: string, to: string): Promise<DiffData> {
    return request(packagePath(name, "/diff"), { from, to });
  }

  return {
    fetchPackage,
    fetchVersions,
    fetchReleaseFileLinks,
    fetchDependencies,
    fetchStats,
    searchPackages,
    fetchChangelog,
    fetchSecurity,
    fetchExtras,
    fetchDocs,
    fetchDocsStatus,
    fetchPopular,
    fetchCompare,
    fetchDiff,
  };
}
