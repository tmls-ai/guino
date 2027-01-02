---
title: API 参考
---

# API 参考

S3/MinIO 示例要求运维者在服务端设置 `s3.endpoint` 和 `s3.allow_internal_endpoint: true`（仅在可信的私有端点需要此选项），并提供有效凭据。请求中应省略 `endpoint`，继承服务端端点；启用此例外后不允许逐请求覆盖端点。

[English](../api-reference.md) | **中文**

所有端点位于 `/api/v1/` 路径下。除特别说明外，响应格式均为 JSON。

## 认证

启用认证后，需在请求中包含 API 密钥头：

```
X-API-Key: your-secret-key
```

未认证请求返回 `401 Unauthorized`。

## 健康检查与版本

### 健康检查

```
GET /api/v1/health
```

响应 `200 OK`：
```json
{"status": "ok"}
```

### 版本信息

```
GET /api/v1/version
```

响应 `200 OK`：
```json
{
  "version": "0.0.2",
  "commit": "abc1234",
  "build_date": "2026-03-03T00:00:00Z"
}
```

---

## 沙箱

### 创建沙箱

```
POST /api/v1/sandboxes
Content-Type: application/json
```

请求体：
```json
{
  "image": "ubuntu:24.04",
  "env": {"MY_VAR": "value"},
  "workdir": "/home/sandbox",
  "timeout": 1800,
  "cpu": 1000000000,
  "memory": 536870912,
  "ports": [
    {"sandbox_port": 3000, "host_port": 3000, "protocol": "tcp"}
  ]
}
```

| 字段 | 类型 | 默认值 | 描述 |
|------|------|--------|------|
| `image` | string | `guino/default:latest` | 使用的 Docker 镜像 |
| `env` | object | `{}` | 环境变量 |
| `workdir` | string | `""` | 工作目录 |
| `timeout` | int | `1800` | 自动过期时间（秒，默认 30 分钟） |
| `cpu` | int | `0` | CPU 限制，NanoCPU（1核 = 1e9）；`0` 使用 `sandbox.default_cpu`（2 核） |
| `memory` | int | `0` | 内存限制，字节；`0` 使用 `sandbox.default_memory`（2 GiB） |
| `ports` | array | `[]` | 端口映射（两个端口均为 1 到 65535） |

响应 `201 Created`：
```json
{
  "id": "d6jcj6a9qf76oti2r2sg",
  "image": "ubuntu:24.04",
  "status": "running",
  "created_at": "2026-03-03T11:44:25.809Z",
  "expires_at": "2026-03-03T12:14:25.809Z"
}
```

错误响应：
- `400` — 请求体无效
- `429`：超出速率限制，或已达到沙箱数量上限
- `503`：主机内存压力过高，或 Docker 所在磁盘的可用空间不足 1 GiB

### 保留沙箱

创建时传入 `"keep": true` 和 `name`，沙箱就只会被 `DELETE` 移除：

```json
{"image": "my-image", "writable_rootfs": true, "keep": true, "name": "shop"}
```

- 空闲时停止而不销毁：超过 `timeout` 后，未设置时为 24 小时后。下一次命令或文件调用会重新启动它。文件会保留；正在运行的程序和 tmpfs 挂载（默认 `/tmp`、`/home/sandbox`、`/run`、`/var/tmp`）中的内容不会保留。
- 停止或更新 Guino 不会影响它。
- `name` 为 1 到 63 个字母、数字、`.`、`_`、`-`，以字母或数字开头，在服务器上唯一；重复时返回 `409` 和 `"code": "name_taken"`。只有 `name` 没有 `keep` 时返回 `400`。
- 如果容器被其他程序移除，`status` 为 `missing`，命令返回 `409` 和 `"code": "container_missing"`，记录保留到 `DELETE`。
- 不能与 `state` 或 S3 `hooks` 模式同时使用。

**不要在该主机上运行 `docker container prune` 或 `docker system prune`：** 它们会删除已停止的容器及其中的文件。

