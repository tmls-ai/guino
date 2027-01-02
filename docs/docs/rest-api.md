# REST API

S3/MinIO examples assume the operator has configured a trusted server-side `s3.endpoint`, credentials and `s3.allow_internal_endpoint: true` when that endpoint is private. Requests omit `endpoint` to inherit the configured endpoint: per-request overrides are refused while that exemption is active.

All endpoints are served under `/api/v1/`. Responses are JSON unless otherwise noted.

## Authentication

When auth is enabled, include the API key header:

```
X-API-Key: your-secret-key
```

Unauthenticated requests return `401 Unauthorized`.

## Health & Version

```
GET /api/v1/health        → {"status": "ok"}
GET /api/v1/version       → {"version": "0.0.6", "commit": "abc1234", "build_date": "..."}
```

## Sandboxes

### Create Sandbox

```
POST /api/v1/sandboxes
```

```json
{
  "image": "ubuntu:24.04",
  "env": {"MY_VAR": "value"},
  "workdir": "/home/sandbox",
  "timeout": 1800,
  "cpu": 1000000000,
  "memory": 536870912,
  "pid_limit": 1024,
  "ports": [
    {"sandbox_port": 3000, "host_port": 3000, "protocol": "tcp"}
  ],
  "storage": {
    "volumes": [
      {"name": "my-data", "mount_path": "/data", "read_only": false}
    ],
    "tmpfs": [
      {"path": "/tmp", "size": "128m", "options": "rw,noexec,nosuid"}
    ],
    "s3": {
      "bucket": "my-bucket",
      "prefix": "sandbox-data/",
      "access_key": "minioadmin",
      "secret_key": "minioadmin",
      "mode": "hooks",
      "sync_path": "/home/sandbox"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `image` | string | `guino/default:latest` | Docker image |
| `env` | object | `{}` | Environment variables |
| `workdir` | string | `""` | Working directory |
| `timeout` | int | `1800` | Idle expiry in seconds (30 min; 24 hours with `keep`), refreshed by activity |
| `cpu` | int | `0` | CPU in NanoCPUs (1e9 = 1 core); `0` uses `sandbox.default_cpu` (2 cores) |
| `memory` | int | `0` | Memory in bytes; `0` uses `sandbox.default_memory` (2 GiB) |
| `pid_limit` | int | `256` | Maximum processes and threads (cgroup `pids.max`); default 0 uses `sandbox.default_pid_limit` (256). Negative values return `400`. Browser workloads (Chrome, ffmpeg) need more: one Remotion render uses about 210 threads |
| `ports` | array | `[]` | Port mappings; both ports are 1 to 65535 |
| `storage` | object | `null` | Storage configuration (see below) |
| `keep` | bool | `false` | Only a `DELETE` removes the sandbox (see [Kept sandboxes](../api-reference.md#kept-sandboxes)). Needs `name` |
| `name` | string | `""` | Name of a kept sandbox, unique on the server (else `409`, `"code": "name_taken"`) |
| `host_binds` | array | `[]` | `[{"host_path", "mount_path", "read_only"}]`, only inside `sandbox.host_bind_roots` (else `422`) |

**Storage fields:**

| Field | Type | Description |
|-------|------|-------------|
| `storage.volumes[].name` | string | Volume name (auto-prefixed with `den-`) |
| `storage.volumes[].mount_path` | string | Mount path inside container |
| `storage.volumes[].read_only` | bool | Read-only mount |
| `storage.tmpfs[].path` | string | Tmpfs mount path. A tmpfs under `/home` gets mode 1777, so any image user can write there |
| `storage.tmpfs[].size` | string | Size (e.g. `256m`, `1g`) |
| `storage.tmpfs[].options` | string | Mount options (`rw,noexec,nosuid`) |
| `storage.s3.mode` | string | `hooks` or `on_demand` |
| `storage.s3.bucket` | string | S3 bucket name |
| `storage.s3.prefix` | string | Key prefix for sync |
| `storage.s3.sync_path` | string | Local path for hooks mode |

**S3 sync modes:**

- **`hooks`** — Auto-download on create, auto-upload before a stop and on destroy
- **`on_demand`** — Manual import/export via API endpoints

Mode `fuse` (mounting the bucket) is not supported and answers `400`.

> **Per-request `endpoint` and the SSRF guard.** When the operator has set
> `s3.allow_internal_endpoint: true` (self-hosted MinIO/LAN), a per-sandbox or
> per-request `endpoint` is **refused** — the exemption is pinned to the single
> operator-configured endpoint. **Omit `endpoint`** to use the trusted server
> endpoint. `bucket`, `prefix`, `access_key` and `secret_key` overrides are
> still accepted (they change the object namespace, not the network host). With
> the exemption off (default), an `endpoint` resolving to any internal range is
> blocked. See `SECURITY.md` §(4).

Response `201`:

```json
{
  "id": "d6jcj6a9qf76oti2r2sg",
  "image": "ubuntu:24.04",
  "status": "running",
  "created_at": "2026-03-03T11:44:25.809Z",
  "expires_at": "2026-03-03T12:14:25.809Z"
}
```

### List / Get / Stop / Start / Destroy

```
GET    /api/v1/sandboxes          → List all sandboxes
GET    /api/v1/sandboxes/{id}     → Get sandbox details
POST   /api/v1/sandboxes/{id}/stop → Stop sandbox (still expires at expires_at, unless created with keep)
POST   /api/v1/sandboxes/{id}/start → Start a stopped sandbox
DELETE /api/v1/sandboxes/{id}     → Destroy sandbox (204)
POST   /api/v1/sandboxes/{id}/lease → Keep it from idling out until now plus ttl_seconds
POST   /api/v1/sandboxes/{id}/archive → Save its state and remove it
POST   /api/v1/drain              → Refuse new sandboxes on this host
```

`GET /api/v1/sandboxes?label=key=value` lists the sandboxes with that label; repeat `label` to require several.

Kept sandboxes, labels, saved state and the details of lease, archive and drain are in the [API reference](../api-reference.md#kept-sandboxes).

## Command Execution

### Sync Exec

```
POST /api/v1/sandboxes/{id}/exec
```

```json
{
  "cmd": ["python3", "-c", "print('hello')"],
  "env": {"KEY": "value"},
  "workdir": "/tmp",
  "timeout": 30
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `cmd` | string[] | **required** | Command and arguments |
| `env` | object | `{}` | Environment variables |
| `workdir` | string | `""` | Working directory |
| `timeout` | int | `300` | Timeout in seconds (max 300) |

Response:

```json
{"exit_code": 0, "stdout": "hello\n", "stderr": ""}
```

At most 16 MiB of output are kept, both streams together; then the answer has `"truncated": true`. When the timeout passes first, the answer is `408` with `error`, `"code": "exec_timeout"` and the output so far; the process may keep running in the sandbox. For longer work use a session.

Set `"kill_on_timeout": true` (default `false`, so a server started on purpose lives on) to end the command and its children when the timeout passes or the caller goes away. It works on this endpoint and on the WebSocket stream. The `408` then has `"killed": true` or `false`; `false` means the command could not be ended, for example because the image has no `sh` or `grep`. The processes are found by the environment variable `GUINO_EXEC_ID`, so a child that clears its environment, overwrites it (some servers do, to change their process title) or changes its user escapes and is not reported. A server that has the option lists `exec_kill_on_timeout` in its `features`.

### WebSocket Streaming

```
GET /api/v1/sandboxes/{id}/exec/stream
Upgrade: websocket
```

Send a JSON message after connecting:

```json
{"cmd": ["python3", "script.py"], "timeout": 60}
```

Server streams messages:

```json
{"type": "stdout", "data": "output line\n"}
{"type": "stderr", "data": "error line\n"}
{"type": "exit", "data": "0"}
```

Connection closes after the `exit` or `error` message. Without a `timeout` a stream has no time limit.

## File Operations

All file paths via `path` query parameter. Must be absolute. Writable locations: `/tmp`, `/home/sandbox`, `/run`, `/var/tmp`.

```
GET    /api/v1/sandboxes/{id}/files?path=/tmp/hello.py          → Read file
PUT    /api/v1/sandboxes/{id}/files?path=/tmp/hello.py          → Write file (raw body)
GET    /api/v1/sandboxes/{id}/files/list?path=/tmp              → List directory
GET    /api/v1/sandboxes/{id}/files/stat?path=/tmp/hello.py     → One file's entry, as in a listing
POST   /api/v1/sandboxes/{id}/files/mkdir?path=/tmp/mydir       → Create directory
DELETE /api/v1/sandboxes/{id}/files?path=/tmp/hello.py           → Delete file/dir
POST   /api/v1/sandboxes/{id}/files/upload?path=/tmp/data.bin   → Upload (multipart, max 100MB)
GET    /api/v1/sandboxes/{id}/files/download?path=/tmp/hello.py → Download (attachment)
```

Writing, uploading, creating and deleting answer `200` with `{"success": true}`.

A file read and a directory listing end after five minutes and are limited to 100 MiB; over that they are an error.

List directory response:

```json
[
  {"name": "hello.py", "path": "/tmp/hello.py", "size": 21, "mode": "-rw-r--r--", "mod_time": "...", "is_dir": false},
  {"name": "data", "path": "/tmp/data", "size": 4096, "mode": "drwxr-xr-x", "mod_time": "...", "is_dir": true}
]
```

## S3 Import/Export

### Import from S3

```
POST /api/v1/sandboxes/{id}/files/s3-import
```

```json
{
  "bucket": "my-bucket",
  "key": "data/input.csv",
  "dest_path": "/home/sandbox/input.csv",
  "access_key": "minioadmin",
  "secret_key": "minioadmin"
}
```

Response: `{"success": true, "bytes_downloaded": 1048576, "path": "/home/sandbox/input.csv"}`

### Export to S3

```
POST /api/v1/sandboxes/{id}/files/s3-export
```

```json
{
  "source_path": "/home/sandbox/output.csv",
  "bucket": "my-bucket",
  "key": "results/output.csv"
}
```

Response: `{"success": true, "bytes_uploaded": 2048, "s3_key": "results/output.csv"}`

## Snapshots

Files in tmpfs (`/tmp`, `/home/sandbox`) are **not preserved** in snapshots. Write to non-tmpfs paths to persist across snapshots.

A restored sandbox keeps the limits, timeout, tmpfs mounts and `writable_rootfs` of the original and never gets a more open network, but it does not keep its labels, ports, volumes, host binds, S3 settings, `state` target, `keep` or `name`. Environment variables set at creation are part of the snapshot image. See the [API reference](../api-reference.md#restore-snapshot).

```
POST   /api/v1/sandboxes/{id}/snapshots              → Create snapshot
GET    /api/v1/sandboxes/{id}/snapshots               → List snapshots
POST   /api/v1/snapshots/{snapshotId}/restore         → Restore → new sandbox (201)
DELETE /api/v1/snapshots/{snapshotId}                  → Delete snapshot (204)
```

## Ports

```
GET    /api/v1/sandboxes/{id}/ports        → list (200)
POST   /api/v1/sandboxes/{id}/ports        → 501 Not Implemented
DELETE /api/v1/sandboxes/{id}/ports/{port} → 501 Not Implemented
```

```json
[{"sandbox_port": 3000, "host_port": 49152, "protocol": "tcp"}]
```

Port mappings are **fixed at sandbox creation** (the `ports` field of the create
request) and published **Docker-natively to `127.0.0.1` only, in `network_mode=bridge`
only**: inert in `internal`, rejected in `none` (the default). There is no userspace
forwarder and no runtime add/remove: `POST`/`DELETE /ports` permanently return `501`.
`GET /ports` returns the list configured at creation (empty unless ports were set).
To reach any port without publishing it, use the proxy.

## Sandbox Proxy

```
ANY /api/v1/sandboxes/{id}/proxy/{port}/{path...}   → HTTP or WebSocket to the sandbox
```

Authenticated like every other route; `X-API-Key` and `Authorization` are stripped
before forwarding. `400` bad port or no address, `404` unknown sandbox, `502` nothing
listening. Needs Guino co-resident with the Docker bridge. See the
[API reference](../api-reference.md#sandbox-proxy) for details.

## Sessions

```
POST   /api/v1/sandboxes/{id}/sessions               {"name": "web"}     → 201
GET    /api/v1/sandboxes/{id}/sessions                                   → 200
POST   /api/v1/sandboxes/{id}/sessions/{name}/exec   {"command": "..."}  → 202
GET    /api/v1/sandboxes/{id}/sessions/{name}/logs?lines=500             → 200
DELETE /api/v1/sandboxes/{id}/sessions/{name}                            → 204
```

tmux-backed shells that outlive a request. `501` if the image has no tmux.

## Statistics

```
GET /api/v1/sandboxes/{id}/stats    → Per-sandbox stats
GET /api/v1/stats                    → System-wide stats
```

Per-sandbox:

```json
{
  "cpu_percent": 2.5,
  "memory_usage": 15728640,
  "memory_limit": 536870912,
  "memory_percent": 2.93,
  "network_rx": 1024,
  "network_tx": 512,
  "disk_read": 4096,
  "disk_write": 2048,
  "pid_count": 3,
  "timestamp": "2026-03-03T12:00:00Z"
}
```

System-wide:

```json
{
  "total_sandboxes": 5,
  "running_sandboxes": 3,
  "stopped_sandboxes": 2
}
```

The answer also lists every sandbox and the free places of the host: see the [API reference](../api-reference.md#system-stats).

## Resources

### Resource Status

```
GET /api/v1/resources
```

Returns host memory, sandbox count, and pressure information. `sandboxes.total` is how many exist, not the limit.

Response:

```json
{
  "host": {
    "memory_total": 8589934592,
    "memory_used": 5368709120,
    "memory_free": 3221225472,
    "cpu_cores": 4
  },
  "sandboxes": {
    "active": 42,
    "total": 50
  },
  "pressure": {
    "level": "normal",
    "score": 0.625,
    "can_create": true,
    "next_threshold": 0.80
  }
}
```

| Field | Type | Description |
|-------|------|-------------|
| `host.memory_total` | int | Total host memory in bytes |
| `host.memory_used` | int | Used host memory in bytes |
| `host.memory_free` | int | Available host memory in bytes |
| `host.cpu_cores` | int | Number of CPU cores |
| `sandboxes.active` | int | Currently running sandboxes |
| `sandboxes.total` | int | Sandboxes that exist, stopped ones too |
| `pressure.level` | string | Current pressure level: `normal`, `warning`, `high`, `critical`, `emergency` |
| `pressure.score` | float | Memory usage ratio (0.0 - 1.0) |
| `pressure.can_create` | bool | Whether new sandboxes can be created at current pressure |
| `pressure.next_threshold` | float | Memory ratio that would trigger the next pressure level |

## Error Responses

```json
{"error": "description of what went wrong", "code": "not_found"}
```

Some errors also carry a `code`, a short stable name for a program to act on; the text in `error` is for people. An error without one of these names (authentication, rate limit, internal errors) has no `code`.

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

| Status | Meaning |
|--------|---------|
| `400` | Bad request |
| `401` | Unauthorized |
| `404` | Not found |
| `408` | Exec timeout |
| `409` | Sandbox not running |
| `413` | Payload too large (1MB JSON, 100MB upload) |
| `422` | Host bind refused, or sandbox image not present |
| `429` | Rate limit exceeded, or sandbox limit reached |
| `500` | Internal error |
| `503` | Memory pressure too high (Critical/Emergency), or Docker's disk nearly full |

## Rate Limiting

Token bucket per client address. Default: 10 req/s with burst of 20. For connections from the
same machine the address is the last entry of `X-Forwarded-For`, else `X-Real-IP`, so a reverse
proxy there must set or append `X-Forwarded-For`. From any other address these headers are
ignored, and the clients of a reverse proxy on another machine or in a container share one limit.
Proxy traffic has a separate bucket, default 200 req/s with burst of 400
(`server.rate_limit_proxy_rps` / `rate_limit_proxy_burst`).
