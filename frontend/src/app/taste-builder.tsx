"use client";

import Image from "next/image";
import Link from "next/link";
import { useEffect, useMemo, useRef, useState } from "react";
import { ArrowDown, Bookmark, BookmarkCheck, Check, Plus, X } from "lucide-react";
import { describeTaste, recommendFromSeeds, type Neighbor, type PickCard } from "@/lib/picks";
import { createLocalIdList, savedTitles } from "@/lib/saved-titles";
import { track } from "@/lib/telemetry";
import { tmdbImage } from "@/lib/tmdb-image";

const GOAL = 3;
const MAX_PICKS = 5;
const SHOWN_RECOMMENDATIONS = 6;
// Phones show two rows of seeds until asked. Lazy posters in a hidden row are not fetched.
const PHONE_SEEDS = 6;

const tastePicks = createLocalIdList("cinematch:taste", MAX_PICKS);

interface TasteBuilderProps {
  seeds: PickCard[];
  neighbors: Record<string, Neighbor[]>;
}

/**
 * The home: pick up to five titles, read back what they share, and get
 * nearby titles, each labeled with the pick it came from. Neighbors ship
 * with the page, and picks stay in localStorage, so picking makes no API call
 * and a returning visitor sees their profile at once.
 */
export function TasteBuilder({ seeds, neighbors }: TasteBuilderProps) {
  const pickedIds = tastePicks.use();
  const saved = savedTitles.use();
  const [muted, setMuted] = useState<ReadonlySet<string>>(new Set());
  const [profileBelow, setProfileBelow] = useState(true);
  const [moreSeeds, setMoreSeeds] = useState(false);
  const profileRef = useRef<HTMLElement>(null);
  const profileHeadingRef = useRef<HTMLHeadingElement>(null);
  const traitsRef = useRef<HTMLDivElement>(null);
  const savedListRef = useRef<HTMLUListElement>(null);
  const seedGridRef = useRef<HTMLUListElement>(null);
  const afterRender = useRef<(() => void) | null>(null);

  const picked = useMemo(() => seeds.filter((seed) => pickedIds.includes(seed.id)), [seeds, pickedIds]);
  const summary = useMemo(() => describeTaste(picked), [picked]);
  // A muted trait keeps its chip after it drops out of the top four, so it can be unmuted.
  const traits = useMemo(
    () => [...summary.traits, ...[...muted].filter((trait) => !summary.traits.includes(trait))],
    [summary, muted],
  );
  const recommendations = useMemo(
    () => recommendFromSeeds(picked, neighbors, muted).slice(0, SHOWN_RECOMMENDATIONS),
    [picked, neighbors, muted],
  );
  // A saved title missing from this page's neighbor lists is hidden but stays stored.
  const savedCards = useMemo(() => {
    const byId = new Map(Object.values(neighbors).flatMap((list) => list.map((title) => [title.id, title] as const)));
    return saved.flatMap((id) => byId.get(id) ?? []);
  }, [neighbors, saved]);
  const count = picked.length;
  const hasProfile = count > 0;
  // A stored pick in the hidden rows would be selected but out of sight.
  const allSeedsShown = moreSeeds || seeds.slice(PHONE_SEEDS).some((seed) => pickedIds.includes(seed.id));

  // Removing a focused control unmounts it, so focus moves once React has re-rendered.
  useEffect(() => {
    const run = afterRender.current;
    afterRender.current = null;
    run?.();
  });

  // The jump link points down, so it shows only while the profile is below the viewport.
  useEffect(() => {
    const profile = profileRef.current;
    if (!profile) return;
    const observer = new IntersectionObserver((entries) => {
      const latest = entries.at(-1);
      if (latest) setProfileBelow(!latest.isIntersecting && latest.boundingClientRect.top > 0);
    });
    observer.observe(profile);
    return () => observer.disconnect();
  }, [hasProfile]);

  // Stored IDs that left the seed list would fill the cap unseen, so only
  // current picks are written back.
  function togglePick(id: string, position: number) {
    const current = picked.map((seed) => seed.id);
    // Unpicking a stored pick from the hidden rows would hide the poster just tapped.
    if (position >= PHONE_SEEDS) setMoreSeeds(true);
    if (current.includes(id)) tastePicks.set(current.filter((pickedId) => pickedId !== id));
    else {
      tastePicks.set([...current, id]);
      track({ name: "taste_pick", surface: "home:taste", position });
    }
  }

  function showMoreSeeds() {
    // At five picks the revealed seeds are disabled, so focus falls back to the list.
    afterRender.current = () => {
      const buttons = seedGridRef.current?.querySelectorAll<HTMLButtonElement>("li > button") ?? [];
      const target = [...buttons].slice(PHONE_SEEDS).find((button) => !button.disabled) ?? seedGridRef.current;
      target?.focus();
    };
    setMoreSeeds(true);
  }

  function toggleTrait(trait: string) {
    if (!muted.has(trait)) track({ name: "dismiss", surface: "home:taste", detail: trait });
    else if (!summary.traits.includes(trait)) {
      afterRender.current = () => (traitsRef.current?.querySelector("button") ?? profileHeadingRef.current)?.focus();
    }
    setMuted((prev) => {
      const next = new Set(prev);
      if (next.has(trait)) next.delete(trait);
      else next.add(trait);
      return next;
    });
  }

  function toggleSaved(id: string) {
    if (!saved.includes(id)) track({ name: "save", surface: "home:taste-picks" });
    savedTitles.toggle(id);
  }

  function removeSaved(id: string, position: number) {
    afterRender.current = () => {
      const buttons = savedListRef.current?.querySelectorAll("button");
      (buttons?.[Math.min(position, buttons.length - 1)] ?? profileHeadingRef.current)?.focus();
    };
    savedTitles.toggle(id);
  }

  if (seeds.length === 0) {
    return (
      <section className="px-5 pb-12 pt-24 sm:px-8 sm:pt-28">
        <p className="eyebrow text-primary">Your taste</p>
        <h1 className="mt-3 font-heading text-[2rem] font-semibold uppercase leading-[1.02] tracking-tight text-foreground sm:text-5xl">
          Titles did not load.
        </h1>
        <p className="mt-3 max-w-xl font-serif text-lg leading-snug text-muted-foreground">
          Reload in a minute, or{" "}
          <Link href="/assistant" className="text-primary underline underline-offset-4">
            ask the assistant
          </Link>
          .
        </p>
      </section>
    );
  }

  return (
    <div className="pt-16">
      <section className="px-5 pb-5 pt-8 sm:px-8 sm:pt-12">
        <p className="eyebrow text-primary">Your taste</p>
        <h1 className="mt-3 font-heading text-[2rem] font-semibold uppercase leading-[1.02] tracking-tight text-foreground sm:text-5xl">
          Pick three you love.
        </h1>
        <p className="mt-3 max-w-xl font-serif text-lg leading-snug text-muted-foreground">
          Films or series, up to five. CineMatch reads what they share and finds more, with the reason for each.
        </p>
        <div className="mt-5 flex flex-wrap items-center gap-x-3 gap-y-1">
          <div aria-hidden="true" className="flex gap-1">
            {Array.from({ length: GOAL }, (_, index) => (
              <span
                key={index}
                className={`h-1.5 w-8 transition-colors sm:w-12 ${index < count ? "bg-primary" : "bg-border"}`}
              />
            ))}
          </div>
          <p aria-live="polite" className="whitespace-nowrap font-mono text-xs text-muted-foreground">
            {count >= GOAL ? "Profile ready" : `${count} of ${GOAL} picked`}
          </p>
          <Link
            href="/assistant"
            className="flex min-h-11 w-full items-center font-mono text-xs text-primary underline-offset-4 hover:underline sm:ml-auto sm:min-h-0 sm:w-auto"
          >
            Know what you want? Ask instead
          </Link>
        </div>
      </section>

      <ul
        ref={seedGridRef}
        tabIndex={-1}
        aria-label="Titles to pick from"
        className="grid grid-cols-3 gap-px border-y border-border bg-border sm:grid-cols-4 lg:grid-cols-6"
      >
        {seeds.map((seed, index) => {
          const selected = pickedIds.includes(seed.id);
          const full = !selected && count >= MAX_PICKS;
          return (
            <li
              key={seed.id}
              className={index >= PHONE_SEEDS && !allSeedsShown ? "bg-background max-sm:hidden" : "bg-background"}
            >
              <button
                type="button"
                aria-pressed={selected}
                disabled={full}
                onClick={() => togglePick(seed.id, index)}
                className="group relative block aspect-[2/3] w-full cursor-pointer overflow-hidden bg-muted focus-visible:outline-none disabled:cursor-not-allowed disabled:opacity-50"
              >
                <Image
                  src={tmdbImage(seed.poster_path)}
                  alt={seed.title}
                  fill
                  sizes="(min-width: 1024px) 192px, (min-width: 640px) 25vw, 33vw"
                  loading={index < PHONE_SEEDS ? "eager" : "lazy"}
                  fetchPriority={index < 3 ? "high" : "auto"}
                  className="object-cover"
                />
                {/* The image would cover an outline on the button, so the overlay draws focus. */}
                <span
                  aria-hidden="true"
                  className={`absolute inset-0 transition-colors group-focus-visible:outline-2 group-focus-visible:-outline-offset-4 group-focus-visible:outline-foreground ${
                    selected ? "bg-primary/20 ring-4 ring-inset ring-primary" : "group-hover:bg-primary/10"
                  }`}
                />
                {selected && (
                  <span
                    aria-hidden="true"
                    className="absolute right-2 top-2 flex size-7 items-center justify-center bg-primary text-primary-foreground"
                  >
                    <Check className="size-4" />
                  </span>
                )}
              </button>
              <p className="truncate px-2 py-1.5 font-heading text-xs text-foreground">{seed.title}</p>
            </li>
          );
        })}
      </ul>
      {!allSeedsShown && seeds.length > PHONE_SEEDS && (
        <button
          type="button"
          onClick={showMoreSeeds}
          className="flex min-h-11 w-full cursor-pointer items-center justify-center gap-2 border-b border-border font-mono text-xs text-primary transition-colors hover:bg-primary/10 sm:hidden"
        >
          <Plus aria-hidden="true" className="size-4" />
          Show {seeds.length - PHONE_SEEDS} more
        </button>
      )}

      {count > 0 && (
        <section
          ref={profileRef}
          id="taste-profile"
          aria-label="Your taste so far"
          className="grid gap-8 px-5 py-8 sm:px-8 lg:grid-cols-[2fr_3fr]"
        >
          <div className="lg:sticky lg:top-24 lg:self-start">
            <h2 ref={profileHeadingRef} tabIndex={-1} className="eyebrow text-primary">
              Your taste so far
            </h2>
            <p className="mt-3 font-serif text-xl leading-snug text-foreground sm:text-2xl">{summary.sentence}</p>
            <div ref={traitsRef} className="mt-4 flex flex-wrap gap-2">
              {traits.map((trait) => {
                const isMuted = muted.has(trait);
                return (
                  <button
                    key={trait}
                    type="button"
                    aria-pressed={!isMuted}
                    onClick={() => toggleTrait(trait)}
                    className={`flex h-11 cursor-pointer items-center gap-1.5 border px-3 font-mono text-xs transition-colors sm:h-9 ${
                      isMuted
                        ? "border-dashed border-input text-muted-foreground line-through"
                        : "border-primary text-primary hover:bg-wash"
                    }`}
                  >
                    {trait}
                    {isMuted ? (
                      <Plus className="size-3" aria-hidden="true" />
                    ) : (
                      <X className="size-3" aria-hidden="true" />
                    )}
                  </button>
                );
              })}
            </div>
            <p className="mt-3 font-mono text-[11px] text-muted-foreground">
              Select a trait to hide titles with it. {count < GOAL && `Pick ${GOAL - count} more for better matches.`}
            </p>
            {savedCards.length > 0 && (
              <div className="mt-6">
                <h3 className="eyebrow text-muted-foreground">Saved for later</h3>
                <ul
                  ref={savedListRef}
                  aria-label="Saved for later"
                  className="mt-2 divide-y divide-border border-y border-border"
                >
                  {savedCards.map((title, position) => (
                    <li key={title.id} className="flex items-center gap-2">
                      <Link
                        href={`/movie/${title.id}`}
                        prefetch={false}
                        onClick={() => track({ name: "open", surface: "home:saved", position })}
                        className="min-w-0 flex-1 truncate py-2.5 font-heading text-sm text-foreground hover:text-primary"
                      >
                        {title.title}
                      </Link>
                      <button
                        type="button"
                        aria-label={`Remove ${title.title} from saved`}
                        onClick={() => removeSaved(title.id, position)}
                        className="flex size-11 shrink-0 cursor-pointer items-center justify-center text-muted-foreground transition-colors hover:text-foreground sm:size-9"
                      >
                        <X className="size-4" aria-hidden="true" />
                      </button>
                    </li>
                  ))}
                </ul>
              </div>
            )}
          </div>

          {recommendations.length === 0 ? (
            <p className="font-serif text-lg text-muted-foreground">
              {muted.size > 0
                ? "No matches left. Unmute a trait or change a pick."
                : "No matches for these picks yet. Try changing one."}
            </p>
          ) : (
            <ol aria-label="Recommended for you" className="grid grid-cols-2 gap-x-3 gap-y-5 sm:grid-cols-3">
              {recommendations.map((rec, position) => {
                const isSaved = saved.includes(rec.id);
                return (
                  <li key={rec.id} className="flex flex-col">
                    <Link
                      href={`/movie/${rec.id}`}
                      prefetch={false}
                      onClick={() => track({ name: "open", surface: "home:taste-picks", position })}
                      className="relative block aspect-[2/3] overflow-hidden border border-border bg-muted transition-colors hover:border-primary"
                    >
                      <Image
                        src={tmdbImage(rec.poster_path)}
                        alt={`${rec.title} poster`}
                        fill
                        sizes="(min-width: 1024px) 200px, 30vw"
                        className="object-cover"
                      />
                    </Link>
                    <p className="mt-2 line-clamp-2 font-heading text-sm font-semibold leading-tight text-foreground">
                      {rec.title}
                    </p>
                    <p className="mt-1 line-clamp-2 font-serif text-[13px] leading-snug text-muted-foreground">
                      Because you picked {rec.because}
                    </p>
                    <button
                      type="button"
                      aria-pressed={isSaved}
                      aria-label={`Save ${rec.title}`}
                      onClick={() => toggleSaved(rec.id)}
                      className={`mt-2 flex h-11 cursor-pointer items-center justify-center gap-1.5 border font-mono text-xs transition-colors sm:h-9 ${
                        isSaved
                          ? "border-primary bg-primary text-primary-foreground"
                          : "border-input hover:border-primary hover:text-primary"
                      }`}
                    >
                      {isSaved ? (
                        <BookmarkCheck className="size-4" aria-hidden="true" />
                      ) : (
                        <Bookmark className="size-4" aria-hidden="true" />
                      )}
                      <span className="hidden sm:inline">{isSaved ? "Saved" : "Save"}</span>
                    </button>
                  </li>
                );
              })}
            </ol>
          )}
        </section>
      )}

      {count > 0 && profileBelow && (
        <a
          href="#taste-profile"
          className="eyebrow fixed inset-x-4 bottom-4 z-40 flex h-12 items-center justify-center gap-2 bg-primary text-primary-foreground shadow-lg lg:inset-x-auto lg:bottom-8 lg:right-8 lg:px-6"
        >
          {count >= GOAL ? "See your matches" : `${count} of ${GOAL} · see your matches`}{" "}
          <ArrowDown className="size-3.5" aria-hidden="true" />
        </a>
      )}
    </div>
  );
}