退回到不支持 `keep` 的 Guino 版本会丢失这些沙箱：旧版本不认识该设置，会在下次停止时销毁它们。

### 列出沙箱

```
GET /api/v1/sandboxes[?label=key=value]
```

`label` 可以重复；只列出带有全部所给标签的沙箱。第一个 `=` 分隔键和值。不含 `=` 或键为空的 `label` 返回 `400`。支持该过滤的服务器在 `features` 中包含 `label_filter`。

响应 `200 OK`：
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

### 获取沙箱

```
GET /api/v1/sandboxes/{id}
```

响应 `200 OK`：返回沙箱详情 JSON

错误：`404` — 沙箱未找到

### 停止沙箱

```
POST /api/v1/sandboxes/{id}/stop
```

停止容器但不移除。沙箱可查看但不能执行操作；保留沙箱除外，下一次命令或文件调用会重新启动它。

响应 `200 OK`：
```json
{"status": "stopped"}
```

### 销毁沙箱

```
DELETE /api/v1/sandboxes/{id}
```

停止并移除容器及所有关联状态。

响应 `204 No Content`

---

## 命令执行

### 同步执行

```
POST /api/v1/sandboxes/{id}/exec
Content-Type: application/json
```

请求体：
```json
{
  "cmd": ["python3", "-c", "print('hello')"],
  "env": {"KEY": "value"},
  "workdir": "/tmp",
  "timeout": 30
}
```

| 字段 | 类型 | 默认值 | 描述 |
|------|------|--------|------|
| `cmd` | string[] | **必填** | 命令及参数 |
| `env` | object | `{}` | 附加环境变量 |
| `workdir` | string | `""` | 沙箱内的工作目录 |
| `timeout` | int | `300` | 超时时间（秒，最大 300） |
| `kill_on_timeout` | bool | `false` | 超时或调用方断开时结束沙箱内的命令 |

响应 `200 OK`：
```json
{
  "exit_code": 0,
  "stdout": "hello\n",
  "stderr": ""
}
```

错误响应：
- `400` — 无效请求（空命令）
- `404` — 沙箱未找到
- `408`：命令未在超时时间内结束。响应包含 `error`、`"code": "exec_timeout"` 以及此前的 `stdout` 和 `stderr`。进程可能仍在沙箱中运行，请勿让 HTTP 客户端自动重试
- `409` — 沙箱未在运行

设置 `"kill_on_timeout": true`（默认 `false`）后，超时或调用方断开时会结束命令及其子进程，`408` 响应带有 `"killed": true` 或 `false`（例如镜像没有 `sh` 或 `grep` 时无法结束）。进程通过环境变量 `GUINO_EXEC_ID` 查找，因此清空或覆盖自身环境（例如修改进程标题的服务）或切换用户的子进程会漏掉，且不会被报告。WebSocket 流式执行接受同一字段，并在 `error` 消息上带 `killed`。支持该选项的服务器在 `features` 中包含 `exec_kill_on_timeout`。

两个输出流合计最多保留 16 MiB。超出时命令仍会运行至结束，响应包含输出的开头部分、`"truncated": true`，并在 `stderr` 末尾附上一行说明。

### WebSocket 流式执行

```
GET /api/v1/sandboxes/{id}/exec/stream
Upgrade: websocket
```

通过 WebSocket 连接后发送 JSON 消息：

```json
{"cmd": ["python3", "script.py"], "timeout": 60}
```

服务器流式返回：
```json
{"type": "stdout", "data": "输出行\n"}
{"type": "stderr", "data": "错误行\n"}
{"type": "exit", "data": "0"}
```

超时后，最后一条消息的类型为 `error`。

---

## 文件操作

通过 `path` 查询参数指定文件路径。路径必须为绝对路径。

可写位置（默认安全配置下）：`/tmp`、`/home/sandbox`、`/run`、`/var/tmp`

### 读取文件

