import { act, renderHook } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { createLocalIdList } from "./saved-titles";

const KEY = "cinematch:test-list";

beforeEach(() => {
  localStorage.clear();
  vi.restoreAllMocks();
});

describe("createLocalIdList", () => {
  it.each([
    ["keeps stored string IDs up to the cap", JSON.stringify([7, "a", null, "b", "c"]), ["a", "b"]],
    ["treats a non-array as empty", JSON.stringify({ a: 1 }), []],
    ["treats corrupt JSON as empty", "{not json", []],
  ])("%s", (_label, stored, expected) => {
    localStorage.setItem(KEY, stored);
    const { result } = renderHook(() => createLocalIdList(KEY, 2).use());
    expect(result.current).toEqual(expected);
  });

  it("puts the newest toggle first, removes on a second toggle, and stores the result", () => {
    const list = createLocalIdList(KEY, 5);
    const { result } = renderHook(() => list.use());
    act(() => list.toggle("a"));
    act(() => list.toggle("b"));
    expect(result.current).toEqual(["b", "a"]);
    act(() => list.toggle("a"));
    expect(result.current).toEqual(["b"]);
    expect(JSON.parse(localStorage.getItem(KEY) ?? "[]")).toEqual(["b"]);
  });

  it("drops the oldest ID past the cap", () => {
    const list = createLocalIdList(KEY, 2);
    const { result } = renderHook(() => list.use());
    for (const id of ["a", "b", "c"]) act(() => list.toggle(id));
    expect(result.current).toEqual(["c", "b"]);
  });

  it("keeps working for the page view when storage refuses the write", () => {
    vi.spyOn(Storage.prototype, "setItem").mockImplementation(() => {
      throw new DOMException("full", "QuotaExceededError");
    });
    const list = createLocalIdList(KEY, 5);
    const { result } = renderHook(() => list.use());
    act(() => list.toggle("a"));
    expect(result.current).toEqual(["a"]);
  });

  it("picks up a change from another tab to its own key only", () => {
    const list = createLocalIdList(KEY, 5);
    const { result } = renderHook(() => list.use());

    localStorage.setItem("cinematch:other", JSON.stringify(["x"]));
    localStorage.setItem(KEY, JSON.stringify(["x"]));
    act(() => {
      window.dispatchEvent(new StorageEvent("storage", { key: "cinematch:other" }));
    });
    expect(result.current).toEqual([]);

    act(() => {
      window.dispatchEvent(new StorageEvent("storage", { key: KEY }));
    });
    expect(result.current).toEqual(["x"]);

    localStorage.clear();
    act(() => {
      window.dispatchEvent(new StorageEvent("storage", { key: null }));
    });
    expect(result.current).toEqual([]);
  });

  it("reads storage again when remounted after another tab changed it", () => {
    const list = createLocalIdList(KEY, 5);
    const first = renderHook(() => list.use());
    act(() => list.toggle("a"));
    first.unmount();

    localStorage.setItem(KEY, JSON.stringify(["b", "a"]));
    const { result } = renderHook(() => list.use());
    expect(result.current).toEqual(["b", "a"]);
  });
});
