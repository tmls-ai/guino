# Compatibility and upgrades

Guino 0.1.x accepts legacy configuration and SDK aliases so existing installations
can upgrade without disconnecting their data. Use Guino names for new code and
consult the mappings below when upgrading an existing setup.

## Compatibility through Guino 0.1.x

| Previous identifier | Guino | Transition |
| --- | --- | --- |
| `den` binary | `guino` | Build and install the new binary; the old executable is not overwritten. |
| `den.yaml` | `guino.yaml` | Guino discovers `guino.yaml` first; falls back to `den.yaml` with a stderr warning. Explicit `--config` still works. |
| `DEN_*` settings | `GUINO_*` settings | Legacy names remain readable; matching Guino names take precedence, including explicitly empty values. |
| `github.com/us/den` | `github.com/tmls-ai/guino` | Update Go module and import paths in new code. Historical tags remain unchanged. |
| `@us4/den` | `@tmls-ai/guino` | Source-install the renamed SDK until its first package publication. `Guino` is primary; `Den` remains an alias. |
| `den-sdk`, `import den` | `guino`, `import guino` | The Python distribution and primary import become `guino`; compatibility imports remain available. |
| `den/default:latest` | `guino/default:latest` | Build with `make docker-image`, or explicitly configure an image already present locally. |

Persisted runtime identifiers retain their existing spellings: `den.db`,
`den-net`, `den.*` Docker labels, existing container and volume prefixes, and
snapshot image references. Renaming these would disconnect existing resources
from their metadata. Do not bulk-rename them. Stop the previous runtime before opening its database
with Guino, back up the database and volumes, and retain the old binary for rollback.
Each runtime needs exclusive ownership of its database and managed Docker
resources. Do not run the previous runtime, `serve` or multiple MCP processes
against those resources concurrently. A second database alone does not isolate
Docker ownership.

## Closed defaults

A server with no settings now listens on `127.0.0.1` only (was `0.0.0.0`) and
gives sandboxes no network (`none`, was `internal`). `guino serve` says so at
start when a setting is absent. Explicit values behave as before.

Setups that use ports, the port proxy, sandbox networking or calls from other
machines (including Guino inside a container) need these two settings:

```yaml
server:
  host: "0.0.0.0"                  # other machines; enable auth
runtime:
  default_network_mode: "internal" # or "bridge" for published ports and egress
```

`bridge` also needs `runtime.allow_unsafe_bridge: true`. Existing sandboxes keep
the network mode they were created with. Without a network setting, a create
request with `ports` is now refused, and a snapshot of an `internal` or `bridge`
sandbox is restored without network.

## Snapshots taken by an earlier build

Snapshots now store the settings of their sandbox, and a restore applies them.
A snapshot taken before this has none: it is restored without network and with
the server defaults, which set no CPU or memory limit unless you configure one.
To choose the settings, create a sandbox from its image,
`den/snapshot:<snapshot id>`. Restored sandboxes now expire like any other
sandbox. Sandboxes restored by an earlier build do not have the settings of
their original and do not expire. Copy out any work you need from them first,
then destroy them; a new snapshot of one has no settings either.

## Container logs and disk space

New containers get a log limit of two files of 10 MB when Docker uses the
`json-file` driver. It replaces a `max-size` in Docker's own configuration.
Existing containers keep their logs as they are until they are replaced.

Creating, snapshotting and restoring now answer `503` when less than 1 GiB is
free on Docker's disk. See
[Logs and Disk Space](docs/configuration.md#logs-and-disk-space).

## SDK compatibility

TypeScript and Python retain `Den` and `DenError` as exact aliases of `Guino`
and `GuinoError` through 0.1.x, including TypeScript `instanceof` checks. Prefer
the Guino names in new code.

Python also supports the compatibility imports `den`, `den.client`,
`den.exceptions`, `den.sandbox` and `den.types`. Uninstall `den-sdk` before
installing Guino in the same Python environment: both distributions provide
the `den` package and must not manage those files simultaneously.

## First Guino release

`v0.1.0` is the intended first Guino release. Packages, binaries, Homebrew and an
installation domain remain pending. Follow the source-build instructions in the
[README](../README.md) today.

The new release workflows require the repository variable
`GUINO_RELEASES_ENABLED=true`. **That variable cannot guard old workflow files
stored in historical tags.** Before importing any original refs, disable GitHub
Actions for the destination repository and withhold publishing credentials.
Verify no inherited workflow runs were queued, then re-enable Actions only after
the reviewed Guino tree is the default branch. Do not rewrite old tags to change
their workflows.

Guino publication runs through the release-please reusable workflow or a manual
dispatch for an exact tag, not a second tag-push trigger. The release guard
rejects legacy source trees and mismatched SDK versions.

Before enabling publication:

1. Review the final diff, compatibility tests and full CI results, including the
   native Linux Docker network/security proof. A macOS Docker run cannot prove it.
2. Verify registry ownership and access without adding publishing credentials
   to Actions yet. Verify GHCR
   permissions, repository metadata, private vulnerability reporting and required
   checks/branch protection. Add `good first issue` and `help wanted` labels if
   absent. These are repository settings, not effects of local files.
3. Configure npm/PyPI credentials and the release token only after the preceding
   checks pass. Review the release PR and run the release
   workflow for its exact Guino tag.
   The first release is `v0.1.0`; remove the temporary `release-as` override after
   it ships. Release-please updates the root release manifest and changelog;
   maintainers must update the TypeScript package version, Python project version
   and `guino.__version__`, both SDK lockfiles, and the MCP advertised version in
   the release PR. The release guard checks the package versions before publishing.
4. Test the released installer, archive checksums, SDK packages and image from a
   fresh environment before announcing availability.

Preserve existing license and copyright notices when distributing Guino. The
runtime license is [AGPL-3.0](../LICENSE); SDK manifests declare MIT.
