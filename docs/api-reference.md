---
title: API Reference
---

# API Reference

S3/MinIO examples assume the operator has configured a trusted server-side `s3.endpoint`, credentials and `s3.allow_internal_endpoint: true` when that endpoint is private. Requests omit `endpoint` to inherit the configured endpoint: per-request overrides are refused while that exemption is active.

All endpoints are served under `/api/v1/`. Responses are JSON unless otherwise noted.

## Authentication

When auth is enabled, include the API key header:

```
X-API-Key: your-secret-key
```

Unauthenticated requests return `401 Unauthorized`.

## Health & Version

### Health Check

```
GET /api/v1/health
```

Response `200 OK`:
```json
{"status": "ok"}
```

### Version

```
GET /api/v1/version
```

Response `200 OK`:
```json
{
  "version": "0.0.2",
  "commit": "abc1234",
  "build_date": "2026-03-03T00:00:00Z"
}
```

---

## Sandboxes

### Create Sandbox

```
POST /api/v1/sandboxes
Content-Type: application/json
```

Request body:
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
  ]
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `image` | string | `guino/default:latest` | Docker image to use |
| `env` | object | `{}` | Environment variables |
| `workdir` | string | `""` | Working directory |
| `timeout` | int | `1800` | Idle expiry in seconds (default 30 min). Exec, file, session and proxy activity pushes `expires_at` out again, and an open exec stream or proxied connection keeps the sandbox alive. This is not a hard lifetime cap: a sandbox in continuous use does not expire |
| `cpu` | int | `0` | CPU limit in NanoCPUs (1 core = 1e9); `0` uses `sandbox.default_cpu` (2 cores) |
| `memory` | int | `0` | Memory limit in bytes; `0` uses `sandbox.default_memory` (2 GiB) |
| `pid_limit` | int | `256` | Maximum processes and threads (cgroup `pids.max`); default 0 uses `sandbox.default_pid_limit` (256). Negative values return `400`. Browser workloads (Chrome, ffmpeg) need more: one Remotion render uses about 210 threads |
| `ports` | array | `[]` | Port mappings; both ports are 1 to 65535 |
| `storage` | object | `null` | Storage configuration (see below) |
| `host_binds` | array | `[]` | Host directories to mount: `[{"host_path", "mount_path", "read_only"}]`. Refused with `422` unless the server sets `sandbox.allow_host_binds` and the resolved path is inside a configured `sandbox.host_bind_roots` entry |

Response `201 Created`:
```json
{
  "id": "d6jcj6a9qf76oti2r2sg",
  "image": "ubuntu:24.04",
  "status": "running",
  "created_at": "2026-03-03T11:44:25.809Z",
  "expires_at": "2026-03-03T12:14:25.809Z"
}
```

**Storage configuration** (`storage` field):

