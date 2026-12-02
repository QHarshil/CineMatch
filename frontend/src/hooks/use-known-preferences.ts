"use client";

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type { PreferenceEvent } from "@/lib/assistant-stream";
import { ApiError, forgetPreferences, keepPreference, RateLimitError } from "@/lib/api";
import { loadSupabaseBrowserClient } from "@/lib/supabase-loader";
import { readKnownPreferences, withLiveEvents, type KnownPreference } from "@/lib/preferences";

/** The message for a keep refused at the cap of 30 saved preferences. */
export const SAVED_FULL_NOTICE = "You can save up to 30 preferences. Delete one to keep this.";

interface PreferenceRead {
  userId: string;
  conversationId: string;
  preferences: KnownPreference[];
  /** How many stream events the chat had when the read started. */
  seen: number;
}

export interface KnownPreferencesState {
  /** Null until the first read lands, and after a failed read. */
  preferences: KnownPreference[] | null;
  /** The preference a delete or keep is in flight for. */
  pendingId: string | null;
  notice: string | null;
  forget: (id: string) => Promise<void>;
  keep: (id: string) => Promise<void>;
}

function failureNotice(err: unknown, fallback: string): string {
  return err instanceof RateLimitError ? "Slow down a moment, then try again." : fallback;
}

/**
 * The preferences the assistant knows for this person and chat. Reads go to
 * Supabase under RLS; events from the running chat apply on top, so the list
 * updates while a run streams. Deletes and keeps go through the Go API.
 */
export function useKnownPreferences({
  userId,
  token,
  conversationId,
  events,
}: {
  userId?: string;
  token?: string;
  conversationId: string;
  /** Every preference event this chat has streamed, oldest first. */
  events: PreferenceEvent[];
}): KnownPreferencesState {
  const [read, setRead] = useState<PreferenceRead | null>(null);
  // Row IDs never come back once deleted, so this set only grows.
  const [removed, setRemoved] = useState<ReadonlySet<string>>(() => new Set());
  const [pendingId, setPendingId] = useState<string | null>(null);
  const [notice, setNotice] = useState<string | null>(null);
  const eventCount = useRef(0);
  const latestRead = useRef(0);

  // Declared before the read effect, so a read started in the same commit
  // sees this chat's count.
  useEffect(() => {
    eventCount.current = events.length;
  }, [events.length]);

  const refresh = useCallback(async () => {
    if (!userId) return;
    const request = ++latestRead.current;
    const seen = eventCount.current;
    let preferences: KnownPreference[] | null = null;
    try {
      preferences = await readKnownPreferences(await loadSupabaseBrowserClient(), conversationId);
    } catch {
      // Before migration 0017 is applied, or offline, the panel stays hidden.
    }
    if (request !== latestRead.current) return;
    setRead(preferences && { userId, conversationId, preferences, seen });
  }, [userId, conversationId]);

  useEffect(() => {
    void refresh();
  }, [refresh]);

  const preferences = useMemo(() => {
    if (!read || !userId || read.userId !== userId) return null;
    // A new chat keeps showing saved preferences until its own read lands.
    const current = read.conversationId === conversationId;
    const base = current ? read.preferences : read.preferences.filter((p) => p.scope === "saved");
    return withLiveEvents(base, events.slice(current ? read.seen : 0), removed);
  }, [read, userId, conversationId, events, removed]);

  const drop = useCallback((id: string) => setRemoved((ids) => new Set(ids).add(id)), []);

  const forget = useCallback(
    async (id: string) => {
      if (!token) return;
      setPendingId(id);
      setNotice(null);
      try {
        await forgetPreferences(token, { id });
        drop(id);
      } catch (err) {
        if (err instanceof ApiError && err.status === 404) drop(id);
        else setNotice(failureNotice(err, "Could not delete that. Try again."));
      } finally {
        setPendingId(null);
      }
    },
    [token, drop],
  );

  const keep = useCallback(
    async (id: string) => {
      if (!token) return;
      setPendingId(id);
      setNotice(null);
      try {
        await keepPreference(token, id);
        // Keeping moves the row: the chat row is deleted and a saved row written.
        drop(id);
        await refresh();
      } catch (err) {
        if (err instanceof ApiError && err.status === 409) {
          setNotice(SAVED_FULL_NOTICE);
        } else if (err instanceof ApiError && err.status === 404) {
          setNotice("That chat preference has expired.");
          drop(id);
        } else {
          setNotice(failureNotice(err, "Could not keep that. Try again."));
        }
      } finally {
        setPendingId(null);
      }
    },
    [token, drop, refresh],
  );

  return { preferences, pendingId, notice, forget, keep };
}
