<script setup lang="ts">
import type { SearchResult } from "~/types/api";

defineProps<{
  results: SearchResult[];
  selectedIndex: number;
  loading: boolean;
  hasQuery: boolean;
  error?: boolean;
  listboxId?: string;
}>();

const emit = defineEmits<{
  select: [result: SearchResult];
  hover: [index: number];
  retry: [];
}>();
</script>

<template>
  <div
    v-if="hasQuery"
    class="overflow-hidden rounded-lg border border-subtle bg-surface/95 shadow-xl backdrop-blur"
  >
    <!-- A listbox holds only options, so every status message sits outside it. -->
    <div :id="listboxId" role="listbox" aria-label="Search results">
      <button
        v-for="(result, index) in results"
        :id="listboxId ? `${listboxId}-opt-${index}` : undefined"
        :key="result.name"
        role="option"
        :aria-selected="index === selectedIndex"
        class="cursor-pointer flex w-full items-center gap-2 px-3 py-2 text-left transition-colors"
        :class="index === selectedIndex ? 'bg-raised' : 'hover:bg-raised/50'"
        @click="emit('select', result)"
        @mousemove="emit('hover', index)"
      >
        <span
          class="shrink-0 text-sm font-medium"
          :class="index === selectedIndex ? 'text-primary' : 'text-zinc-800 dark:text-zinc-200'"
        >
          {{ result.name }}
        </span>
        <span v-if="result.summary" class="truncate text-sm text-muted">
          {{ result.summary }}
        </span>
      </button>
    </div>

    <!-- Loading -->
    <div
      v-if="loading && results.length === 0"
      role="status"
      class="px-3 py-4 text-center text-sm text-muted"
    >
      Searching...
    </div>

    <!-- Footer -->
    <div
      v-else-if="results.length > 0"
      class="flex items-center justify-between border-t border-subtle px-3 py-1.5 text-xs text-zinc-400 dark:text-zinc-600"
    >
      <span>↑↓ navigate · ↵ select · esc close</span>
      <span>{{ results.length }} results</span>
    </div>

    <!-- The request failed: not the same as no results -->
    <div v-else-if="error" role="alert" class="px-3 py-4 text-center text-sm text-muted">
      <p>Search is unavailable.</p>
      <button
        type="button"
        class="mt-2 cursor-pointer text-xs font-medium text-[var(--color-brand)] hover:underline"
        @click="emit('retry')"
      >
        Retry
      </button>
    </div>

    <!-- No results -->
    <div v-else role="status" class="px-3 py-4 text-center text-sm text-muted">
      No packages found
    </div>
  </div>
</template>