```json
{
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

| Storage Field | Type | Description |
|---------------|------|-------------|
| `storage.volumes` | array | Docker named volume mounts |
| `storage.volumes[].name` | string | Volume name (auto-prefixed with `den-`) |
| `storage.volumes[].mount_path` | string | Mount path inside container |
| `storage.volumes[].read_only` | bool | Mount as read-only (default `false`) |
| `storage.tmpfs` | array | Tmpfs mount overrides. A volume on the path of a default tmpfs takes its place; naming one path as both answers `400`. A tmpfs under `/home` gets mode 1777, so any image user can write there |
| `storage.tmpfs[].path` | string | Mount path |
| `storage.tmpfs[].size` | string | Size (e.g. `256m`, `1g`) |
| `storage.tmpfs[].options` | string | Mount options (e.g. `rw,noexec,nosuid`) |
| `storage.s3` | object | S3 sync configuration |
| `storage.s3.mode` | string | `hooks` or `on_demand` |
| `storage.s3.bucket` | string | S3 bucket name |
| `storage.s3.prefix` | string | Key prefix for sync, read as a folder: `proj` takes `proj/...`, not `proj-old/...` |
| `storage.s3.sync_path` | string | Local path for hooks mode (default `/home/sandbox`) |
| `storage.s3.endpoint` | string | S3 endpoint (overrides server default) |
| `storage.s3.access_key` | string | Access key (overrides server default) |
| `storage.s3.secret_key` | string | Secret key (overrides server default) |

**S3 sync modes:**

- **`hooks`** — On sandbox create: download all objects under `prefix` to `sync_path`. Before a stop and on sandbox destroy: upload `sync_path` contents back to S3. A stop whose upload fails answers `502` and does not stop the sandbox; a destroy removes it anyway and logs the failure. Files over 100 MB, files that cannot be read, pipes, sockets and folders more than 20 levels deep are skipped. When the program of the sandbox ends by itself, nothing is uploaded. An upload may take up to 5 minutes, and a stop that needs more is refused each time: keep large folders out of `sync_path`. Give your client that time, and write nothing to `sync_path` meanwhile: a file written after its folder was listed is not uploaded. Keys given in the request are not stored, so after a restart of Guino the upload uses the keys of the server. A link to a file is uploaded as the file it points to, also when that lies outside `sync_path`.
- **`on_demand`** — No automatic sync. Use the S3 Import/Export API endpoints manually.

Mode `fuse` (mounting the bucket) is not supported and answers `400`.

Error responses:
- `400`: Invalid request body, or storage settings that are invalid, unsupported or not allowed by the server
- `429`: Rate limit exceeded, or sandbox limit reached
- `503`: Host under memory pressure, or less than 1 GiB free on Docker's disk

### List Sandboxes

```
GET /api/v1/sandboxes[?label=key=value]
```

`label` may be repeated; a sandbox is listed when it carries all of them. The first `=` splits key from value. A `label` without `=` or with an empty key answers `400`. A server that has the filter lists `label_filter` in its `features`.

Response `200 OK`:
```json
[
  {
    "id": "d6jcj6a9qf76oti2r2sg",
    "image": "ubuntu:24.04",
    "status": "running",
    "created_at": "2026-03-03T11:44:25.809Z",
    "expires_at": "2026-03-03T12:14:25.809Z"
  }
]
```

### Get Sandbox

```
GET /api/v1/sandboxes/{id}
```

Response `200 OK`:
```json
{
  "id": "d6jcj6a9qf76oti2r2sg",
  "image": "ubuntu:24.04",
  "status": "running",
  "created_at": "2026-03-03T11:44:25.809Z",
  "expires_at": "2026-03-03T12:14:25.809Z"
}
```

Error: `404` — Sandbox not found

### Stop Sandbox

```
POST /api/v1/sandboxes/{id}/stop
```

Stops the container without removing it. The sandbox can be inspected but not used for exec or file operations, except that a kept one starts again at the next such call.

Stopping does not extend its life: at `expires_at` a stopped sandbox is destroyed like an idle one, or archived when it has a `state` target. To come back to it later, create it with [`keep`](#kept-sandboxes).

Response `200 OK`:
```json
{"status": "stopped"}
```

Errors: `404` if the sandbox does not exist, `502` if S3 mode `hooks` could not upload its files (the sandbox was not stopped)

### Start Sandbox

```
POST /api/v1/sandboxes/{id}/start
```

Starts a stopped sandbox. Programs that ran before the stop do not come back.

Response `200 OK`:
```json
{"status": "running"}
```

Errors: `404` sandbox not found, `409` draining, archiving, busy with another call, or its container is gone (`"code": "container_missing"`), `503` memory pressure

### Destroy Sandbox

```
DELETE /api/v1/sandboxes/{id}
```

Stops and removes the container and all associated state.

Response `204 No Content`

Error: `404` — Sandbox not found


### Kept Sandboxes

`POST /api/v1/sandboxes` with `"keep": true` and a `name` makes a sandbox that only `DELETE` removes:

```json
{"image": "my-image", "writable_rootfs": true, "keep": true, "name": "shop"}
```

- When idle it is stopped, not destroyed: after its `timeout`, or after 24 hours when the request has none. The next command or file call starts it again. Files stay; running programs and everything on tmpfs mounts (by default `/tmp`, `/home/sandbox`, `/run` and `/var/tmp`) do not. The port proxy does not start a stopped one.
- A stop or update of Guino leaves it as it is, running or stopped. After a restart of the host the next command starts it.
- `name` has 1 to 63 letters, digits, `.`, `_` and `-`, starts with a letter or digit, and is unique on the server; a second one answers `409` with `"code": "name_taken"`. A delete frees it. A `name` without `keep` answers `400`.
- When its container was removed by something else, its `status` is `missing` and commands answer `409` with `"code": "container_missing"`. The record stays until `DELETE`.
- It has the `KILL` and `FSETID` capabilities in addition to the usual ones, so that root in it can end processes of other users.
- A stopped one still counts toward the sandbox limit and a drain. Starting it can be refused like any start: `409` while draining, `503` under memory pressure.
- `keep` cannot be combined with `state` or with S3 mode `hooks`.

**Do not run `docker container prune` or `docker system prune` on this host:** both delete stopped containers, and the files of a stopped kept sandbox with them.

Going back to a version of Guino without `keep` loses these sandboxes: it does not know the setting and destroys them at its next stop.

### Labels and State

`POST /api/v1/sandboxes` also takes `labels` (a string map stored on the container, returned by Get and Stats) and `state`:

```json
{
  "image": "my-image",
  "writable_rootfs": true,
  "labels": {"project": "p1"},
  "state": {
    "bucket": "machines",
    "restore_key": "p1/state/41.tar.zst",
    "archive_key": "p1/state/42.tar.zst",
    "paths": ["/root", "/home/user"]
  }
}
```

With `restore_key`, the tar.zst is downloaded and copied into the container before it starts; a missing key answers `422` with `"code": "restore_key_not_found"` and takes no slot. `archive_key` must be new for every placement. `state` needs `writable_rootfs`. A path on a tmpfs (by default `/tmp`, `/home/sandbox`, `/run`, `/var/tmp`) answers `400`, since its files cannot be saved; under a path that only contains a tmpfs (`/var`, `/home`) the files on that tmpfs are left out. The bucket is the server's `sandbox.state.bucket` (a request may repeat it, never change it; without it every `state` request answers `400`), and both keys must start with `sandbox.state.key_prefix` and contain no `..`, leading `/` or backslash. An archive holds only regular files, directories, symlinks and hard links within the archive, under `paths`, with setuid and setgid cleared; restore filters the same way. The file sizes of one archive, and the compressed size read on restore, are capped by `sandbox.state.max_bytes` (default 2 GiB). The container is paused while it is copied. Credentials come from the server's `s3` settings (the default AWS chain when `access_key` is empty). Under gVisor, `runsc` must run with `--overlay2=none`, or the archive cannot see what the sandbox wrote.

`GET /api/v1/sandboxes/{id}` also returns `labels`, `leased_until`, `last_leased_at` and `last_activity` (each omitted until set).

Admission: create, start and snapshot restore answer `409` (`draining`), `429` (sandbox limit) or `503` (memory pressure, or less than 1 GiB free on Docker's disk). A caller treats all of them as "pick another host". Start checks only draining and pressure.

### Lease Sandbox

```
POST /api/v1/sandboxes/{id}/lease
{"ttl_seconds": 120}
```

While leased, the sandbox is neither archived nor reaped, whatever its traffic. Counts as activity. `ttl_seconds` is 1 to 3600.

Response `200 OK`: `{"leased_until": "2026-11-06T14:29:40Z"}`

Errors: `404` gone, `409` archiving.

### Archive Sandbox

```
POST /api/v1/sandboxes/{id}/archive[?force=true]
```

Writes the state `paths` as one tar.zst to `archive_key` (with `If-None-Match: *`; an existing object counts as success) and removes the container. Afterwards the sandbox is gone (`404`). The idle reaper does the same for a sandbox with `state`, instead of destroying it. A live lease answers `409`, with or without `force`; a held operation (exec, proxied WebSocket) answers `409` only without `force`.

If the upload fails the container stays, the sandbox is running again and the call answers `500`. Once the upload has succeeded the sandbox stays `archiving` (lease, exec and archive answer `409`) until its container is removed; a failed remove is retried by the reaper and after a restart.

Response `200 OK`: `{"status": "archived"}`

While an archive owns a sandbox, stop, start and delete answer `409`, as they do while another of them is running. The reaper runs at most two archives or destroys at once and backs a failing sandbox off (1, 2, 5, then 10 minutes).

### Drain

```
POST /api/v1/drain
```

From now on create, start and snapshot restore answer `409`. Idempotent; not kept across a restart. A host may be removed only when a drain answers `count` 0.

Response `200 OK`: `{"draining": true, "count": 1}`

Guino shutdown leaves [kept sandboxes](#kept-sandboxes) and those with a `state` target as they are and destroys the others; a restart restores the kept ones (config, labels, ports, lease, state target). An archive that had begun before a restart comes back `archiving` and is finished by the reaper (a fresh upload or a true 412, then the remove). Lease, archive and drain answer `403` when `auth.enabled` is off.

---

## Command Execution

### Execute Command (Sync)

```
POST /api/v1/sandboxes/{id}/exec
Content-Type: application/json
```

Request body:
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
| `env` | object | `{}` | Additional environment variables |
| `workdir` | string | `""` | Working directory inside sandbox |
| `timeout` | int | `300` | Timeout in seconds (max 300) |
| `kill_on_timeout` | bool | `false` | End the command in the sandbox when its time runs out or the caller goes away |

Response `200 OK`:
```json
{
  "exit_code": 0,
  "stdout": "hello\n",
  "stderr": ""
}
```

At most 16 MiB of output are kept, both streams together. A command that prints more still runs to its end; the answer then has the beginning of the output, `"truncated": true` and a last line in `stderr` that says so. The same marks a command that ended just before its timeout when the end of its output did not arrive.

When the timeout passes first, the answer is `408` with the output so far:
```json
{
  "error": "command timed out and may still be running in the sandbox",
  "code": "exec_timeout",
  "stdout": "first lines\n",
  "stderr": ""
}
```

The error of the Go, Python and TypeScript clients carries the output so far in `stdout`, `stderr` and `truncated` (`Stdout`, `Stderr` and `Truncated` in Go). The `fetch` of Node.js gives up after 300 seconds on its own, so give a command less than that from TypeScript.

With `"kill_on_timeout": true` the command and its children are ended, and the `408` has `"killed": true` (`error` then says so) or `false` when they could not be ended, for example because the image has no `sh` or `grep`. They are found by the environment variable `GUINO_EXEC_ID`, so a child that clears its environment, overwrites it (some servers do, to change their process title) or changes its user escapes and is not reported. The WebSocket stream takes the same field and puts `killed` on its `error` message. A server that has the option lists `exec_kill_on_timeout` in its `features`.

Without the option the process itself is not ended and no longer keeps the sandbox from expiring. Do not let an HTTP client repeat a `408` on its own: the command would run twice. For work that takes longer than five minutes use a session.

Error responses:
- `400`: Invalid request (empty cmd)
- `404`: Sandbox not found
- `408`: The command did not end within its timeout
- `409`: Sandbox is not running

### Execute Command (WebSocket Streaming)

```
GET /api/v1/sandboxes/{id}/exec/stream
Upgrade: websocket
```

Connect via WebSocket, then send a JSON message:

```json
{
  "cmd": ["python3", "script.py"],
  "env": {},
  "workdir": "/tmp",
  "timeout": 60
}
```

Server streams messages:

```json
{"type": "stdout", "data": "output line\n"}
{"type": "stderr", "data": "error line\n"}
{"type": "exit", "data": "0"}
```

On error:
```json
{"type": "error", "data": "execution failed"}
```

The connection closes after the `exit` or `error` message. When the timeout passes, the last message is an `error`. If the command ended just before it, its last output has five seconds to be read; what is missing after that is said in a `stderr` message before the `exit`. Without a `timeout` a stream has no time limit.

---

## File Operations

All file paths are specified via the `path` query parameter. Paths must be absolute.

Writable locations (with default security config):
- `/tmp`
- `/home/sandbox`
- `/run`
- `/var/tmp`

### Read File

```
GET /api/v1/sandboxes/{id}/files?path=/tmp/hello.py
```

Response `200 OK`: Raw file content (Content-Type based on extension)

Errors:
- `400` — Missing path parameter
- `404` — Sandbox or file not found
- `409` — Sandbox is not running

### Write File

```
PUT /api/v1/sandboxes/{id}/files?path=/tmp/hello.py
Content-Type: application/octet-stream

