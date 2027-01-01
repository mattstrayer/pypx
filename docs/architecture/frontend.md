# Frontend

The frontend is a Nuxt 4 application using Vue 3, Tailwind 4, and VueUse. It uses server-side rendering (SSR) for fast initial loads, then hydrates in the browser and loads secondary data in parallel.

**Source:** `web/`  
**Framework:** Nuxt 4, Vue 3, Tailwind 4  
**Listen port:** `3000`

## Pages

| Route | File | Description |
|---|---|---|
| `/` | `app/pages/index.vue` | Landing page — trending packages, search typeahead (there is no separate search results page) |
| `/popular` | `app/pages/popular.vue` | Most-downloaded packages |
| `/compare` | `app/pages/compare.vue` | Side-by-side comparison of up to 5 packages |
| `/packages/[name]` | `app/pages/packages/[name].vue` | Main package detail page |
| `/packages/[name]/[version]` | `app/pages/packages/[name]/[version].vue` | Specific version detail |
| `/packages/[name]/docs` | `app/pages/packages/[name]/docs.vue` | API docs tab |
| `/packages/[name]/diff` | `app/pages/packages/[name]/diff.vue` | Diff between two versions (`?from=&to=`) |

## SSR vs. Client-Side Data Split

The most important design decision in the frontend: not all data is fetched server-side.

```mermaid
sequenceDiagram
    participant Browser
    participant Nuxt as Nuxt SSR Server
    participant API as Go API

    Browser->>Nuxt: GET /packages/requests

    Note over Nuxt: Server-side (blocking)
    Nuxt->>API: GET /api/packages/requests
    API-->>Nuxt: Enriched package metadata
    Nuxt-->>Browser: Server-rendered HTML\n(includes package overview, install cmd,\ndeps, versions, platforms, maintainers)

    Note over Browser: Hydration complete
    Note over Browser: Client-side (parallel, non-blocking)

    par
        Browser->>API: GET /api/packages/requests/changelog
        API-->>Browser: Rendered HTML
    and
        Browser->>API: GET /api/packages/requests/security
        API-->>Browser: CVE data
    and
        Browser->>API: GET /api/packages/requests/extras
        API-->>Browser: Type stubs, conda-forge
    end
```

**Why this split?**
- Package metadata is critical for the page to be useful — it must be in the server-rendered HTML for SEO and perceived performance.
- Changelog, security, and extras are supplementary — they load asynchronously without blocking the initial render. If they're slow (GitHub API latency, goopy extraction latency), the rest of the page is already interactive.

In code, this is achieved with Nuxt's `useAsyncData`:

```ts
// Server-side — blocks render
const { data: pkg } = await useAsyncData('pkg', () => fetchPackage(name))

// Client-side only — non-blocking
const { data: changelog } = await useAsyncData('changelog',
  () => fetchChangelog(name),
  { server: false }
)
```

Three pages go beyond that split:

- `/packages/[name]/docs` also asks the API for the documentation on the server, with a two-second budget (`SSR_DOCS_TIMEOUT_MS`), and renders a symbol index from the answer. When the budget runs out the page is served with `noindex` and without the index, because the full documentation only loads in the browser.
- `/packages/[name]/diff` and `/compare` load their data in the browser only, so a slow diff never holds up the HTML.
- Child routes of a package (`/docs`, `/diff`, a version) do not repeat the overview's security, extras and docs-status fetches.

A failed client fetch shows an error with a Retry button instead of an empty state. `useApi` does not retry on its own (`retry: 0`), so each click is one request.

The browser's first render must match the server's HTML, so a page renders the same view whether a `server: false` fetch is idle, as on the server, or already pending, as it is when the browser hydrates. `make test-web-built` loads every page in Chromium from a build with Vue's production mismatch details turned on (`PYPX_TEST_HYDRATION=1`), and fails on any hydration mismatch.

## Composables

**`composables/useApi.ts`**  
Central API wrapper. Handles the server vs. client URL difference:
- Server-side: uses `NUXT_API_BASE` (e.g., `http://api:8080/api`) — direct internal network call
- Client-side: uses `NUXT_PUBLIC_API_BASE` (e.g., `/api`) — browser proxied through Caddy

