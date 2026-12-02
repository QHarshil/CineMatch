"use client";

import { useEffect, useState } from "react";
import { CodeTyper } from "@/components/landing/code-typer";
import { discoverTitles } from "@/lib/api";
import type { SearchHit } from "@/types/movie";

// The "see it in action" terminal runs this query against the live API.
export const DEMO_QUERY = "mind-bending dream heist";

// The page is prerendered, so the search runs in the browser and falls back
// to the prompt line when the API is slow or down.
const DEMO_TIMEOUT_MS = 2000;

type TerminalLine = Parameters<typeof CodeTyper>[0]["lines"][number];

function demoSession(hits: SearchHit[], catalogSize: number): TerminalLine[] {
  const lines: TerminalLine[] = [
    [
      { t: "$ ", k: "punct" },
      { t: "cinematch ", k: "fn" },
      { t: "discover ", k: "keyword" },
      { t: `"${DEMO_QUERY}"`, k: "string" },
    ],
    [
      {
        t: catalogSize > 0 ? `hybrid retrieval over ${catalogSize.toLocaleString("en-US")} titles` : "hybrid retrieval",
        k: "comment",
      },
    ],
  ];
  hits.slice(0, 3).forEach((hit, i) => {
    const title = hit.title.length > 22 ? `${hit.title.slice(0, 21)}…` : hit.title;
    lines.push([
      { t: `${i + 1}  `, k: "punct" },
      { t: title.padEnd(24), k: "plain" },
      { t: hit.similarity != null ? `cos ${hit.similarity.toFixed(2)}` : "title match", k: "match" },
    ]);
  });
  return lines;
}

export function DemoTerminal({ catalogSize }: { catalogSize: number }) {
  const [hits, setHits] = useState<SearchHit[]>([]);

  useEffect(() => {
    let cancelled = false;
    discoverTitles(DEMO_QUERY, { limit: 3 }, { signal: AbortSignal.timeout(DEMO_TIMEOUT_MS) })
      .then(({ results }) => {
        if (!cancelled) setHits(results);
      })
      .catch(() => {});
    return () => {
      cancelled = true;
    };
  }, []);

  return (
    <CodeTyper
      filename="cinematch"
      lines={demoSession(hits, catalogSize)}
      result={
        hits.length > 0
          ? "live results, ranked by meaning, keywords, and title"
          : "try any description in the search bar"
      }
      speed={26}
    />
  );
}
