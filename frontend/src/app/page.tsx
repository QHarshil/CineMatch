import Image from "next/image";
import Link from "next/link";
import type { SupabaseClient } from "@supabase/supabase-js";
import { readCatalog } from "@/lib/supabase-public";
import { LandingHero } from "@/components/landing/hero";
import { AssistantStory } from "@/components/landing/assistant-story";
import { MetricsBand, type Metric } from "@/components/landing/metrics-band";
import { ProductionGrid } from "@/components/landing/production-grid";
import { DemoTerminal } from "@/components/landing/demo-terminal";
import { SmoothScroll } from "@/components/motion/smooth-scroll";
import { SplitHeading } from "@/components/motion/split-heading";
import { AGENT_EVAL, RANKER_EVAL, SEARCH_EVAL } from "@/lib/eval-results";
import { ScrollRow } from "@/components/scroll-row";
import { catalogCounts, newestTitles, popularTitles, wellRatedTitles } from "@/lib/catalog";
import { tmdbImage } from "@/lib/tmdb-image";

export const revalidate = 3600;

// Measured results; see src/lib/eval-results.ts for where each comes from.
const METRICS: Metric[] = [
  {
    value: RANKER_EVAL.lambdamartNdcg10,
    decimals: 3,
    label: "NDCG@10, synthetic users",
    detail: "Simulated users re-sorting titles they already rated. A sanity check, not a full-catalog benchmark.",
  },
  {
    value: RANKER_EVAL.rerankP95Ms,
    decimals: 1,
    suffix: " ms",
    label: "p95 re-rank latency",
    detail: "Stage-two scoring of 50 candidates, measured locally.",
  },
  {
    value: SEARCH_EVAL.modes[2].descriptionP10,
    decimals: 2,
    label: "P@10, hybrid search",
    detail: `Paraphrased descriptions scored by genre, ${(SEARCH_EVAL.modes[2].descriptionP10 / SEARCH_EVAL.randomP10).toFixed(1)}x a random ranking.`,
  },
  {
    value: SEARCH_EVAL.modes[2].titleMrr,
    decimals: 2,
    label: "MRR@10, title lookups",
    detail: `Exact titles and typos. Keyword-only search scores ${SEARCH_EVAL.modes[0].descriptionP10.toFixed(2)} on descriptions.`,
  },
  {
    value: AGENT_EVAL.production.passed,
    suffix: `/${AGENT_EVAL.production.cases}`,
    label: "Agent eval cases passed",
    detail: `On ${AGENT_EVAL.production.model}, the production model: constraints, named titles, taste, vague and off-topic requests, and prompt injection.`,
  },
  {
    value: AGENT_EVAL.production.latencyP50S,
    decimals: 1,
    suffix: " s",
    label: "Median agent run",
    detail: `Tool calls, retrieval, and grounded picks end to end. Zero ungrounded picks shown; the server caught ${AGENT_EVAL.production.ungroundedCaught} attempt.`,
  },
];

async function fetchHomeData(db: SupabaseClient) {
  const [trending, topRated, newReleases, counts] = await Promise.all([
    popularTitles(db),
    wellRatedTitles(db),
    newestTitles(db),
    catalogCounts(db),
  ]);
  return { trending, topRated, newReleases, movieCount: counts.movies, seriesCount: counts.series };
}

const NO_CATALOG: Awaited<ReturnType<typeof fetchHomeData>> = {
  trending: [],
  topRated: [],
  newReleases: [],
  movieCount: 0,
  seriesCount: 0,
};