print("Hello World!")
```

Request body is the raw file content. Parent directories are created automatically.

Response `200 OK`:
```json
{"success": true}
```

Errors:
- `400` — Missing path parameter
- `404` — Sandbox not found
- `409` — Sandbox is not running

### List Directory

```
GET /api/v1/sandboxes/{id}/files/list?path=/tmp
```

Response `200 OK`:
```json
[
  {
    "name": "hello.py",
    "path": "/tmp/hello.py",
    "size": 21,
    "mode": "-rw-r--r--",
    "mod_time": "2026-03-03T12:00:00Z",
    "is_dir": false
  },
  {
    "name": "data",
    "path": "/tmp/data",
    "size": 4096,
    "mode": "drwxr-xr-x",
    "mod_time": "2026-03-03T11:55:00Z",
    "is_dir": true
  }
]
```

### Get File Info

```
GET /api/v1/sandboxes/{id}/files/stat?path=/tmp/hello.py
```

Response `200 OK`: one entry with the fields of a directory listing

Error: `404` sandbox or file not found

### Create Directory

```
POST /api/v1/sandboxes/{id}/files/mkdir?path=/tmp/mydir
```

Creates the directory and all parent directories.

Response `200 OK`: `{"success": true}`

### Delete File or Directory

```
DELETE /api/v1/sandboxes/{id}/files?path=/tmp/hello.py
```

Recursively removes the file or directory.

Response `200 OK`: `{"success": true}`

### Upload File (Multipart)

```
POST /api/v1/sandboxes/{id}/files/upload?path=/tmp/uploaded.bin
Content-Type: multipart/form-data

