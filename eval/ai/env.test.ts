import assert from "node:assert/strict";
import { beforeEach, describe, it } from "node:test";
import { EMBEDDING_DIMENSIONS, embed, normalizeVector } from "./env.ts";

const KEY = "AIzaTestKey-not-a-real-key";

interface Captured {
  url: string;
  headers: Headers;
  body: unknown;
}

function fakeGemini(status: number, body: string): { fetchFn: typeof fetch; calls: Captured[] } {
  const calls: Captured[] = [];
  const fetchFn: typeof fetch = async (input, init) => {
    calls.push({ url: String(input), headers: new Headers(init?.headers), body: JSON.parse(String(init?.body)) });
    return new Response(body, { status });
  };
  return { fetchFn, calls };
}

const vectorBody = (dims: number, value: number) =>
  JSON.stringify({ embedding: { values: Array.from({ length: dims }, () => value) } });

describe("embed", () => {
  beforeEach(() => {
    process.env.GEMINI_API_KEY = KEY;
    delete process.env.EMBED_MODEL;
  });

  it("sends a RETRIEVAL_QUERY request for 1536 dimensions with the key in a header", async () => {
    const gemini = fakeGemini(200, vectorBody(EMBEDDING_DIMENSIONS, 0.5));
    await embed("slow-burn sci-fi", gemini.fetchFn);
    assert.equal(gemini.calls.length, 1);
    const [call] = gemini.calls;
    assert.equal(call.url, "https://generativelanguage.googleapis.com/v1beta/models/gemini-embedding-001:embedContent");
    assert.equal(call.headers.get("x-goog-api-key"), KEY);
    assert.equal(call.headers.get("authorization"), null);
    assert.deepEqual(call.body, {
      content: { parts: [{ text: "slow-burn sci-fi" }] },
      taskType: "RETRIEVAL_QUERY",
      outputDimensionality: 1536,
    });
  });

  it("reads EMBED_MODEL like the backend", async () => {
    process.env.EMBED_MODEL = "models/gemini-embedding-001";
    const gemini = fakeGemini(200, vectorBody(EMBEDDING_DIMENSIONS, 0.5));
    await embed("x", gemini.fetchFn);
    assert.match(gemini.calls[0].url, /\/models\/gemini-embedding-001:embedContent$/);
  });

  it("returns a unit vector", async () => {
    const vector = await embed("x", fakeGemini(200, vectorBody(EMBEDDING_DIMENSIONS, 0.5)).fetchFn);
    assert.equal(vector.length, EMBEDDING_DIMENSIONS);
    const squaredNorm = vector.reduce((sum, x) => sum + x * x, 0);
    assert.ok(Math.abs(squaredNorm - 1) < 1e-9, `squared norm ${squaredNorm}`);
  });

  it("rejects a vector of the wrong size", async () => {
    await assert.rejects(embed("x", fakeGemini(200, vectorBody(3072, 0.5)).fetchFn), /expected 1536 dimensions, got 3072/);
  });

  it("reports a 429 without the key", async () => {
    const echo = JSON.stringify({ error: { code: 429, status: "RESOURCE_EXHAUSTED", message: `quota for ${KEY}` } });
    await assert.rejects(embed("x", fakeGemini(429, echo).fetchFn), (err: Error) => {
      assert.match(err.message, /HTTP 429 .*RESOURCE_EXHAUSTED/);
      assert.ok(!err.message.includes(KEY), err.message);
      return true;
    });
  });

  it("needs GEMINI_API_KEY", async () => {
    delete process.env.GEMINI_API_KEY;
    await assert.rejects(embed("x", fakeGemini(200, "{}").fetchFn), /GEMINI_API_KEY is required/);
  });
});

describe("normalizeVector", () => {
  it("scales to unit length and rejects a zero vector", () => {
    assert.deepEqual(normalizeVector([3, 4]), [0.6, 0.8]);
    assert.throws(() => normalizeVector([0, 0]), /norm is 0/);
  });
});
