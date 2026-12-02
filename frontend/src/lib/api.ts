import type {
  DiscoverResponse,
  InteractionState,
  InteractionType,
  Movie,
  RecommendResponse,
  ToggleResponse,
} from "@/types/movie";
import { authHeaders } from "./assistant-stream";

/** The only API origin; every request and the CSP connect-src derive from it. A trailing slash is dropped so paths join cleanly. */
export const API_BASE = (process.env.NEXT_PUBLIC_API_URL ?? "http://localhost:8080").replace(/\/+$/, "");

/** Thrown when the API returns 429 Too Many Requests. */
export class RateLimitError extends Error {
  constructor() {
    super("Too many requests");
    this.name = "RateLimitError";
  }
}

/** Thrown for any other failed response, with the status so callers can tell a 404 from a 409. */
export class ApiError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
  }
}

async function apiFetch<T>(path: string, options?: RequestInit): Promise<T> {
  const res = await fetch(`${API_BASE}${path}`, {
    ...options,
    credentials: "include",
    headers: {
      "Content-Type": "application/json",
      ...options?.headers,
    },
  });

  if (res.status === 429) {
    throw new RateLimitError();
  }

  if (!res.ok) {
    const body = await res.text();
    throw new ApiError(res.status, `API ${res.status}: ${body}`);
  }

  const text = await res.text();
  if (!text) return undefined as T;
  return JSON.parse(text) as T;
}

/** Aggregate IMDb / Rotten Tomatoes scores from OMDb (via the Go backend). Either may be null. */
export interface MovieRatings {
  imdb_rating: number | null;
  rt_rating: number | null;
}

export function fetchMovieRatings(id: string): Promise<MovieRatings> {
  return apiFetch<MovieRatings>(`/movies/${id}/ratings`);
}

export function searchMovies(query: string, limit = 20): Promise<Movie[]> {
  return apiFetch<Movie[]>(`/search?q=${encodeURIComponent(query)}&limit=${limit}`);
}

export interface DiscoverFilters {
  limit?: number;
  type?: "movie" | "tv";
  genres?: string[];
  yearMin?: number;
  yearMax?: number;
  ratingMin?: number;
  runtimeMax?: number;
}

/** Natural-language search: fuses embedding similarity with keyword and title matches. */
export function discoverTitles(
  query: string,
  filters: DiscoverFilters = {},
  init?: RequestInit,
): Promise<DiscoverResponse> {
  const params = new URLSearchParams({ q: query });
  if (filters.limit) params.set("limit", String(filters.limit));
  if (filters.type) params.set("type", filters.type);
  if (filters.genres?.length) params.set("genre", filters.genres.join(","));
  if (filters.yearMin) params.set("year_min", String(filters.yearMin));
  if (filters.yearMax) params.set("year_max", String(filters.yearMax));
  if (filters.ratingMin) params.set("rating_min", String(filters.ratingMin));
  if (filters.runtimeMax) params.set("runtime_max", String(filters.runtimeMax));
  return apiFetch<DiscoverResponse>(`/discover?${params}`, init);
}

export function fetchRecommendations(token: string): Promise<RecommendResponse> {
  return apiFetch<RecommendResponse>("/recommend", {
    headers: authHeaders(token),
  });
}

export function toggleInteraction(token: string, movieId: string, type: InteractionType): Promise<ToggleResponse> {
  return apiFetch<ToggleResponse>("/interactions", {
    method: "POST",
    headers: authHeaders(token),
    body: JSON.stringify({ movie_id: movieId, type }),
  });
}

export function fetchInteractionState(token: string, movieId: string): Promise<InteractionState> {
  return apiFetch<InteractionState>(`/interactions?movie_id=${movieId}`, { headers: authHeaders(token) });
}

export function submitRating(token: string, movieId: string, score: number): Promise<void> {
  return apiFetch("/ratings", {
    method: "PUT",
    headers: authHeaders(token),
    body: JSON.stringify({ movie_id: movieId, score }),
  });
}

/** Today's assistant quota and whether answers come from the model or search. */
export interface AssistantUsage {
  used: number;
  limit: number;
  remaining: number;
  resets_at: string;
  model_available: boolean;
}

export function fetchAssistantUsage(token: string): Promise<AssistantUsage> {
  return apiFetch<AssistantUsage>("/assistant/usage", { headers: authHeaders(token) });
}

/** One preference by ID, or every preference in a scope ("session" can name one chat). */
export type ForgetTarget = { id: string } | { scope: "saved" | "session" | "all"; conversation_id?: string };

/** Deletes preferences. A 404 means the preference was already gone. */
export function forgetPreferences(token: string, target: ForgetTarget): Promise<{ deleted: number }> {
  return apiFetch("/assistant/preferences/forget", {
    method: "POST",
    headers: authHeaders(token),
    body: JSON.stringify(target),
  });
}

/** Saves a preference noted for this chat so later chats use it. 409 means 30 are already saved. */
export function keepPreference(token: string, id: string): Promise<{ id: string; status: string }> {
  return apiFetch("/assistant/preferences/keep", {
    method: "POST",
    headers: authHeaders(token),
    body: JSON.stringify({ id }),
  });
}
