<script setup lang="ts">
import type { Maintainer, ProjectRole, RepoInfo } from "~/types/api";

const props = defineProps<{
  maintainers: Maintainer[] | null;
  pypiRoles?: ProjectRole[] | null;
  repoInfo?: RepoInfo | null;
}>();

// Build display list: prefer GitHub org owner if available, then maintainers.
const displayMaintainers = computed(() => {
  return (props.maintainers ?? []).slice(0, 5); // cap at 5
});

// PyPI accounts that can publish, from the JSON API's ownership field. The
// contacts below come from the package's own metadata and may name other people.
const roles = computed(() =>
  (props.pypiRoles ?? []).filter(
    ({ user, role }) => user && (role === "Owner" || role === "Maintainer"),
  ),
);

const hasContacts = computed(() => displayMaintainers.value.length > 0 || !!props.repoInfo?.owner);
const hasAny = computed(() => roles.value.length > 0 || hasContacts.value);
</script>

<template>
  <div v-if="hasAny">
    <template v-if="roles.length">
      <h2 class="mb-2.5 text-[10px] font-semibold uppercase tracking-[0.08em] text-muted">
        PyPI roles
      </h2>
      <ul class="space-y-1" :class="{ 'mb-4': hasContacts }">
        <li
          v-for="{ user, role } in roles"
          :key="user"
          class="flex flex-wrap items-baseline gap-x-2 text-sm"
        >
          <a
            :href="`https://pypi.org/user/${encodeURIComponent(user)}/`"
            target="_blank"
            rel="noopener noreferrer"
            class="min-w-0 break-words text-zinc-700 transition-colors hover:text-primary dark:text-zinc-300"
            >{{ user }}</a
          >
          <span class="text-xs text-muted">{{ role }}</span>
        </li>
      </ul>
    </template>

    <h2
      v-if="hasContacts"
      class="mb-2.5 text-[10px] font-semibold uppercase tracking-[0.08em] text-muted"
    >
      {{ roles.length ? "Package contacts" : "Maintainers" }}
    </h2>

    <!-- GitHub org/owner badge -->
    <div v-if="repoInfo?.owner" class="mb-2">
      <a
        :href="repoInfo.owner.url"
        target="_blank"
        rel="noopener noreferrer"
        class="inline-flex items-center gap-2 text-sm text-zinc-700 transition-colors hover:text-primary dark:text-zinc-300"
      >
        <img
          :src="repoInfo.owner.avatar_url"
          :alt="repoInfo.owner.login"
          class="h-5 w-5 rounded-full"
        />
        <span class="font-medium">
          {{ repoInfo.owner.display_name || repoInfo.owner.login }}
        </span>
        <span
          v-if="repoInfo.owner.is_org"
          class="rounded bg-raised px-1.5 py-0.5 text-xs text-muted ring-1 ring-subtle"
        >
          org
        </span>
      </a>
    </div>

    <!-- Individual maintainers -->
    <ul v-if="displayMaintainers.length" class="space-y-1">
      <li v-for="m in displayMaintainers" :key="m.email || m.name" class="text-sm text-muted">
        <span v-if="m.name" class="text-zinc-700 dark:text-zinc-300">{{ m.name }}</span>
        <span v-if="m.name && m.email" class="text-muted"> · </span>
        <a
          v-if="m.email"
          :href="`mailto:${m.email}`"
          class="text-muted transition-colors hover:text-primary"
        >
          {{ m.email }}
        </a>
      </li>
    </ul>
  </div>
</template>