--boundary
Content-Disposition: form-data; name="file"; filename="data.bin"
Content-Type: application/octet-stream

<binary data>
--boundary--
```

Max upload size: 100MB. An upload or download is cut after 15 minutes.

Response `200 OK`: `{"success": true}`

### Download File

```
GET /api/v1/sandboxes/{id}/files/download?path=/tmp/hello.py
```

Returns the file as a download with `Content-Disposition: attachment` header.

Response `200 OK`: Raw file content

---

## S3 Import/Export

Transfer files between sandboxes and S3-compatible storage (AWS S3, MinIO, etc.).

### Import from S3

```
POST /api/v1/sandboxes/{id}/files/s3-import
Content-Type: application/json
```

Request body:
```json
{
  "bucket": "my-bucket",
  "key": "data/input.csv",
  "dest_path": "/home/sandbox/input.csv",
  "access_key": "minioadmin",
  "secret_key": "minioadmin",
  "region": "us-east-1"
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `bucket` | string | yes | S3 bucket name |
| `key` | string | yes | S3 object key |
| `dest_path` | string | yes | Destination path inside sandbox |
| `endpoint` | string | no | S3 endpoint (falls back to server default) |
| `access_key` | string | no | Access key (falls back to server default) |
| `secret_key` | string | no | Secret key (falls back to server default) |
| `region` | string | no | AWS region (falls back to server default) |

Response `200 OK`:
```json
{
  "success": true,
  "bytes_downloaded": 1048576,
  "path": "/home/sandbox/input.csv"
}
```

Errors:
- `400` — Invalid request, path traversal detected, object exceeds 100MB limit, or blocked endpoint
- `404` — Sandbox not found
- `409` — Sandbox is not running

### Export to S3

```
POST /api/v1/sandboxes/{id}/files/s3-export
Content-Type: application/json
```

Request body:
```json
{
  "source_path": "/home/sandbox/output.csv",
  "bucket": "my-bucket",
  "key": "results/output.csv",
  "access_key": "minioadmin",
  "secret_key": "minioadmin"
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `source_path` | string | yes | File path inside sandbox |
| `bucket` | string | yes | S3 bucket name |
| `key` | string | yes | S3 object key |
| `endpoint` | string | no | S3 endpoint (falls back to server default) |
| `access_key` | string | no | Access key (falls back to server default) |
| `secret_key` | string | no | Secret key (falls back to server default) |
| `region` | string | no | AWS region (falls back to server default) |

Response `200 OK`:
```json
{
  "success": true,
  "bytes_uploaded": 2048,
  "s3_key": "results/output.csv"
}
```

Errors:
- `400` — Invalid request, path traversal detected, file exceeds 100MB limit, or blocked endpoint
- `404` — Sandbox not found
- `409` — Sandbox is not running

---

## Snapshots

Snapshots save the current state of a sandbox using `docker commit`. You can restore a snapshot to create a new sandbox in the same state.

> **Note:** Files stored in tmpfs mounts (`/tmp`, `/home/sandbox`, `/run`, `/var/tmp`) are **not preserved** in snapshots. Docker commit captures the container's writable layer, but tmpfs is stored in memory and not part of the layer. To persist files across snapshots, write them to a non-tmpfs path inside the container.

### Create Snapshot

```
POST /api/v1/sandboxes/{id}/snapshots
Content-Type: application/json
```

Request body:
```json
{
  "name": "after-setup"
}
```

Response `201 Created`:
```json
{
  "id": "snap_abc123",
  "sandbox_id": "d6jcj6a9qf76oti2r2sg",
  "name": "after-setup",
  "image_id": "sha256:...",
  "created_at": "2026-03-03T12:00:00Z",
  "size": 0
}
```

### List Snapshots

```
GET /api/v1/sandboxes/{id}/snapshots
```

Response `200 OK`:
```json
[
  {
    "id": "snap_abc123",
    "sandbox_id": "d6jcj6a9qf76oti2r2sg",
    "name": "after-setup",
    "image_id": "sha256:...",
    "created_at": "2026-03-03T12:00:00Z",
    "size": 0
  }
]
```

### Restore Snapshot

```
POST /api/v1/snapshots/{snapshotId}/restore
```

Creates a new sandbox from the snapshot image.

The new sandbox keeps the CPU, memory and PID limits, timeout, tmpfs mounts, working directory and `writable_rootfs` of the original; where the original had none, the server defaults apply. It gets the server's default network mode, or no network if the original had none or the default has become more open since. Guino labels, published ports, volumes, host binds, S3 settings, the `state` target, `keep` and `name` are not carried over. (Docker itself still shows the labels of the original on the new container, because a committed image keeps them.)

A snapshot without stored settings (taken by a version before this was recorded) is restored without network and with the server defaults for the rest, which limit it to 2 CPUs and 2 GiB unless you configure others. To choose other settings, create a sandbox with `"image": "den/snapshot:<snapshot id>"`.

> **Note:** Environment variables set at creation are part of the snapshot image and are present in the restored sandbox. Treat a snapshot as you treat the secrets its sandbox was given, and delete it when it is no longer needed.

Response `201 Created`: the new sandbox, in the same form as from a create. `404` when there is no such snapshot.

### Delete Snapshot

```
DELETE /api/v1/snapshots/{snapshotId}
```

Removes the snapshot image from Docker.

Response `204 No Content`

---

## Ports

### List Ports

```
GET /api/v1/sandboxes/{id}/ports
```

Response `200 OK`:
```json
[
  {
    "sandbox_port": 3000,
    "host_port": 49152,
    "protocol": "tcp"
  }
]
```

### Add / Remove Ports

```
POST   /api/v1/sandboxes/{id}/ports        → 501 Not Implemented
DELETE /api/v1/sandboxes/{id}/ports/{port} → 501 Not Implemented
```

Port mappings are **fixed at sandbox creation** via the `ports` field in the create
request. They are published **Docker-natively to `127.0.0.1` only, and only in
`network_mode=bridge`**: inert in `internal`, rejected in `none` (the default). There
is no runtime add/remove, so both mutation endpoints permanently return `501`.
To reach a port that was not published, use the sandbox proxy below.

---

## Sandbox Proxy

```
ANY /api/v1/sandboxes/{id}/proxy/{port}/{path...}
```

Forwards HTTP and WebSocket traffic to `{port}` on the sandbox's own address,
through the authenticated control plane. Nothing is published on the host, so any
port works at any time. The rest of the path and the query string are passed
through; `X-API-Key` and `Authorization` are stripped before the request reaches
the sandbox. Proxy traffic counts as sandbox activity for the idle timeout, and a
sandbox does not expire while a proxied request or WebSocket is open. A browser
WebSocket upgrade must come from one of `server.allowed_origins`, where an entry may
have one `*` (requests without an `Origin` header, such as SDKs and server-side
clients, are not checked).

| Status | Meaning |
|--------|---------|
| `400` | Invalid port, or the sandbox has no address (not running) |
| `403` | WebSocket upgrade from an origin that is not allowed |
| `404` | Sandbox not found |
| `502` | Nothing answered on that port |

The proxy dials the sandbox IP from the Guino process, so it needs Guino to run
next to the Docker bridge (native Linux, or inside the same VM as the daemon).
Proxied responses are content served by the sandbox on the API's origin: front it
with your own origin before showing it in a browser that also holds Guino state.

---

## Sessions

Long-lived shells, backed by tmux inside the sandbox. `exec` is one-shot; a session
keeps a server or a build running between calls. Names match
`^[A-Za-z0-9_-]{1,64}$`. Images without tmux answer `501`.

```
POST   /api/v1/sandboxes/{id}/sessions               {"name": "web"}      → 201
GET    /api/v1/sandboxes/{id}/sessions                                    → 200 ["web"]
POST   /api/v1/sandboxes/{id}/sessions/{name}/exec   {"command": "..."}   → 202
GET    /api/v1/sandboxes/{id}/sessions/{name}/logs?lines=500              → 200 {"name", "output"}
DELETE /api/v1/sandboxes/{id}/sessions/{name}                             → 204
```

`exec` types the command into the session and returns at once; read its output
back with `logs`. An unknown session is `404`, a duplicate name on create `409`.

---

## Statistics

### Sandbox Stats

```
GET /api/v1/sandboxes/{id}/stats
```

Response `200 OK`:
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

### System Stats

```
GET /api/v1/stats
```

Response `200 OK`:
```json
{
  "total_sandboxes": 5,
  "running_sandboxes": 3,
  "stopped_sandboxes": 2,
  "draining": false,
  "slots": 50,
  "count": 5,
  "creating": 0,
  "archiving": 0,
  "sandboxes": [
    {"id": "d2k5q1j6n3", "status": "running", "labels": {"project": "p1"}, "created_at": "2026-11-06T14:16:52Z", "leased_until": "2026-11-06T14:29:40Z", "last_leased_at": "2026-11-06T14:19:40Z", "last_activity": "2026-11-06T14:19:40Z"}
  ]
}
```

`count` is every container that exists (dropped only after its container is removed), `creating` the ones not yet started, `slots` is `max_sandboxes`.

A sandbox with `"stuck": true` is an archive that cannot succeed (its state is over `sandbox.state.max_bytes`). Guino does not retry it; it stays `archiving` and holds its slot. A controller draining the host settles it with `DELETE /api/v1/sandboxes/{id}`, which gives up the unsaved state.

---

### Resource Status

```
GET /api/v1/resources
```

Host memory, sandbox count and memory pressure. The fields are on the [REST page](docs/rest-api.md#resources).

---

## Error Responses

All errors follow a consistent format:

```json
{
  "error": "description of what went wrong",
  "code": "not_found"
}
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
| `400` | Bad request (invalid JSON, missing required fields) |
| `401` | Unauthorized (missing or invalid API key) |
| `404` | Resource not found (sandbox, snapshot, file) |
| `408` | Request timeout (exec exceeded timeout) |
| `409` | Conflict (sandbox is not running) |
| `413` | Payload too large (body > 1MB for JSON, > 100MB for uploads) |
| `422` | Unprocessable (host bind refused, sandbox image not present) |
| `429` | Too many requests (rate limit exceeded, or sandbox limit reached) |
| `500` | Internal server error |
| `501` | Not implemented (port mutation, sessions on an image without tmux) |
| `502` | Bad gateway (nothing answered on a proxied port) |
| `503` | Service unavailable (memory pressure too high, or Docker's disk nearly full on create, snapshot and restore) |

## Rate Limiting

Requests over the limit receive `429 Too Many Requests`.

Token bucket per client address. Default: 10 req/s with burst of 20. For connections from the
same machine the address is the last entry of `X-Forwarded-For`, else `X-Real-IP`, so a reverse
proxy there must set or append `X-Forwarded-For`. From any other address these headers are
ignored, and the clients of a reverse proxy on another machine or in a container share one limit.

Sandbox proxy traffic (`/sandboxes/{id}/proxy/...`) has its own bucket per client,
`server.rate_limit_proxy_rps` / `server.rate_limit_proxy_burst` (default 200 / 400),
because one preview page is dozens of asset requests. Set them to `0` to reuse the
control-plane limits.
