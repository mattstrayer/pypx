import { useDebounceFn } from "@vueuse/core";
import type { SearchResult } from "~/types/api";

export function useSearchTypeahead() {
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
    performSearch(val);
  });

  function onKeydown(e: KeyboardEvent) {
    if (e.key === "Escape") {
      e.preventDefault();
      close();
      return;
    }
    if (!isOpen.value || results.value.length === 0) {
      if (e.key === "Enter") {
        e.preventDefault();
      }
      return;
    }
    if (e.key === "ArrowDown") {
      e.preventDefault();
      selectedIndex.value = Math.min(selectedIndex.value + 1, results.value.length - 1);
    } else if (e.key === "ArrowUp") {
      e.preventDefault();
      selectedIndex.value = Math.max(selectedIndex.value - 1, -1);
    } else if (e.key === "Enter") {
      e.preventDefault();
      const selected = results.value[selectedIndex.value];
      if (selectedIndex.value >= 0 && selected) {
        navigateToResult(selected);
      }
    }
  }

  function navigateToResult(result: SearchResult) {
    router.push(`/packages/${result.name}`);
    close();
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
    navigateToResult,
    open,
    close,
    reset,
  };
}
