import { useDebounceFn } from "@vueuse/core";
import type { SearchResult } from "~/types/api";

export function useSearchTypeahead(options: { onNavigate?: () => void } = {}) {
  const query = ref("");
  const results = ref<SearchResult[]>([]);
  const selectedIndex = ref(-1);
  const isOpen = ref(false);
  const isLoading = ref(false);
  // A failed request is not an empty result list; the dropdown says search is unavailable.
  const error = ref(false);
  const router = useRouter();
  const { searchPackages } = useApi();

  let requestSeq = 0;
  // The newest debounced search, settled once its request has answered. Enter
  // waits on it so it acts on results for the query as typed, not a stale set.
  let latestSearch: Promise<void> = Promise.resolve();

  const performSearch = useDebounceFn(async (q: string) => {
    const seq = ++requestSeq;
    if (!q.trim()) {
      results.value = [];
      error.value = false;
      isLoading.value = false;
      return;
    }
    try {
      const res = await searchPackages(q, 5);
      if (seq !== requestSeq) return; // a newer request replaced this one
      results.value = res;
      error.value = false;
      selectedIndex.value = -1;
    } catch {
      if (seq !== requestSeq) return;
      results.value = [];
      error.value = true;
    } finally {
      if (seq === requestSeq) isLoading.value = false;
    }
  }, 150);

  function retry() {
    if (!query.value.trim()) return;
    error.value = false;
    isLoading.value = true;
    performSearch(query.value);
  }

  watch(query, (val) => {
    if (val.trim()) {
      error.value = false;
      isLoading.value = true;
      isOpen.value = true;
    } else {
      isOpen.value = false;
    }
    latestSearch = performSearch(val) ?? Promise.resolve();
  });

  function onKeydown(e: KeyboardEvent) {
    if (e.key === "Escape") {
      e.preventDefault();
      close();
      return;
    }
    if (e.key === "Enter") {
      // Always claim Enter: letting the form submit as well would navigate twice.
      e.preventDefault();
      const selected = results.value[selectedIndex.value];
      if (isOpen.value && selectedIndex.value >= 0 && selected) {
        navigateToResult(selected);
      } else {
        void submit();
      }
      return;
    }
    if (!isOpen.value || results.value.length === 0) return;
    if (e.key === "ArrowDown") {
      e.preventDefault();
      selectedIndex.value = Math.min(selectedIndex.value + 1, results.value.length - 1);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      selectedIndex.value = Math.max(selectedIndex.value - 1, -1);
    }
  }

  /**
   * Opens the result whose PEP 503 normalized name equals the normalized query,
   * else the first result, once the search for the query as typed has answered.
   */
  async function submit() {
    const wanted = normalizePackageName(query.value.trim());
    if (!wanted) return;

    // Typing more while waiting starts a newer search; follow it to the end.
    let waited: Promise<void>;
    do {
      waited = latestSearch;
      await waited;
    } while (waited !== latestSearch);

    // The query may have been cleared or replaced while waiting.
    if (normalizePackageName(query.value.trim()) !== wanted) return;
    const best =
      results.value.find((r) => normalizePackageName(r.name) === wanted) ?? results.value[0];
    if (best) navigateToResult(best);
  }

  function navigateToResult(result: SearchResult) {
    router.push(`/packages/${result.name}`);
    close();
    options.onNavigate?.();
  }

  function open() {
    isOpen.value = true;
    selectedIndex.value = -1;
  }

  function close() {
    isOpen.value = false;
    selectedIndex.value = -1;
  }

  function reset() {
    requestSeq++;
    query.value = "";
    results.value = [];
    error.value = false;
    selectedIndex.value = -1;
    isOpen.value = false;
    isLoading.value = false;
  }

  return {
    query,
    results,
    selectedIndex,
    isOpen,
    isLoading,
    error,
    retry,
    onKeydown,
    submit,
    navigateToResult,
    open,
    close,
    reset,
  };
}
