<script setup lang="ts">
import type { Dependency } from "~/types/api";

defineProps<{ dep: Dependency }>();
</script>

<template>
  <div
    class="flex items-center justify-between gap-4 rounded border border-subtle bg-surface px-4 py-2"
  >
    <NuxtLink
      :to="`/packages/${dep.name}`"
      class="font-mono text-sm text-primary hover:text-[var(--color-brand)]"
    >
      {{ dep.name }}
    </NuxtLink>
    <div class="min-w-0 text-right font-mono text-xs text-muted">
      <span v-if="dep.constraint">{{ dep.constraint }}</span>
      <p v-if="dep.marker" data-testid="dependency-marker" class="break-words text-[11px]">
        if {{ dep.marker }}
      </p>
    </div>
  </div>
</template>
