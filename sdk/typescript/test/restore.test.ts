import { afterEach, expect, test } from "bun:test";

import { SandboxManager } from "../src/index.ts";

const realFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = realFetch;
});

test("restoreSnapshot uses the sandbox in the answer", async () => {
  const calls: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL, init?: RequestInit) => {
    calls.push(`${init?.method} ${new URL(input.toString()).pathname}`);
    return new Response(
      JSON.stringify({
        id: "sb-1",
        image: "x",
        status: "running",
        created_at: "2026-05-18T00:00:00Z",
      }),
      { status: 201, headers: { "Content-Type": "application/json" } },
    );
  }) as typeof fetch;

  const sandbox = await new SandboxManager("http://x", {}).restoreSnapshot("s1");

  expect(sandbox.id).toBe("sb-1");
  expect(calls).toEqual(["POST /api/v1/snapshots/s1/restore"]);
});
