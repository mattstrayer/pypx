<script setup lang="ts">
const route = useRoute();
const router = useRouter();
const name = computed(() => route.params.name as string);
// Nested pages (docs, diff, a version) add a matched record under this page.
// route.path is no use here: it keeps a trailing slash and percent-encoding.
const isChildRoute = computed(() => route.matched.length > 1);

const api = useApi();
const {
  data: pkg,
  status,
  error,
} = await useAsyncData(
  () => `package-${name.value}`,
  () => api.fetchPackage(name.value),
  { watch: [name] },
);

// Runs for child routes too, because they render inside this page.
const pageStatus = computed(() => pageStatusForApiError(error.value));
usePageStatus(pageStatus);

// Non-blocking parallel fetches (client-side, don't block SSR). Child routes render inside
// this page but never show these results, so they skip them. A path change remounts the
// page (app.vue keys NuxtPage by path), which is when a child route's choice is re-read.
const overviewFetch = { immediate: !isChildRoute.value };

const { data: security } = useAsyncData(
  () => `security-${name.value}`,
  () => api.fetchSecurity(name.value, pkg.value?.version),
  { server: false, default: () => null, watch: [name, () => pkg.value?.version], ...overviewFetch },
);

const { data: extras } = useAsyncData(
  () => `extras-${name.value}`,
  () => api.fetchExtras(name.value),
  { server: false, default: () => null, watch: [name], ...overviewFetch },
);

// Docs: non-blocking fetch to determine if the Docs tab should be shown.
const { data: docsData } = useAsyncData(
  () => `docs-status-${name.value}`,
  () => api.fetchDocsStatus(name.value).catch(() => null),
  { server: false, default: () => null, watch: [name], ...overviewFetch },
);

const repoInfo = computed(() => extras.value?.repo_info ?? null);
const pkgOrNull = computed(() => pkg.value ?? null);

const maintenanceStatus = useMaintenanceStatus(pkgOrNull, repoInfo);

const inPageTabs = [
  { key: "overview", label: "Overview", shortcut: "1" },
  { key: "dependencies", label: "Dependencies", shortcut: "2" },
  { key: "versions", label: "Versions", shortcut: "3" },
  { key: "stats", label: "Stats", shortcut: "4" },
];

// The selected tab lives in ?tab= so a link opens it and Back restores it. Overview is the
// default and leaves the URL clean; an unknown value falls back to it.
const activeTab = computed(() => {
  const tab = route.query.tab;
  return inPageTabs.find((t) => t.key === tab)?.key ?? "overview";
});

const tabPanelId = "package-tabpanel";
const tabId = (key: string) => `package-tab-${key}`;

function selectTab(key: string) {
  if (key === activeTab.value) return;
  const { tab: _previous, ...rest } = route.query;
  router.push({ query: key === "overview" ? rest : { ...rest, tab: key } });
}

// Arrow keys move between the tabs and select as they go. Only the selected tab is in
// the tab order, so Tab leaves the strip for the panel.
function onTabKeydown(e: KeyboardEvent, index: number) {
  const last = inPageTabs.length - 1;
  const target =
    e.key === "ArrowRight"
      ? (index + 1) % inPageTabs.length
      : e.key === "ArrowLeft"
        ? (index + last) % inPageTabs.length
        : e.key === "Home"
          ? 0
          : e.key === "End"
            ? last
            : null;
  if (target === null) return;
  e.preventDefault();
  const next = inPageTabs[target]!;
  selectTab(next.key);
  document.getElementById(tabId(next.key))?.focus();
}

const { register, unregister } = useKeyboardShortcuts();

onMounted(() => {
  for (const tab of inPageTabs) {
    register(tab.shortcut, () => selectTab(tab.key));
  }
  register("/", () => {
    document.querySelector<HTMLInputElement>('header input[type="text"]')?.focus();
  });
});

onUnmounted(() => {
  for (const tab of inPageTabs) {
    unregister(tab.shortcut);
  }
  unregister("/");
});

useSeoMeta({
  title: () => {
    if (pkg.value) return pkg.value.name;
    if (pageStatus.value === 404) return "Package not found";
    return pageStatus.value ? "Package unavailable" : "Loading";
  },
  description: () => pkg.value?.summary || "",
  ogTitle: () => (pkg.value ? `${pkg.value.name} ${pkg.value.version}` : "pypx"),
  ogDescription: () => pkg.value?.summary || "",
});

useHead({
  link: () =>
    pkg.value
      ? [
          {
            key: "agent-text-alternate",
            rel: "alternate",
            type: "text/plain",
            href: `https://pypx.app/api/packages/${name.value}.txt`,
            title: "Plain-text package data for agents",
          },
        ]
      : [],
});

if (pkg.value) {
  defineOgImage(
    "PackageCard",
    {
      name: () => pkg.value?.name ?? "",
      version: () => pkg.value?.version ?? "",
      summary: () => pkg.value?.summary ?? undefined,
      license: () => pkg.value?.license ?? undefined,
    },
    { width: 1200, height: 630 },
  );
}

useSchemaOrg(
  computed(() =>
    pkg.value
      ? [
          {
            "@type": "SoftwareApplication" as const,
            name: pkg.value.name,
            description: pkg.value.summary || undefined,
            softwareVersion: pkg.value.version,
            applicationCategory: "DeveloperApplication",
            license: pkg.value.license || undefined,
          },
        ]
      : [],
  ),
);
</script>