export default async function HomePage() {
  const { trending, topRated, newReleases, movieCount, seriesCount } = await readCatalog(fetchHomeData, NO_CATALOG);

  const featured =
    trending.find((m) => m.backdrop_path && m.vote_average >= 7) ??
    trending.find((m) => m.backdrop_path) ??
    trending[0] ??
    null;

  const backdropUrl = featured?.backdrop_path ? tmdbImage(featured.backdrop_path) : null;

  const hasCatalog = trending.length > 0 || topRated.length > 0 || newReleases.length > 0;

  // Smooth scrolling and GSAP load with the landing page only.
  return (
    <SmoothScroll>
      <div className="mx-auto max-w-6xl border-x border-border">
        <LandingHero catalogSize={movieCount + seriesCount} />

        <section className="halftone border-t border-border bg-wash">
          <div className="relative z-10 px-6 pt-12 lg:px-8">
            <p className="eyebrow text-primary">See it in action</p>
          </div>
          <div className="relative z-10 mt-6 grid border-t border-border lg:grid-cols-2">
            <div className="border-b border-border p-6 lg:border-b-0 lg:border-r lg:p-8">
              <DemoTerminal catalogSize={movieCount + seriesCount} />
            </div>
            <div className="duotone relative min-h-[300px]">
              {backdropUrl && (
                <Image
                  src={backdropUrl}
                  alt=""
                  fill
                  sizes="(min-width: 1152px) 576px, (min-width: 1024px) 50vw, 100vw"
                  className="object-cover opacity-90 mix-blend-luminosity grayscale contrast-[1.05]"
                />
              )}
              <span className="eyebrow absolute bottom-4 right-5 z-10 text-white/90">CineMatch</span>
            </div>
          </div>
        </section>

        <section className="border-t border-border">
          <div className="px-6 pb-10 pt-14 lg:px-8">
            <p className="eyebrow text-primary">Inside the assistant</p>
            <SplitHeading
              text="One request, five steps, every one on the record."
              className="mt-4 max-w-3xl font-heading text-3xl font-semibold uppercase leading-[1.05] tracking-tight text-foreground sm:text-4xl"
            />
          </div>
          <div className="border-t border-border">
            <AssistantStory />
          </div>
        </section>

        <section className="border-t border-border">
          <div className="px-6 pb-10 pt-14 lg:px-8">
            <p className="eyebrow text-primary">Evaluation</p>
            <SplitHeading
              text="Every number comes from an eval you can rerun."
              className="mt-4 max-w-3xl font-heading text-3xl font-semibold uppercase leading-[1.05] tracking-tight text-foreground sm:text-4xl"
            />
          </div>
          <MetricsBand metrics={METRICS} />
        </section>

        <section className="border-t border-border">
          <div className="px-6 pb-10 pt-14 lg:px-8">
            <p className="eyebrow text-primary">Production</p>
            <SplitHeading
              text="Budgets, audits, and fallbacks on every request."
              className="mt-4 max-w-3xl font-heading text-3xl font-semibold uppercase leading-[1.05] tracking-tight text-foreground sm:text-4xl"
            />
          </div>
          <ProductionGrid />
        </section>

        {hasCatalog && (
          <section className="border-t border-border px-6 py-14 lg:px-8">
            <p className="eyebrow text-primary">The catalog</p>
            <div className="mt-8 space-y-12">
              {trending.length > 0 && (
                <ScrollRow title="Trending Now" movies={trending} seeAllHref="/browse" surface="home:trending" />
              )}
              {topRated.length > 0 && (
                <ScrollRow title="Top Rated" movies={topRated} seeAllHref="/browse" surface="home:top-rated" />
              )}
              {newReleases.length > 0 && (
                <ScrollRow title="New Releases" movies={newReleases} seeAllHref="/browse" surface="home:new" />
              )}
            </div>
          </section>
        )}

        <section className="halftone border-t border-border bg-wash">
          <div className="relative z-10 flex flex-col items-center px-6 py-20 text-center">
            <h2 className="max-w-2xl font-heading text-3xl font-semibold uppercase tracking-tight text-foreground sm:text-4xl">
              Find your next favorite.
            </h2>
            <p className="mt-3 max-w-md font-serif text-lg text-muted-foreground">
              One tap to sign in, no passwords. Your taste profile builds as you go.
            </p>
            <Link
              href="/login"
              className="eyebrow mt-8 bg-primary px-8 py-3 text-primary-foreground transition-colors hover:bg-primary/90"
            >
              Start matching
            </Link>
          </div>
        </section>

        <footer className="grid border-t border-border font-mono text-xs text-muted-foreground sm:grid-cols-3 sm:divide-x sm:divide-border">
          <div className="px-6 py-5">
            <span className="font-heading text-sm font-semibold uppercase tracking-tight text-foreground">
              CineMatch
            </span>
          </div>
          <div className="flex items-center px-6 py-5">
            Hybrid search P@10 {SEARCH_EVAL.modes[2].descriptionP10.toFixed(2)} · ~{RANKER_EVAL.rerankP95Ms} ms re-rank
          </div>
          <div className="flex items-center px-6 py-5 sm:justify-end">Next.js · Go · pgvector · 2026</div>
        </footer>
      </div>
    </SmoothScroll>
  );
}
