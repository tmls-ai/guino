# Security

Guino is for local development and self-hosted deployments with a trusted operator. It executes code inside Docker containers, which share the host kernel. Container isolation is not a universal boundary for hostile tenants, even when networking is disabled.

## Runtime controls

- All Linux capabilities are dropped, then `NET_BIND_SERVICE`, `CHOWN`, `SETUID`, `SETGID`, `DAC_OVERRIDE` and `FOWNER` are added back.
- Root filesystems are read-only by default; writable tmpfs, volumes and explicit writable-root options change that surface.
- `no-new-privileges` and a default PID limit of 256 are applied.
- Container logs are limited and a nearly full disk refuses new sandboxes, but there is no disk limit per sandbox. See [Logs and Disk Space](configuration.md#logs-and-disk-space).
- A sandbox gets 2 CPUs and 2 GiB of memory unless the request or the server sets other limits. Many sandboxes together can still use all of the host; choose limits for your workload.
- File operations validate paths. The S3 client rejects internal targets by default and pins endpoint addresses against DNS rebinding.

## Trust and networking

A process with access to the Docker socket controls the Docker host. Only trusted users should operate Guino or access its API. API keys are operator credentials, not per-tenant isolation or fine-grained authorization. Do not inject host secrets or mount sensitive host paths into sandboxes.

`internal` still permits reaching the bridge gateway, embedded DNS and host services. `bridge` has unfiltered outbound access and requires an explicit opt-in, unless the opt-in `desktop` egress profile is installed in a dedicated sandbox VM, which drops private, link-local, loopback and metadata ranges and Guino's own port. `none` disables external networking (container loopback remains); it does not remove kernel, filesystem or resource exhaustion risks.

By default the API binds `127.0.0.1`, authentication is off and sandboxes get no network (`none`). Startup guards refuse unsafe combinations when you open either setting. Enable authentication and TLS before sharing an endpoint. Health, version and dashboard static content remain unauthenticated even with API authentication enabled. The dashboard then asks for an API key and keeps it in the session storage of that browser tab. The sandbox proxy is authenticated like the rest of the API, but what it returns is sandbox-controlled content on the API origin. Host binds are off by default and limited to configured roots.

## Further details

[Configuration](configuration.md) covers the network policy, bind guard, Docker platform classifier, S3 SSRF protections and dangerous overrides. [Self-hosting](self-hosting.md) explains state ownership and operations. The repository's [SECURITY.md](../../SECURITY.md) preserves the full platform matrix, threat model and vulnerability-reporting policy.