<template>
  <!-- Child routes (e.g. /docs) are self-contained — pass straight through -->
  <NuxtPage v-if="isChildRoute" />

  <div v-else>
    <!-- Loading skeleton -->
    <div v-if="status === 'pending'">
      <!-- Package header skeleton -->
      <div class="mb-6">
        <div class="flex items-baseline gap-3">
          <div class="h-8 w-40 animate-pulse rounded bg-raised" />
          <div class="h-5 w-16 animate-pulse rounded bg-raised" />
        </div>
        <div class="mt-2 h-4 w-80 animate-pulse rounded bg-raised" />
        <div class="mt-3 flex gap-2">
          <div class="h-5 w-14 animate-pulse rounded bg-raised" />
          <div class="h-5 w-20 animate-pulse rounded bg-raised" />
          <div class="h-5 w-16 animate-pulse rounded bg-raised" />
        </div>
      </div>
      <!-- Tab strip skeleton -->
      <div class="mb-6 flex gap-1 border-b border-subtle pb-0">
        <div v-for="i in 4" :key="i" class="h-9 w-24 animate-pulse rounded-t bg-raised" />
      </div>
      <!-- Two-column content skeleton -->
      <div class="grid gap-6 lg:grid-cols-[1fr_300px]">
        <div class="space-y-4">
          <div class="h-12 w-full animate-pulse rounded-lg bg-raised" />
          <div class="h-64 w-full animate-pulse rounded-lg bg-raised" />
        </div>
        <div class="space-y-4">
          <div class="h-36 w-full animate-pulse rounded-lg bg-raised" />
          <div class="h-24 w-full animate-pulse rounded-lg bg-raised" />
        </div>
      </div>
    </div>

    <!-- Error state -->
    <PackageLoadError
      v-else-if="pageStatus"
      :status="pageStatus"
      :name="name"
      :project-status="extras?.project_status"
    />

    <!-- Loaded state -->
    <div v-else-if="pkg">
      <!-- Header -->
      <div class="mb-6">
        <div class="flex flex-wrap items-baseline gap-3">
          <h1 class="text-3xl font-bold text-primary">{{ pkg.name }}</h1>
          <span class="rounded bg-raised px-2 py-0.5 font-mono text-sm text-muted">
            v{{ pkg.version }}
          </span>
        </div>
        <p v-if="pkg.summary" class="mt-2 text-muted">{{ pkg.summary }}</p>
        <div class="mt-3">
          <PackageBadges
            :pkg="pkg"
            :extras="extras"
            :security="security"
            :maintenance-status="maintenanceStatus"
          />
        </div>
      </div>

      <!-- Tabs -->
      <div class="mb-6 flex gap-1 overflow-x-auto border-b border-subtle pb-0">
        <!-- In-page tabs -->
        <div role="tablist" aria-label="Package sections" class="flex gap-1">
          <button
            v-for="(tab, index) in inPageTabs"
            :id="tabId(tab.key)"
            :key="tab.key"
            type="button"
            role="tab"
            :aria-selected="activeTab === tab.key"
            :aria-controls="tabPanelId"
            :tabindex="activeTab === tab.key ? 0 : -1"
            class="group cursor-pointer whitespace-nowrap rounded-t px-4 py-2 text-sm font-medium transition-colors border-b-2 border-transparent"
            :class="
              activeTab === tab.key
                ? 'bg-raised text-primary border-[var(--color-brand)]'
                : 'text-zinc-700 dark:text-zinc-300 hover:border-[rgba(4,120,87,0.65)] dark:hover:border-[rgba(74,222,128,0.65)]'
            "
            @click="selectTab(tab.key)"
            @keydown="onTabKeydown($event, index)"
          >
            {{ tab.label }}
            <KbdHint :keys="tab.shortcut" />
          </button>
        </div>

        <!-- Docs tab — link to separate route, shown only when available -->
        <NuxtLink
          v-if="docsData?.available"
          :to="`/packages/${pkg.name}/docs`"
          class="cursor-pointer whitespace-nowrap rounded-t px-4 py-2 text-sm font-medium text-zinc-700 dark:text-zinc-300 transition-colors border-b-2 border-transparent hover:border-[rgba(4,120,87,0.65)] dark:hover:border-[rgba(74,222,128,0.65)]"
        >
          Docs
        </NuxtLink>

        <!-- Diff tab — link to version diff page -->
        <NuxtLink
          :to="`/packages/${pkg.name}/diff`"
          class="cursor-pointer whitespace-nowrap rounded-t px-4 py-2 text-sm font-medium text-zinc-700 dark:text-zinc-300 transition-colors border-b-2 border-transparent hover:border-[rgba(4,120,87,0.65)] dark:hover:border-[rgba(74,222,128,0.65)]"
        >
          Diff
        </NuxtLink>
      </div>

      <!-- Tab content -->
      <div :id="tabPanelId" role="tabpanel" :aria-labelledby="tabId(activeTab)" tabindex="0">
        <div v-if="activeTab === 'overview'">
          <PackageOverview :pkg="pkg" :repo-info="repoInfo" />
        </div>
        <div v-else-if="activeTab === 'dependencies'">
          <PackageDependencies :name="pkg.name" :dependencies="pkg.dependencies" />
        </div>
        <div v-else-if="activeTab === 'versions'"><PackageVersions :name="pkg.name" /></div>
        <div v-else-if="activeTab === 'stats'">
          <PackageStats :name="pkg.name" />
        </div>
      </div>
    </div>
  </div>
</template>