```ts
const config = useRuntimeConfig()
// On server: config.apiBase = 'http://api:8080/api'
// On client: config.public.apiBase = '/api'
```

Server-side calls also send the visitor's address (the `X-Real-IP` header Caddy sets on the page request) in an `X-Pypx-Visitor-IP` header, so the API applies the visitor's rate limit rather than counting every render against the web container. See [api.md](api.md#rate-limiting).

**`composables/useSearchTypeahead.ts`**  
Manages search input state: debounced API calls (150ms), keyboard navigation (arrow keys, Enter, Escape), dropdown open/close state, and loading indicators.

**`composables/usePackageManager.ts`**  
Tracks the active package manager selection (pip / uv / poetry / pipx) and generates the appropriate install command string.

## Command Palette

`components/CommandPalette.vue` implements the `Cmd+K` search interface. It:
- Listens globally for `Ctrl+K` / `Cmd+K`
- Shows a modal with a search input
- Debounces input and calls `/api/search`
- Supports keyboard navigation through results
- Closes on Escape or outside click

## SEO

`@nuxtjs/seo` is configured in `nuxt.config.ts` with site metadata. It automatically generates:
- `<title>` tags per page (package name + "— pypx")
- Open Graph tags (`og:title`, `og:description`, `og:url`)
- `robots.txt` (allows all)
- Canonical URLs

OG image generation is disabled (`ogImage: { enabled: false }`).

## Content-Security-Policy

The web server sets every page's `Content-Security-Policy` in [`server/plugins/content-security-policy.ts`](../../web/server/plugins/content-security-policy.ts), with a script nonce that is new for every response. `script-src` allows this origin, that nonce and the hosts in `SCRIPT_HOSTS` ([`app/utils/contentSecurityPolicy.ts`](../../web/app/utils/contentSecurityPolicy.ts)), and never `'unsafe-inline'`, so a script that slips through the sanitiser into a README, changelog or docstring does not run.

- The nonce goes only on scripts in the document head and at the end of the body: the import map, the color-mode script, the runtime config and the payload, and scripts added with `useHead`, unless they set `tagPosition: 'bodyOpen'`. Rendered page content, teleports included, never gets it.
- A script from another host needs its host in `SCRIPT_HOSTS`. Cloudflare's Web Analytics beacon and the EthicalAds client and ad requests are allowed by host. Cloudflare copies the nonce onto the beacon tag, but not onto the email decoder it injects into pages with an email address, so the policy cannot use `'strict-dynamic'`.
- A request a script sends to another host with `fetch`, `XMLHttpRequest` or `sendBeacon` needs its host in `CONNECT_HOSTS`. Chrome sends an image pixel set while the reader leaves the page as a keepalive request, so the EthicalAds view-time pixel needs `server.ethicalads.io` there.
- An inline event handler such as `onclick="..."` never runs; use a Vue listener.
- Because the nonce changes on every response, an HTML page must never be stored by a shared cache such as a Cloudflare cache rule: every visitor of the cached page would share one nonce. Caching HTML at the edge needs script hashes in place of the nonce first.

The policy is checked by unit tests (`app/utils/__tests__/contentSecurityPolicy.test.ts`) and by `pnpm run test:e2e`, which fails when a page's `script-src` contains `'unsafe-inline'` or a framework script lacks the nonce.

## TypeScript Types

`app/types/api.ts` contains TypeScript interfaces that mirror the Go API response shapes. When the Go API's response structure changes, this file must be updated in sync to prevent runtime type errors.

## Tailwind 4

Tailwind is loaded via the Vite plugin (`@tailwindcss/vite`) rather than PostCSS, which is Tailwind 4's recommended setup. No `tailwind.config.js` file — configuration lives in `assets/css/main.css` using CSS-native `@theme` and `@layer` directives.

## Build Config

```ts
// nuxt.config.ts key settings
{
  compatibilityDate: '2026-04-09',
  modules: ['@vueuse/nuxt', '@nuxtjs/seo'],
  runtimeConfig: {
    apiBase: 'http://localhost:8080/api',        // server-side (overridden by NUXT_API_BASE)
    public: {
      apiBase: '/api',                        // client-side (overridden by NUXT_PUBLIC_API_BASE)
    }
  },
  site: {
    url: 'https://pypx.app',
    name: 'pypx',
  }
}
```
