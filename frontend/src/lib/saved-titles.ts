import { useSyncExternalStore } from "react";

/**
 * Title IDs kept in localStorage under one key, so saving works before
 * sign-in and costs no request. Other tabs see changes through the storage
 * event.
 */
export function createLocalIdList(key: string, cap: number) {
  const EMPTY: readonly string[] = [];
  const listeners = new Set<() => void>();
  let snapshot: readonly string[] | null = null;

  function read(): readonly string[] {
    if (snapshot) return snapshot;
    try {
      const parsed: unknown = JSON.parse(localStorage.getItem(key) ?? "[]");
      snapshot = Array.isArray(parsed)
        ? parsed.filter((id): id is string => typeof id === "string").slice(0, cap)
        : EMPTY;
    } catch {
      snapshot = EMPTY;
    }
    return snapshot;
  }

  function write(ids: readonly string[]): void {
    snapshot = ids.slice(0, cap);
    try {
      localStorage.setItem(key, JSON.stringify(snapshot));
    } catch {
      // Private mode or a full quota: the list still works for this page view.
    }
    for (const listener of listeners) listener();
  }

  function subscribe(listener: () => void): () => void {
    listeners.add(listener);
    // A null key means another tab cleared storage.
    const onStorage = (event: StorageEvent) => {
      if (event.key !== key && event.key !== null) return;
      snapshot = null;
      listener();
    };
    window.addEventListener("storage", onStorage);
    return () => {
      listeners.delete(listener);
      window.removeEventListener("storage", onStorage);
      // Nothing hears other tabs now, so read storage again on the next mount.
      if (listeners.size === 0) snapshot = null;
    };
  }

  return {
    use: (): readonly string[] => useSyncExternalStore(subscribe, read, () => EMPTY),
    toggle(id: string): void {
      const ids = read();
      write(ids.includes(id) ? ids.filter((saved) => saved !== id) : [id, ...ids]);
    },
    set: write,
  };
}

export const savedTitles = createLocalIdList("cinematch:saved", 200);
