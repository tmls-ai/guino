# Installation

Guino currently installs from this source checkout. Published Guino binaries, npm/PyPI packages, Homebrew and an installation domain are pending. See [Compatibility and upgrades](../migration.md) for release status and supported settings.

## Requirements

- Go **1.27.5 or newer**, as declared in `go.mod`.
- A running Docker daemon with Linux container support and access to its socket.
- Internet access for initial Go dependencies and image downloads, or an existing offline cache.

Guino does not need a cloud account. Docker Desktop or another local Linux VM supplies the Linux container host on macOS. Docker topology affects networking; read the [security guide](security.md).

## Build from this checkout

```bash
go build -o bin/guino ./cmd/guino
./bin/guino version
```

A direct source build reports a development version unless release metadata is supplied. `make build` also builds `bin/guino`. Keep the absolute path to this binary for MCP clients, whose working directory and PATH may differ from your shell.

## Prepare a sandbox image

For the quickstart:

```bash
docker pull ubuntu:24.04
```

The optional default image includes development tools:

```bash
docker build -t guino/default:latest images/default/
```

`guino/default:latest` is built locally. A released Guino uses the image published with it instead, `ghcr.io/tmls-ai/guino/default` with its own version as the tag; `docker pull` it once. Existing installations may keep an explicit `sandbox.default_image` setting. For offline operation, build or pull every required image before disconnecting.

To see whether this machine is ready, run `./bin/guino doctor`. It only reads, and names one next step for whatever is missing ([CLI reference](cli.md)).

Continue with [Quick Start](quick-start.md), [MCP setup](mcp.md) or the [self-hosting guide](self-hosting.md) for persistent state, authentication and Docker access.
