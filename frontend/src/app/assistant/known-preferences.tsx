"use client";

import { X } from "lucide-react";
import type { KnownPreferencesState } from "@/hooks/use-known-preferences";
import { preferenceText, type KnownPreference } from "@/lib/preferences";

const QUIET = "font-mono text-[10px] uppercase tracking-wider text-muted-foreground";

function PreferenceChip({
  preference,
  pending,
  onKeep,
  onForget,
}: {
  preference: KnownPreference;
  pending: boolean;
  onKeep?: () => void;
  onForget: () => void;
}) {
  const text = preferenceText(preference);
  const guess = preference.source === "inferred";
  return (
    <li
      className={`inline-flex max-w-full items-center gap-2 border border-border bg-background py-1 pl-2.5 pr-1 transition-opacity ${guess ? "border-dashed" : ""} ${pending ? "opacity-60" : ""}`}
    >
      <span className="min-w-0 break-words font-serif text-sm leading-snug text-foreground">
        {text}
        <span className={`ml-1.5 ${QUIET}`}>{preference.strength}</span>
        {guess && <span className={`ml-1.5 ${QUIET} italic`}>guess</span>}
      </span>
      {onKeep && (
        <button
          type="button"
          onClick={onKeep}
          disabled={pending}
          aria-label={`Keep ${text} for later chats`}
          className="eyebrow shrink-0 px-1 text-[10px] text-primary transition-colors hover:text-foreground"
        >
          Keep
        </button>
      )}
      <button
        type="button"
        onClick={onForget}
        disabled={pending}
        aria-label={`Delete ${text}`}
        className="flex size-6 shrink-0 items-center justify-center text-muted-foreground transition-colors hover:text-destructive"
      >
        <X className="size-3.5" aria-hidden="true" />
      </button>
    </li>
  );
}

function PreferenceGroup({
  title,
  preferences,
  known,
  keepable,
}: {
  title: string;
  preferences: KnownPreference[];
  known: KnownPreferencesState;
  keepable: boolean;
}) {
  if (preferences.length === 0) return null;
  return (
    <div>
      <p className="eyebrow text-muted-foreground">{title}</p>
      <ul aria-label={title} className="mt-2 flex flex-wrap gap-1.5">
        {preferences.map((p) => (
          <PreferenceChip
            key={p.id}
            preference={p}
            pending={known.pendingId === p.id}
            onKeep={keepable ? () => void known.keep(p.id) : undefined}
            onForget={() => void known.forget(p.id)}
          />
        ))}
      </ul>
    </div>
  );
}

function PreferenceGroups({ known, preferences }: { known: KnownPreferencesState; preferences: KnownPreference[] }) {
  const session = preferences.filter((p) => p.scope === "session");
  const saved = preferences.filter((p) => p.scope === "saved");
  return (
    <div className="space-y-4">
      {preferences.length === 0 ? (
        <p className="font-serif text-sm leading-relaxed text-muted-foreground">
          The assistant notes preferences you state, such as “no horror”.
        </p>
      ) : (
        <>
          <PreferenceGroup title="This chat" preferences={session} known={known} keepable />
          <PreferenceGroup title="Saved" preferences={saved} known={known} keepable={false} />
        </>
      )}
      <div role="status">
        {known.notice && <p className="font-mono text-[11px] text-destructive">{known.notice}</p>}
      </div>
    </div>
  );
}

/**
 * What the assistant learned about the person: this chat's preferences,
 * which they can keep for later chats or delete, and saved ones, which they
 * can delete. Renders nothing until preferences are read, or if the read
 * fails. "aside" is the desktop sidebar block; "details" is the collapsed
 * form for narrow screens.
 */
export function KnownPreferences({ known, variant }: { known: KnownPreferencesState; variant: "aside" | "details" }) {
  const { preferences } = known;
  if (!preferences) return null;

  if (variant === "details") {
    return (
      <details className="border-t border-border lg:hidden">
        <summary className="eyebrow cursor-pointer px-6 py-4 text-primary">
          What I know
          {preferences.length > 0 && <span className="ml-2 text-muted-foreground">{preferences.length}</span>}
        </summary>
        <div className="px-6 pb-5">
          <PreferenceGroups known={known} preferences={preferences} />
        </div>
      </details>
    );
  }

  return (
    <section aria-label="What I know" className="border-b border-border">
      <div className="border-b border-border px-5 py-4">
        <p className="eyebrow text-primary">What I know</p>
        <p className="mt-1 font-serif text-sm text-muted-foreground">What the assistant noted from your chats.</p>
      </div>
      <div className="px-5 py-4">
        <PreferenceGroups known={known} preferences={preferences} />
      </div>
    </section>
  );
}
