import type { Metadata } from "next";
import { ArrowDown, ArrowUp, Minus } from "lucide-react";
import {
  countOf,
  fetchProductSnapshot,
  formatShare,
  shareOf,
  shortDay,
  surfaceName,
  weekOverWeek,
  type ProductSnapshot,
} from "@/lib/product-metrics";
import { DailyTrendChart } from "./daily-trend-chart";
import { CountingToggle } from "./counting-toggle";

export const revalidate = 1800;

export const metadata: Metadata = {
  title: "Product metrics",
  description:
    "CineMatch's live product numbers: weekly discoveries, the inputs behind them, and how they are counted without cookies.",
};

const DEFINITIONS = [
  {
    metric: "Weekly discoveries (north star)",
    definition:
      "Signed-in accounts per day with a saved like, or a saved rating of 7 or more out of 10, summed over the last 7 complete UTC days.",
    why: "Liking or rating a title highly means the visitor found one they wanted. Views and searches only show intent.",
  },
  {
    metric: "Visitor-days",
    definition:
      "Distinct visitor hashes per day, summed over the week. Hashes reset daily, so one person on three days counts three times, and people on one network with the same browser version count once.",
    why: "Reach. The denominator for the opened and discovery rates.",
  },
  {
    metric: "Opened a title",
    definition: "Share of visitor-days that opened a title page from a list, search or recommendation.",
    why: "The first step from browsing to a decision.",
  },
  {
    metric: "Discovery rate",
    definition:
      "Weekly discoveries divided by visitor-days. Discoveries count accounts and visitor-days count browsers, so one person on two browsers lowers the rate.",
    why: "Whether visits end in a title the visitor wanted, independent of traffic.",
  },
  {
    metric: "Zero-result searches",
    definition: "Share of searches, including suggestion lookups while typing, that returned nothing.",
    why: "Guardrail. A rise means search or the catalog is failing people.",
  },
];

