# Self-hosting

Guino runs entirely on infrastructure you control. Start with [Quick Start](quick-start.md) for a trusted local evaluation, then review the complete [Configuration](configuration.md) and [Security](security.md) guides.

## Configuration and authentication

Use a dedicated configuration file with an absolute `store.path`. Bind the API deliberately, enable `auth.enabled` with non-empty API keys before sharing it, and use TLS or a trusted TLS reverse proxy. API clients use `GUINO_API_KEY`; server keys are configured in `auth.api_keys`. Those settings serve different purposes.

The default bind is `127.0.0.1`, default auth is off and default networking is `none`. To serve other machines set `server.host` (for example `0.0.0.0`, also needed inside a container) and enable auth; for ports or the port proxy set `runtime.default_network_mode`. The bind guard refuses unsafe exposure. Do not turn on `allow_unsafe_bind` merely to make startup succeed. `internal` still reaches host services; `none` is the network-free option. Bridge mode requires `allow_unsafe_bridge` because it permits unfiltered egress.

## Runtime ownership and backups

One Guino process must own a database and its Docker resources. Do not run multiple API servers, MCP servers or other runtime processes against those resources simultaneously. A different database alone does not isolate shared container ownership labels. Separate hosts/daemons are the straightforward way to isolate independent runtime instances.

Preserve the store file, Docker volumes and snapshot images when upgrading. `den.db`, `den-net`, `den.*` labels, and existing snapshot/volume prefixes are persisted runtime identifiers. Stop the runtime before making a consistent file backup; use Docker-aware backups for volume data and image snapshots. A database copy alone does not back up container data.

Graceful API server shutdown destroys all sandboxes, except [kept sandboxes](../api-reference.md#kept-sandboxes) and those with a `state` target, which stay as they are and are restored by the next start. Tmpfs data is temporary. Abrupt shutdown may leave resources for startup reconciliation; the expiry loop needs a running engine. Keep important artifacts in backed-up volumes or export them explicitly.

At start Guino logs a warning with the names of sandbox containers that are not in its store, for example after a crash in the middle of a create. It removes none. First check that `store.path` names the store you mean: it is relative to the working directory by default, and with a wrong one every sandbox you have is in that list. Another Guino on the same Docker may own them too. Remove one that nobody owns, with its files and its unnamed volumes, by `docker rm -f -v <name>`. Destroying a sandbox also removes the unnamed volumes that its image declares; named volumes stay. Older versions left those unnamed volumes behind: `docker volume ls -f dangling=true` lists every volume without a container. That includes named `den-` volumes, which may hold data of destroyed sandboxes, and volumes of other programs, so do not remove the whole list.

## On a server with live services

Sandboxes share the kernel, disk and network of their host. If that host also runs services that matter, put Guino into a [virtual machine of its own](walled-machine.md), which one script makes.

## Docker topology

Guino uses the Docker client environment, including `DOCKER_HOST`; `runtime.docker_host` has no effect. A remote or socket-proxied daemon changes where containers and loopback-published ports live. A locally named socket does not prove that the daemon shares your host kernel. Do not set the co-residency override for Docker Desktop, a VM or a remote daemon.

## Capacity and monitoring

Set explicit CPU, memory, PID and sandbox-count limits for your machine. Monitor `GET /api/v1/resources`, container metrics, disk usage and logs. Memory pressure throttling does not guarantee that arbitrary overcommit is safe. See [Resource Management](resources.md).

S3 is optional. Internal S3/MinIO endpoints require the narrow `s3.allow_internal_endpoint` opt-in; it does not provide a general sandbox egress firewall. Protect keys, limit bucket access and verify backups separately.