```
GET /api/v1/sandboxes/{id}/files?path=/tmp/hello.py
```

响应 `200 OK`：原始文件内容

### 写入文件

```
PUT /api/v1/sandboxes/{id}/files?path=/tmp/hello.py

print("Hello World!")
```

请求体为原始文件内容。父目录自动创建。

响应 `200 OK`：
```json
{"success": true}
```

### 列出目录

```
GET /api/v1/sandboxes/{id}/files/list?path=/tmp
```

响应 `200 OK`：
```json
[
  {"name": "hello.py", "path": "/tmp/hello.py", "size": 21, "mode": "-rw-r--r--", "is_dir": false},
  {"name": "data", "path": "/tmp/data", "size": 4096, "mode": "drwxr-xr-x", "is_dir": true}
]
```

### 创建目录

```
POST /api/v1/sandboxes/{id}/files/mkdir?path=/tmp/mydir
```

响应 `200 OK`: `{"success": true}`

### 删除文件或目录

```
DELETE /api/v1/sandboxes/{id}/files?path=/tmp/hello.py
```

响应 `200 OK`: `{"success": true}`

### 上传文件（Multipart）

```
POST /api/v1/sandboxes/{id}/files/upload?path=/tmp/uploaded.bin
Content-Type: multipart/form-data
```

最大上传大小：100MB

响应 `200 OK`: `{"success": true}`

### 下载文件

```
GET /api/v1/sandboxes/{id}/files/download?path=/tmp/hello.py
```

返回带 `Content-Disposition: attachment` 头的文件内容。

---

## 快照

> **注意：** 存储在 tmpfs 挂载点（`/tmp`、`/home/sandbox`、`/run`、`/var/tmp`）中的文件**不会被保留**在快照中。Docker commit 捕获容器的可写层，但 tmpfs 存储在内存中，不属于该层。要在快照间持久化文件，请将其写入容器内的非 tmpfs 路径。

### 创建快照

```
POST /api/v1/sandboxes/{id}/snapshots
Content-Type: application/json
```

请求体：
```json
{"name": "安装依赖后"}
```

响应 `201 Created`：返回快照 ID 和元数据

### 列出快照

```
GET /api/v1/sandboxes/{id}/snapshots
```

### 恢复快照

```
POST /api/v1/snapshots/{snapshotId}/restore
```

从快照镜像创建新沙箱。新沙箱保留原沙箱的 CPU/内存/PID 限制、超时、tmpfs 挂载、工作目录和 `writable_rootfs`，且网络不会比原沙箱更开放；标签、端口、卷、主机绑定、S3 设置、`state`、`keep` 和 `name` 不会保留。原沙箱未设置的项使用服务器默认值。

没有保存设置的旧快照将以服务器默认值恢复（除非另行配置，否则限制为 2 核 CPU 和 2 GiB 内存），且没有网络。如需其他设置，请使用 `"image": "den/snapshot:<快照 ID>"` 创建沙箱。

> **注意：** 创建时传入的环境变量会保存在快照镜像中。请像对待其中的密钥一样对待快照，不再需要时请将其删除。

响应 `201 Created`：返回新沙箱信息

### 删除快照

```
DELETE /api/v1/snapshots/{snapshotId}
```

响应 `204 No Content`

---

## 端口

### 列出端口

```
GET /api/v1/sandboxes/{id}/ports
```

### 新增 / 删除端口

```
POST   /api/v1/sandboxes/{id}/ports        → 501 Not Implemented
DELETE /api/v1/sandboxes/{id}/ports/{port} → 501 Not Implemented
```

端口映射在**创建沙箱时固定**（创建请求的 `ports` 字段），由 Docker 原生发布，
**仅绑定到 `127.0.0.1`，且仅在 `network_mode=bridge` 下生效** —— 在 `internal`
下惰性，在 `none`（默认）下被拒绝。没有用户态转发器，也不支持运行时增删，
因此两个变更端点永久返回 `501`。

