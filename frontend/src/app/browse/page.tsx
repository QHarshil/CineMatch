import { Suspense } from "react";
import type { SupabaseClient } from "@supabase/supabase-js";
import { readCatalog } from "@/lib/supabase-public";
import { BROWSE_PAGE_SIZE, browseTitles, catalogGenres } from "@/lib/catalog";
import { BrowseContent, BrowseFromQuery } from "./browse-content";

export const revalidate = 3600;

export const metadata = {
  title: "Browse",
  description: "Browse movies and shows by genre, sorted by popularity, rating, or release date.",
};

async function fetchBrowseData(db: SupabaseClient) {
  const [genres, firstPage] = await Promise.all([
    // Browsing works without genre chips, so a failed genre read does not fail the page.
    catalogGenres(db).catch(() => []),
    browseTitles(db, { sort: "popular", offset: 0, limit: BROWSE_PAGE_SIZE }),
  ]);
  return { genres, firstPage };
}

export default async function BrowsePage() {
  const { genres, firstPage } = await readCatalog(fetchBrowseData, { genres: [], firstPage: [] });

  // The query string is only known in the browser. The prerendered HTML is
  // the catalog view, and a ?q= search replaces it after hydration.
  return (
    <Suspense fallback={<BrowseContent genres={genres} initialTitles={firstPage} searchQuery="" />}>
      <BrowseFromQuery genres={genres} initialTitles={firstPage} />
    </Suspense>
  );
}
