import { afterEach, expect, test } from "bun:test";

import { GuinoError, SandboxManager } from "../src/index.ts";

const realFetch = globalThis.fetch;

afterEach(() => {
  globalThis.fetch = realFetch;
});

function serve(handler: (url: URL) => Response): string[] {
  const calls: string[] = [];
  globalThis.fetch = (async (input: RequestInfo | URL) => {
    const url = new URL(input.toString());
    calls.push(url.pathname + url.search);
    return handler(url);
  }) as typeof fetch;
  return calls;
}

test("an API error has status, code and the output of a timed out exec", async () => {
  serve(() =>
    Response.json(
      { error: "timed out", code: "exec_timeout", stdout: "half", stderr: "warn", truncated: true },
      { status: 408 },
    ),
  );
  const error = await new SandboxManager("http://x", {}).get("a").catch((e) => e);
  expect(error).toBeInstanceOf(GuinoError);
  expect(error).toMatchObject({
    statusCode: 408,
    code: "exec_timeout",
    message: "API error (408): timed out",
    stdout: "half",
    stderr: "warn",
    truncated: true,
  });
});

const sandbox = { id: "a", image: "x", status: "running", created_at: "", labels: { app: "web" } };

test("list filters by label", async () => {
  const calls = serve((url) =>
    Response.json(url.pathname.endsWith("version") ? { features: ["label_filter"] } : [sandbox]),
  );
  const manager = new SandboxManager("http://x", {});
  const [found] = await manager.list({ labels: { app: "web", q: "a&b" } });
  await manager.list();
  expect(found.labels).toEqual({ app: "web" });
  expect(calls).toEqual([
    "/api/v1/version",
    "/api/v1/sandboxes?label=app%3Dweb&label=q%3Da%26b",
    "/api/v1/sandboxes",
  ]);
});

test("list refuses a filter the server would ignore", async () => {
  const calls = serve(() => Response.json({ features: ["labels"] }));
  await expect(new SandboxManager("http://x", {}).list({ labels: { app: "web" } })).rejects.toThrow(
    "label_filter",
  );
  expect(calls).toEqual(["/api/v1/version"]);
});

test("exec sends kill_on_timeout only to a server that has it", async () => {
  const serveWith = (features: string[]) =>
    serve((url) => {
      if (url.pathname.endsWith("version")) return Response.json({ features });
      if (url.pathname.endsWith("exec"))
        return Response.json({ error: "timed out", killed: true }, { status: 408 });
      return Response.json(sandbox);
    });
  serveWith(["exec_kill_on_timeout"]);
  const found = await new SandboxManager("http://x", {}).get("a");
  const error = await found.exec(["x"], { kill_on_timeout: true }).catch((e) => e);
  expect(error.killed).toBe(true);

  const calls = serveWith([]);
  const old = await new SandboxManager("http://x", {}).get("a");
  await expect(old.exec(["x"], { kill_on_timeout: true })).rejects.toThrow("exec_kill_on_timeout");
  expect(calls).toEqual(["/api/v1/sandboxes/a", "/api/v1/version"]);
});