---

## 统计信息

### 沙箱统计

```
GET /api/v1/sandboxes/{id}/stats
```

响应 `200 OK`：
```json
{
  "cpu_percent": 2.5,
  "memory_usage": 15728640,
  "memory_limit": 536870912,
  "pid_count": 3
}
```

### 系统统计

```
GET /api/v1/stats
```

响应 `200 OK`：
```json
{
  "total_sandboxes": 5,
  "running_sandboxes": 3,
  "stopped_sandboxes": 2
}
```

---

## 其他端点

以下端点的请求字段和响应见[英文 API 参考](../api-reference.md)。

```
POST   /api/v1/sandboxes/{id}/start                → 启动已停止的沙箱
POST   /api/v1/sandboxes/{id}/lease                → 在 ttl_seconds 秒内不因空闲被回收
POST   /api/v1/sandboxes/{id}/archive              → 保存状态并移除沙箱
POST   /api/v1/drain                               → 此主机不再接受新沙箱
GET    /api/v1/sandboxes/{id}/files/stat           → 获取文件信息
POST   /api/v1/sandboxes/{id}/files/s3-import      → 从 S3 导入文件
POST   /api/v1/sandboxes/{id}/files/s3-export      → 导出文件到 S3
POST   /api/v1/sandboxes/{id}/sessions             → 创建会话
GET    /api/v1/sandboxes/{id}/sessions             → 列出会话
POST   /api/v1/sandboxes/{id}/sessions/{name}/exec → 在会话中执行命令
GET    /api/v1/sandboxes/{id}/sessions/{name}/logs → 读取会话日志
DELETE /api/v1/sandboxes/{id}/sessions/{name}      → 删除会话
GET    /api/v1/resources                           → 主机内存与压力
```

---

## 错误响应

所有错误遵循统一格式：

```json
{"error": "错误描述", "code": "not_found"}
```

部分错误还带有 `code`：一个简短且稳定的名称，供程序判断；`error` 中的文字是给人看的。没有对应名称的错误（认证、速率限制、内部错误）不带 `code`。

| `code` | 状态码 | 含义 |
|--------|--------|------|
| `invalid_input` | `400`、`422` | 请求有误，或主机目录挂载被拒绝 |
| `not_found` | `404` | 沙箱、快照、会话或文件不存在 |
| `not_running` | `409` | 沙箱未在运行 |
| `upload_failed` | `502` | 使用 S3 `hooks` 模式停止沙箱时文件上传失败，沙箱未被停止 |
| `container_missing` | `409` | 保留沙箱的容器已不存在 |
| `busy` | `409` | 沙箱正在执行另一项操作，请重试 |
| `archiving` | `409` | 沙箱正在归档，不会再运行 |
| `in_use` | `409` | 沙箱有租约或正在执行操作，因此未归档 |
| `no_state` | `409` | 创建沙箱时未指定归档位置 |
| `name_taken` | `409` | 已有同名沙箱 |
| `draining` | `409` | 主机不再接收新沙箱 |
| `sandbox_limit` | `429` | 已达到沙箱数量上限 |
| `memory_pressure` | `503` | 主机内存不足 |
| `disk_full` | `503` | Docker 所在磁盘将满 |
| `image_missing` | `422` | 主机上没有该沙箱镜像 |
| `exec_timeout` | `408` | 命令未在超时时间内结束 |
| `restore_key_not_found` | `422` | `restore_key` 下没有已保存的状态 |

| 状态码 | 含义 |
|--------|------|
| `400` | 请求错误 |
| `401` | 未认证 |
| `404` | 资源未找到 |
| `408` | 请求超时 |
| `409` | 冲突（沙箱未运行） |
| `413` | 请求体过大 |
| `429` | 请求过多（超出速率限制，或已达到沙箱数量上限） |
| `500` | 服务器内部错误 |
| `503` | 服务不可用（内存压力过高，或 Docker 所在磁盘将满） |
