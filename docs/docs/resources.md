# Resource Management

Guino tracks host memory pressure and can throttle containers as pressure rises. See [Configuration](configuration.md) for every setting and environment variable.

| Setting | Default | Meaning |
|---------|---------|---------|
| `sandbox.default_cpu` | `2000000000` | CPU limit of a sandbox that sets none, in NanoCPUs: 2 cores, or 1 on a host with one. `0` means no limit |
| `sandbox.default_memory` | `2147483648` | Memory limit of a sandbox that sets none, in bytes: 2 GiB. `0` means no limit |
| `sandbox.default_pid_limit` | `256` | Per-container process limit |
| `sandbox.max_sandboxes` | `100` | Maximum managed sandboxes |
| `resource.overcommit_ratio` | `10.0` | Scheduling overcommit ratio |
| `resource.monitor_interval` | `5s` | Host memory sampling interval |
| `resource.enable_auto_throttle` | `true` | Lower each sandbox's soft limit (`memory.high`) under pressure (Linux only) |

### Changing the limits

For one sandbox, send `cpu` and `memory` in the create request (`guino create --cpu 4000000000 --memory 8589934592` for 4 cores and 8 GiB). A request cannot ask for more CPUs than the host has; `0` or no value uses the server default. If Docker runs on another machine with a single CPU, set `sandbox.default_cpu` to `1000000000`: Guino counts the CPUs of its own machine.

For every new sandbox, set the server defaults:

```yaml
sandbox:
  default_cpu: 4000000000      # 4 cores; 0 = no limit
  default_memory: 8589934592   # 8 GiB; 0 = no limit
```

The environment variables are `GUINO_SANDBOX__DEFAULT_CPU` and `GUINO_SANDBOX__DEFAULT_MEMORY`. A process that goes over the memory limit is ended by the kernel, usually with exit code 137. Files in tmpfs mounts such as `/tmp` count as memory. Existing sandboxes keep the limits they were created with.

The quickstart sets a one-core quota and 512 MiB memory limit. Do not assume default resource sharing guarantees a particular number of active workloads or prevents host OOM events.

Pressure is classified as Normal, Warning, High, Critical and Emergency with hysteresis. Critical/Emergency pressure rejects new sandboxes with HTTP 503. Pressure throttling supplements explicit limits and does not reserve dedicated memory for each sandbox.

### Pressure throttling

At High pressure and above, Guino divides 80% of free host memory across the running sandboxes and writes that share to each container's cgroup v2 `memory.high`. `memory.high` is a soft limit: the kernel reclaims memory and slows the workload, but does not kill it. When pressure falls back to Normal or Warning, Guino sets `memory.high` back to `max`.

Throttling never changes a sandbox's hard limit (`memory`, which becomes `HostConfig.Memory` and cgroup `memory.max`):

- `memory.high` never goes above the memory the sandbox requested. A sandbox created with `memory: 5 GiB` keeps its 5 GiB cap.
- The configured floor (`resource.min_memory_floor`) never raises `memory.high` above that request.
- Removing the throttle resets only `memory.high`. The requested hard limit stays.

Throttling needs a writable cgroup v2 `memory.high`. Where it is not available, Guino logs one warning and skips throttling for the life of the process. Admission control (HTTP 503 at Critical pressure) still applies. This is the case:

- on macOS with Docker Desktop, where containers run in a VM that Guino cannot reach and the Docker API offers only the hard limit,
- on Linux with cgroup v1, rootless Docker, or Guino in a container without a writable `/sys/fs/cgroup`.

Earlier versions lowered the hard limit in these cases. That turned the throttle into an OOM kill of a workload that was inside its own request.

Read `GET /api/v1/resources` for host pressure and resource status. Per-sandbox metrics are available through the API; CLI `guino stats` currently reports sandbox counts.
