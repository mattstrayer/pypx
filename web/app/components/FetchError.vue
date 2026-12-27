<script setup lang="ts">
// A failed request is not an empty result: say it failed and let the visitor try again.
defineProps<{
  message: string;
}>();

defineEmits<{
  retry: [];
}>();
</script>

<template>
  <div
    role="alert"
    class="flex flex-col items-center gap-3 rounded-[14px] border border-subtle bg-surface px-6 py-10 text-center text-sm text-muted"
  >
    <p>{{ message }}</p>
    <button
      type="button"
      class="cursor-pointer rounded-lg border border-[var(--color-brand-border)] bg-[var(--color-brand-muted)] px-3 py-1.5 text-xs font-medium text-[var(--color-brand)] transition-colors hover:bg-[rgba(74,222,128,0.16)]"
      @click="$emit('retry')"
    >
      Retry
    </button>
  </div>
</template>