export default async function ProductPage() {
  const snapshot = await fetchProductSnapshot();

  return (
    <div className="mx-auto max-w-6xl border-x border-border pt-16">
      <header className="px-6 pb-10 pt-12 lg:px-8">
        <p className="eyebrow text-primary">Product</p>
        <h1 className="mt-3 font-heading text-4xl font-semibold uppercase leading-[1.02] tracking-tight text-foreground sm:text-5xl">
          How CineMatch is doing
        </h1>
        <p className="mt-4 max-w-2xl font-serif text-lg text-muted-foreground">
          Numbers from cookie-free events, updated hourly. Definitions and the counting method are below.
        </p>
      </header>

      {snapshot ? <Dashboard snapshot={snapshot} /> : <Collecting />}

      <section id="definitions" className="border-t border-border px-6 py-12 lg:px-8">
        <h2 className="font-heading text-2xl font-semibold uppercase tracking-tight text-foreground">Definitions</h2>
        <div className="mt-6 overflow-x-auto">
          <table className="w-full min-w-[640px] border-collapse text-left text-sm">
            <thead>
              <tr className="border-b-2 border-foreground">
                <th className="py-2 pr-4 font-semibold">Metric</th>
                <th className="py-2 pr-4 font-semibold">Definition</th>
                <th className="py-2 font-semibold">Why it matters</th>
              </tr>
            </thead>
            <tbody>
              {DEFINITIONS.map((row) => (
                <tr key={row.metric} className="border-b border-border align-top">
                  <th scope="row" className="py-3 pr-4 font-medium text-foreground">
                    {row.metric}
                  </th>
                  <td className="py-3 pr-4 text-muted-foreground">{row.definition}</td>
                  <td className="py-3 text-muted-foreground">{row.why}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      </section>

      <section id="how-we-count" className="border-t border-border px-6 py-12 lg:px-8">
        <h2 className="font-heading text-2xl font-semibold uppercase tracking-tight text-foreground">
          How visits and discoveries are counted
        </h2>
        <ul className="mt-6 max-w-3xl list-disc space-y-2 pl-5 font-serif text-foreground">
          <li>No cookies. Nothing is stored in your browser to count you.</li>
          <li>
            A visitor is a hash of your browser, the first three parts of your IP address, and a random value that
            changes every UTC day. The value is deleted 10 minutes after its day ends. After that, nobody, including
            CineMatch, can link hashes across days or recompute one from an address.
          </li>
          <li>
            Each event records what you did, the page or list it came from, details such as a list position or the
            number of search results, your country, mobile or desktop, whether you are signed in, and on a page view the
            site that linked here. Events are kept in Cloudflare Analytics Engine for three months and used only to
            measure CineMatch.
          </li>
          <li>
            When CineMatch saves your rating or a choice such as Like or Watched, it records the action and any score
            under a hash of your account and the same daily value, with your country and device but no page or list.
            Until that value is deleted, CineMatch could match these records to your account.
          </li>
          <li>Crawlers and scripts are tagged and left out of the counts above.</li>
          <li>
            Browsers that send Global Privacy Control or Do Not Track, or that stop counting below, are not counted.
            Nothing is recorded when they like, mark or rate a title.
          </li>
        </ul>
        <div className="mt-6">
          <CountingToggle />
        </div>
      </section>
    </div>
  );
}

function Collecting() {
  return (
    <section className="border-t border-border px-6 py-12 lg:px-8">
      <p className="max-w-2xl font-serif text-lg text-foreground">
        Counting has started. The first numbers appear after the next hourly refresh.
      </p>
    </section>
  );
}

function Dashboard({ snapshot }: { snapshot: ProductSnapshot }) {
  const { week, search } = snapshot;
  const change = weekOverWeek(week.discoveries, week.previousDiscoveries);
  const ChangeIcon = change.delta > 0 ? ArrowUp : change.delta < 0 ? ArrowDown : Minus;
  const complete = snapshot.days.slice(0, -1);
  const today = snapshot.days.at(-1);
  const maxOpens = Math.max(1, ...snapshot.surfaces.map((s) => s.opens));
  const inputs = [
    { label: "Visitor-days", value: week.visitorDays.toLocaleString("en-US") },
    { label: "Opened a title", value: formatShare(shareOf(week.opened, week.visitorDays)) },
    { label: "Discovery rate", value: formatShare(shareOf(week.discoveries, week.visitorDays)) },
    { label: "Zero-result searches", value: formatShare(search.zeroResultRate) },
  ];

  return (
    <>
      <section aria-labelledby="north-star" className="border-t border-border px-6 py-10 lg:px-8">
        <h2 id="north-star" className="text-sm font-medium text-muted-foreground">
          Weekly discoveries, {shortDay(week.start)} to {shortDay(week.end)}
        </h2>
        <p className="mt-2 font-sans text-6xl font-semibold tracking-tight text-foreground">
          {week.discoveries.toLocaleString("en-US")}
        </p>
        <p className="mt-2 flex items-center gap-1.5 text-sm text-foreground">
          <ChangeIcon className="size-4" aria-hidden="true" />
          {change.label}
        </p>
      </section>

      <dl className="grid grid-cols-2 gap-px border-y border-border bg-border lg:grid-cols-4">
        {inputs.map((input) => (
          <div key={input.label} className="bg-background px-6 py-6 lg:px-8">
            <dt className="text-sm text-muted-foreground">{input.label}</dt>
            <dd className="mt-1 font-sans text-3xl font-semibold text-foreground">{input.value}</dd>
          </div>
        ))}
      </dl>

      <section aria-labelledby="trend" className="px-6 py-10 lg:px-8">
        <div className="flex flex-wrap items-baseline justify-between gap-4">
          <h2 id="trend" className="text-sm font-medium text-foreground">
            Visitors and discoveries per day, last {complete.length} days
          </h2>
          <div className="flex gap-4 text-xs text-muted-foreground">
            <span className="flex items-center gap-1.5">
              <span aria-hidden="true" className="h-0.5 w-4 bg-chart-accent" /> Discoveries
            </span>
            <span className="flex items-center gap-1.5">
              <span aria-hidden="true" className="h-0.5 w-4 bg-chart-context" /> Visitors
            </span>
          </div>
        </div>
        <div className="mt-4">
          <DailyTrendChart days={complete} />
        </div>
        {today && (
          <p className="mt-2 text-xs text-muted-foreground">
            Today so far: {countOf(today.visitors, "visitor", "visitors")},{" "}
            {countOf(today.discoverers, "discovery", "discoveries")}.
          </p>
        )}
        <details className="mt-4 text-sm">
          <summary className="cursor-pointer text-primary">Show as a table</summary>
          <div className="mt-3 max-h-80 overflow-auto">
            <table aria-label="Visitors and discoveries per day" className="w-full border-collapse text-left">
              <thead>
                <tr className="border-b border-foreground">
                  <th className="py-1.5 pr-4 font-semibold">Day</th>
                  <th className="py-1.5 pr-4 text-right font-semibold">Visitors</th>
                  <th className="py-1.5 text-right font-semibold">Discoveries</th>
                </tr>
              </thead>
              <tbody className="tabular-nums">
                {complete.map((d) => (
                  <tr key={d.day} className="border-b border-border">
                    <td className="py-1.5 pr-4">{shortDay(d.day)}</td>
                    <td className="py-1.5 pr-4 text-right">{d.visitors.toLocaleString("en-US")}</td>
                    <td className="py-1.5 text-right">{d.discoverers.toLocaleString("en-US")}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        </details>
      </section>

      <section aria-labelledby="surfaces" className="border-t border-border px-6 py-10 lg:px-8">
        <h2 id="surfaces" className="text-sm font-medium text-foreground">
          Where opened titles came from, last 7 days
        </h2>
        {snapshot.surfaces.length === 0 ? (
          <p className="mt-4 text-sm text-muted-foreground">No titles opened yet.</p>
        ) : (
          <ol className="mt-4 max-w-3xl space-y-2.5">
            {snapshot.surfaces.map((s) => (
              <li key={s.surface} className="grid grid-cols-[minmax(0,12rem)_minmax(0,1fr)] items-center gap-4 text-sm">
                <span className="truncate text-foreground">{surfaceName(s.surface)}</span>
                <span className="flex items-center gap-2">
                  <span
                    className="h-3 rounded-r-[4px] bg-chart-accent"
                    style={{ width: `${(s.opens / maxOpens) * 100}%` }}
                  />
                  <span className="shrink-0 tabular-nums text-muted-foreground">{s.opens.toLocaleString("en-US")}</span>
                </span>
              </li>
            ))}
          </ol>
        )}
      </section>

      <p className="border-t border-border px-6 py-4 text-xs text-muted-foreground lg:px-8">
        Updated {new Date(snapshot.generatedAt).toUTCString().replace(" GMT", " UTC")}.
        {snapshot.automatedShare !== null && (
          <> Automated traffic left out: {formatShare(snapshot.automatedShare)} of events.</>
        )}
      </p>
    </>
  );
}
