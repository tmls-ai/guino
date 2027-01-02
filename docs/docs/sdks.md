# SDKs

Guino provides official SDKs for Go, TypeScript, and Python.

The SDK packages are not published yet. Install from this checkout.

| SDK | Package or module | Source setup |
|-----|-------------------|--------------|
| Go | `github.com/tmls-ai/guino/pkg/client` | Use the module in this checkout, or a local `replace` in a consuming Go module |
| TypeScript | `@tmls-ai/guino` | [TypeScript source installation](../../sdk/typescript/README.md) |
| Python | distribution `guino`, import `guino` | `python -m pip install ./sdk/python` from the repository root |

The TypeScript and Python primary classes are `Guino` and `GuinoError`. Deprecated client/error aliases and Python import paths remain available through 0.1.x. See [Compatibility and upgrades](../migration.md) for exact aliases and the package cleanup required before upgrading an existing Python installation.

The SDK package metadata declares MIT; the Guino runtime is licensed under [AGPL-3.0](../../LICENSE).

The examples below assume [the API server](quick-start.md) is already running. They are usage fragments; handle errors and clean up resources in your application. Images must contain the invoked executable.

## Go SDK

For a separate local application module, add `replace github.com/tmls-ai/guino => /absolute/path/to/guino` to its `go.mod`; replace the path with this checkout.

```go
import client "github.com/tmls-ai/guino/pkg/client"

c := client.New("http://localhost:8080",
    client.WithAPIKey("your-api-key"),
)

// Create sandbox (timeout in seconds)
sb, _ := c.CreateSandbox(ctx, client.SandboxConfig{
    Image:   "ubuntu:24.04",
    Timeout: 1800, // 30 minutes
})

// Execute command
result, _ := c.Exec(ctx, sb.ID, client.ExecOpts{
    Cmd: []string{"echo", "hello"},
})
fmt.Println(result.Stdout)

// File operations
c.WriteFile(ctx, sb.ID, "/tmp/test.txt", []byte("world"))
content, _ := c.ReadFile(ctx, sb.ID, "/tmp/test.txt")
fmt.Println(string(content))

// Snapshots
snap, _ := c.CreateSnapshot(ctx, sb.ID, "checkpoint")
restored, _ := c.RestoreSnapshot(ctx, snap.ID)

// Cleanup
c.DestroySandbox(ctx, sb.ID)
c.DestroySandbox(ctx, restored.ID)
```

### Methods

| Method | Description |
|--------|-------------|
| `CreateSandbox(ctx, config)` | Create a new sandbox |
| `GetSandbox(ctx, id)` | Get sandbox details |
| `ListSandboxes(ctx)` | List all sandboxes |
| `ListSandboxesByLabel(ctx, labels)` | List the sandboxes that carry every label |
| `StopSandbox(ctx, id)` | Stop a sandbox |
| `DestroySandbox(ctx, id)` | Destroy a sandbox |
| `Exec(ctx, id, opts)` | Execute a command |
| `ReadFile(ctx, id, path)` | Read file contents |
| `WriteFile(ctx, id, path, content)` | Write a file |
| `CreateSnapshot(ctx, id, name)` | Snapshot a sandbox |
| `RestoreSnapshot(ctx, snapshotID)` | Restore from snapshot |
| `Health(ctx)` | Health check |

## TypeScript SDK

```typescript
import { Guino } from '@tmls-ai/guino';

const guino = new Guino({
  url: 'http://localhost:8080',
  apiKey: 'your-api-key',
});

// Create sandbox (timeout in seconds)
const sandbox = await guino.sandbox.create({
  image: 'ubuntu:24.04',
  timeout: 1800, // 30 minutes
});

const result = await sandbox.exec(['echo', 'hello']);
console.log(result.stdout);

await sandbox.writeFile('/tmp/test.txt', 'world');
const content = await sandbox.readFile('/tmp/test.txt');

// Snapshots
const snapshot = await sandbox.snapshot('checkpoint');
const snapshots = await sandbox.listSnapshots();

await sandbox.destroy();
```

## Python SDK

```python
from guino import Guino

# Sync usage
client = Guino("http://localhost:8080", api_key="your-api-key")

sandbox = client.sandbox.create(image="ubuntu:24.04")
result = sandbox.exec(["echo", "hello"])
print(result.stdout)

sandbox.destroy()
client.close()
```

