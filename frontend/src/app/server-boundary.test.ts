import { existsSync, readFileSync, readdirSync } from "node:fs";
import { dirname, join, relative, resolve } from "node:path";
import { describe, expect, it } from "vitest";

// A server file that imports a function or constant from a "use client"
// module gets a client reference, and calling it fails at request time.
// Unit tests render both sides in jsdom and never see it.

const SRC = resolve(__dirname, "..");
const SERVER_ENTRY = /^(page|layout|route|template|not-found|default|sitemap|robots)\.tsx?$/;
const NAMED_IMPORT = /import\s+(type\s+)?(?:(\w+)\s*,?\s*)?(?:\{([^}]*)\})?\s*from\s*"([^"]+)"/g;

function serverEntries(dir: string): string[] {
  return readdirSync(dir, { withFileTypes: true }).flatMap((entry) => {
    const path = join(dir, entry.name);
    if (entry.isDirectory()) return serverEntries(path);
    return SERVER_ENTRY.test(entry.name) && !isClientModule(path) ? [path] : [];
  });
}

function isClientModule(path: string): boolean {
  return /^\s*["']use client["']/.test(readFileSync(path, "utf8"));
}

function resolveModule(from: string, specifier: string): string | null {
  const base = specifier.startsWith("@/")
    ? join(SRC, specifier.slice(2))
    : specifier.startsWith(".")
      ? resolve(dirname(from), specifier)
      : null;
  if (!base) return null;
  return [".tsx", ".ts", "/index.tsx", "/index.ts"].map((ext) => base + ext).find((path) => existsSync(path)) ?? null;
}

/** Value imports from client modules that are not components. */
function clientValueImports(file: string): string[] {
  const offenders: string[] = [];
  for (const [, typeOnly, defaultName, named, specifier] of readFileSync(file, "utf8").matchAll(NAMED_IMPORT)) {
    if (typeOnly || !specifier) continue;
    const target = resolveModule(file, specifier);
    if (!target || !isClientModule(target)) continue;
    const names = [defaultName, ...(named ?? "").split(",")]
      .map((name) => name?.trim().split(/\s+as\s+/)[0] ?? "")
      .filter((name) => name && !name.startsWith("type "));
    for (const name of names) {
      // Components are PascalCase; SCREAMING_CASE constants are values too.
      if (!/^[A-Z](?=[A-Za-z0-9]*[a-z])[A-Za-z0-9]*$/.test(name))
        offenders.push(`${relative(SRC, file)} imports ${name} from ${specifier}`);
    }
  }
  return offenders;
}

describe("server files", () => {
  it("import only components from client modules", () => {
    expect(serverEntries(join(SRC, "app")).flatMap(clientValueImports)).toEqual([]);
  });
});
