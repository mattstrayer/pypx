<script setup lang="ts">
import type { Dependency, DependencyTree } from "~/types/api";

const props = defineProps<{
  name: string;
  dependencies: DependencyTree;
}>();

const activeExtra = ref<string | null>(null);

// Counts projects, not rows: a project listed once per marker counts once.
const requiredCount = computed(() => requiredProjectCount(props.dependencies.required));

const extraNames = computed(() => Object.keys(props.dependencies.extras));

// A project can be listed more than once, one entry per marker (pandas lists
// numpy for Python below 3.14 and for 3.14 and later).
function depKey(dep: Dependency) {
  return `${dep.name}|${dep.constraint}|${dep.marker ?? ""}`;
}

function toggleExtra(extra: string) {
  activeExtra.value = activeExtra.value === extra ? null : extra;
}
</script>

<template>
  <div class="space-y-6">
    <!-- Required dependencies -->
    <div>
      <h2 class="mb-3 text-xs font-medium uppercase tracking-wider text-muted">
        Required ({{ requiredCount }})
      </h2>
      <div v-if="dependencies.required.length" class="space-y-1.5">
        <DependencyRow v-for="dep in dependencies.required" :key="depKey(dep)" :dep="dep" />
      </div>
      <p v-else class="text-sm text-muted">No required dependencies.</p>
    </div>

    <!-- Extras -->
    <div v-if="extraNames.length">
      <h2 class="mb-3 text-xs font-medium uppercase tracking-wider text-muted">Extras</h2>
      <div class="mb-3 flex flex-wrap gap-2">
        <button
          v-for="extra in extraNames"
          :key="extra"
          class="cursor-pointer rounded px-3 py-1 font-mono text-xs transition-colors"
          :class="
            activeExtra === extra
              ? 'bg-[var(--color-brand-border)] text-[var(--color-brand)]'
              : 'bg-raised text-muted hover:text-zinc-800 dark:hover:text-zinc-200'
          "
          @click="toggleExtra(extra)"
        >
          {{ extra }}
        </button>
      </div>
      <div v-if="activeExtra" class="space-y-1.5">
        <DependencyRow
          v-for="dep in dependencies.extras[activeExtra]"
          :key="depKey(dep)"
          :dep="dep"
        />
      </div>
    </div>
  </div>
</template>
