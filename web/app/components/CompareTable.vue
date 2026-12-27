<script setup lang="ts">
import type { ComparePackageData } from "~/types/api";

const props = defineProps<{
  packages: ComparePackageData[];
}>();

interface Row {
  label: string;
  values: string[];
}

const rows = computed<Row[]>(() => [
  { label: "Version", values: props.packages.map((p) => p.version || "—") },
  { label: "Summary", values: props.packages.map((p) => p.summary || "—") },
  { label: "License", values: props.packages.map((p) => p.license || "—") },
  { label: "Python min", values: props.packages.map((p) => p.python_min || "—") },
  {
    label: "Install size",
    values: props.packages.map((p) => formatSize(p.install_size)),
  },
  { label: "Module format", values: props.packages.map((p) => p.module_format || "—") },
  {
    label: "Last release",
    values: props.packages.map((p) => p.last_released_date || "—"),
  },
  {
    label: "Releases/12mo",
    values: props.packages.map((p) => (p.releases_last_12mo ? String(p.releases_last_12mo) : "—")),
  },
  {
    label: "Dependencies",
    values: props.packages.map((p) => (p.dep_count ? String(p.dep_count) : "—")),
  },
  {
    label: "Downloads/30d",
    values: props.packages.map((p) => (p.downloads_30d ? formatDownloads(p.downloads_30d) : "—")),
  },
  {
    label: "Advisories affecting version",
    values: props.packages.map((p) =>
      typeof p.vuln_count === "number" ? String(p.vuln_count) : "—",
    ),
  },
  { label: "Typed", values: props.packages.map((p) => p.typed || "—") },
]);
</script>

<template>
  <div class="overflow-x-auto rounded-[14px] border border-subtle bg-surface font-mono text-sm">
    <table class="w-full min-w-[480px] border-collapse">
      <thead>
        <tr class="border-b border-subtle bg-raised/40">
          <th class="py-2.5 pl-4 pr-3 text-left text-[10px] uppercase tracking-[0.1em] text-muted">
            metric
          </th>
          <th
            v-for="pkg in packages"
            :key="pkg.name"
            class="py-2.5 px-4 text-left text-xs font-semibold text-primary"
          >
            <NuxtLink
              :to="`/packages/${pkg.name}`"
              class="text-[var(--color-brand)] hover:underline"
            >
              {{ pkg.name }}
            </NuxtLink>
          </th>
        </tr>
      </thead>
      <tbody class="divide-y divide-subtle">
        <tr
          v-for="row in rows"
          :key="row.label"
          class="transition-colors hover:bg-[var(--color-brand-muted)]"
        >
          <td class="py-2 pl-4 pr-3 text-[11px] uppercase tracking-[0.07em] text-muted">
            {{ row.label }}
          </td>
          <td
            v-for="(val, i) in row.values"
            :key="i"
            class="max-w-[16rem] truncate px-4 py-2 text-xs text-primary"
            :title="val !== '—' ? val : undefined"
          >
            {{ val }}
          </td>
        </tr>
        <!-- Links row -->
        <tr class="transition-colors hover:bg-[var(--color-brand-muted)]">
          <td class="py-2 pl-4 pr-3 text-[11px] uppercase tracking-[0.07em] text-muted">Docs</td>
          <td v-for="pkg in packages" :key="`doc-${pkg.name}`" class="px-4 py-2 text-xs">
            <a
              v-if="pkg.doc_url"
              :href="pkg.doc_url"
              target="_blank"
              rel="noopener noreferrer"
              class="text-[var(--color-brand)] hover:underline"
            >
              link
            </a>
            <span v-else class="text-muted">—</span>
          </td>
        </tr>
        <tr class="transition-colors hover:bg-[var(--color-brand-muted)]">
          <td class="py-2 pl-4 pr-3 text-[11px] uppercase tracking-[0.07em] text-muted">Repo</td>
          <td v-for="pkg in packages" :key="`repo-${pkg.name}`" class="px-4 py-2 text-xs">
            <a
              v-if="pkg.repo_url"
              :href="pkg.repo_url"
              target="_blank"
              rel="noopener noreferrer"
              class="text-[var(--color-brand)] hover:underline"
            >
              link
            </a>
            <span v-else class="text-muted">—</span>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
</template>
