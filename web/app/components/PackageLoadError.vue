<script setup lang="ts">
import { computed } from "vue";
import type { ProjectStatus } from "~/types/api";

const props = defineProps<{
  status: number;
  name: string;
  projectStatus?: ProjectStatus | null;
}>();

// PyPI's package JSON answers 404 for a quarantined project, but its Simple
// index still lists the name with that status, so the 404 can be explained.
const quarantined = computed(
  () =>
    props.status === 404 && describeProjectStatus(props.projectStatus)?.status === "quarantined",
);
</script>

<template>
  <div class="py-24 text-center">
    <template v-if="quarantined">
      <p class="text-lg font-medium text-zinc-700 dark:text-zinc-300">Package quarantined</p>
      <p class="mt-1 text-sm text-muted" data-testid="quarantined-notice">
        PyPI has quarantined "{{ name }}" because it may be harmful, and no longer offers its files
        for install. pypx has no package data to show for it.
      </p>
      <p
        v-if="projectStatus?.reason"
        class="mx-auto mt-2 max-w-prose whitespace-pre-wrap break-words text-sm text-muted"
      >
        {{ projectStatus.reason }}
      </p>
    </template>
    <template v-else-if="status === 404">
      <p class="text-lg font-medium text-zinc-700 dark:text-zinc-300">Package not found</p>
      <p class="mt-1 text-sm text-muted">No package named "{{ name }}" could be found.</p>
    </template>
    <template v-else>
      <p class="text-lg font-medium text-zinc-700 dark:text-zinc-300">Package unavailable</p>
      <p class="mt-1 text-sm text-muted">
        We could not load "{{ name }}" right now. Please try again soon.
      </p>
    </template>
  </div>
</template>