### Async Usage

```python
import asyncio
from guino import Guino

async def main():
    client = Guino("http://localhost:8080", api_key="your-api-key")

    sandbox = await client.sandbox.acreate(image="ubuntu:24.04")
    result = await sandbox.aexec(["echo", "hello"])
    print(result.stdout)

    await sandbox.adestroy()
    await client.aclose()

asyncio.run(main())
```

## Labels

Set `labels` when you create a sandbox (`Labels` in Go) and list by them later; a sandbox must carry all of them. The server must have the `label_filter` feature, else the call fails.

```go
sbs, err := c.ListSandboxesByLabel(ctx, map[string]string{"app": "web"})
```

```typescript
const sandboxes = await guino.sandbox.list({ labels: { app: 'web' } });
```

```python
sandboxes = client.sandbox.list(labels={"app": "web"})  # or alist
```

## Errors

A failed call raises an error with the HTTP status, the `code` and the message: `*client.APIError` in Go (`StatusCode`, `Code`, `Message`), `GuinoError` in TypeScript (`statusCode`, `code`, `message`) and in Python (`status_code`, `code`, `message`).

```go
var apiErr *client.APIError
if errors.As(err, &apiErr) && apiErr.Code == "exec_timeout" {
    fmt.Println(apiErr.Stdout) // what the command printed until then
}
```

```typescript
if (error instanceof GuinoError && error.code === 'not_found') { /* ... */ }
```

```python
try:
    sandbox.exec(["make"], timeout=60)
except GuinoError as e:
    if e.code != "exec_timeout":
        raise
    print(e.stdout)
```

A command out of time keeps running unless you ask for it to be ended: `KillOnTimeout: true` in Go, `{ kill_on_timeout: true }` in TypeScript, `kill_on_timeout=True` in Python. The error then says in `Killed` (`killed`) whether that worked. The server must have the `exec_kill_on_timeout` feature, else the call fails. A child that clears or overwrites its environment or changes its user escapes and is not reported.

| `code` | Status | Meaning |
|--------|--------|---------|
| `invalid_input` | `400`, `422` | The request is wrong, or a host bind was refused |
| `not_found` | `404` | No such sandbox, snapshot, session or file |
| `not_running` | `409` | The sandbox is not running |
| `upload_failed` | `502` | A stop with S3 mode `hooks`: the files were not uploaded, the sandbox was not stopped |
| `container_missing` | `409` | The container of a kept sandbox is gone |
| `busy` | `409` | Another operation on the sandbox is running; try again |
| `archiving` | `409` | The sandbox is being archived and will not run again |
| `in_use` | `409` | The sandbox has a lease or a running operation, so it is not archived |
| `no_state` | `409` | The sandbox was created without a place to archive to |
| `name_taken` | `409` | A sandbox with this name exists |
| `draining` | `409` | The host takes no new sandboxes |
| `sandbox_limit` | `429` | The sandbox limit is reached |
| `memory_pressure` | `503` | The host is low on memory |
| `disk_full` | `503` | Docker's disk is nearly full |
| `image_missing` | `422` | The sandbox image is not present on the host |
| `exec_timeout` | `408` | The command did not end within its timeout |
| `restore_key_not_found` | `422` | No saved state under `restore_key` |

## Network mode & ports

All three SDKs accept an optional per-sandbox `network_mode` on the create
config. It may only be `""` (inherit the server's global default) or `"none"`
(no network) — a per-sandbox value may only **increase** isolation. Any other
value, including one equal to the server default, is rejected by the server
with HTTP `400`.

When `network_mode` is set, the SDK performs a **lazy, scoped** capability
probe (`GET /api/v1/version`, cached on first success) and fails fast with a
clear error if the server does not advertise the `network_mode` feature. The
`features` list is a **capability hint only — not an authentication signal**;
servers that predate it return no tokens, and the probe is skipped entirely
when `network_mode` is not used, so older servers keep working for everything
else.

The `ports` field of a sandbox in an API answer is **present iff non-empty** and lists
the mappings you asked for. They are published only in `bridge` mode (by Docker,
to `127.0.0.1`); in `internal` they are listed but do nothing, and
in `none` (the default) a request with ports is refused. Port mappings are fixed at creation; there is no
runtime add/remove (`POST`/`DELETE /ports` → `501`). Protocol is always
`tcp` — udp is not supported.
