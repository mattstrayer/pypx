<script setup lang="ts">
defineProps<{ reason?: string }>();
</script>

<template>
  <div
    role="alert"
    data-testid="yanked-notice"
    class="rounded-lg border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-800 dark:border-amber-800 dark:bg-amber-950 dark:text-amber-300"
  >
    <p class="font-medium">This release was yanked from PyPI.</p>
    <p v-if="reason" class="mt-1">Reason: {{ reason }}</p>
    <p class="mt-1 text-xs">
      pip and uv skip a yanked release unless you pin this exact version. Prefer a release that is
      not yanked.
    </p>
  </div>
</template>
