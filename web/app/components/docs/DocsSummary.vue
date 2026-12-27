<script setup lang="ts">
import type { DocSummary } from "~/utils/docSymbols";

defineProps<{
  name: string;
  summary: DocSummary;
}>();
</script>

<template>
  <!-- The server renders this for crawlers, agents and the Markdown twin. The browser swaps
       it for the full docs once they load. -->
  <section aria-labelledby="docs-summary-heading" class="py-6">
    <h2 id="docs-summary-heading" class="text-lg font-semibold text-primary">
      {{ name }} API symbols
    </h2>
    <p class="mt-1 text-sm text-muted">
      <template v-if="summary.items.length < summary.total">
        {{ summary.items.length }} of {{ summary.total }} symbols.
      </template>
      <template v-else>{{ summary.total }} symbols.</template>
      The full documentation, with parameters and return types, loads in the browser.
    </p>
    <ul class="mt-4 space-y-2">
      <li v-for="item in summary.items" :key="`${item.kind}:${item.path}`" class="text-sm">
        <code class="font-mono text-primary">{{ item.path }}</code>
        <span class="text-muted"> ({{ item.kind }})</span>
        <code v-if="item.signature" class="mt-0.5 block font-mono text-xs text-muted">{{
          item.signature
        }}</code>
        <span v-if="item.summary" class="block text-muted">{{ item.summary }}</span>
      </li>
    </ul>
  </section>
</template>
