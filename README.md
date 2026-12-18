# AI Server Agent

AI Server Agent connects an authorized AI client to a Linux server through **MCP**. It lets the client inspect and edit projects, run commands and tests, debug applications, work with Git repositories, and investigate the server and its services.

Regular project work runs as the unprivileged `aiworker` account. Explicitly authorized host administration can use the separate **root-capable** executor. This is intended for a server you control, **not** as a sandbox for mutually untrusted users.

The Agent exposes its MCP tools directly to compatible AI clients.

## Requirements

- Ubuntu 22.04+ or Debian 11+ with `systemd`
- Linux `amd64`/`x86_64` or `arm64`/`aarch64`
- An authorized Linux host; production workloads require extra operator care because the Agent retains broad execution capabilities

Optional features such as browser automation and additional language debuggers may require separately installed tools. The Agent itself does not require Docker, a web server, a database, Node.js, Python, PHP, or control of ports 80/443. For Debian 11, arrange appropriate extended security maintenance or prefer Debian 12+.

## Install

Install the **latest published Stable**:

```bash
curl -fsSL https://raw.githubusercontent.com/ach1992/ai-server-agent/main/scripts/install-stable.sh | bash
```

To install a **specific historical published Stable** on a fresh host (not the latest; `v0.1.20` is an intentionally pinned example):

```bash
curl -fsSL https://raw.githubusercontent.com/ach1992/ai-server-agent/main/scripts/install-stable.sh | bash -s -- v0.1.20
```

Use the version-free command above for the latest Stable. See [Operations](docs/OPERATIONS.md#install-the-latest-stable-release) for selecting an eligible immutable version.

The short bootstrap URL intentionally uses the project's **reviewed, mutable `main` branch**; the installed version comes from an **immutable Stable Release**. The release installer is SHA-256-verified before its privileged execution and verified again in protected root staging. On supported systems, the bootstrap may run `sudo apt-get` to install missing `jq` and CA-certificate prerequisites *before* release verification. Review the bootstrap before running it. **Run it as shown, not through `sudo bash`.** The bootstrap is **fresh-install only**: it refuses an existing or partial Agent installation, even with an explicit version. For an installed Agent, use `sudo ai-server-agent-manage update`; see [Operations](docs/OPERATIONS.md) for credential-safe version rollback.

After installing, choose Agent-managed OpenAI Secure MCP Tunnel, public HTTPS with guided Cloudflare, local/private operation, your own TLS certificate, or **configure later**. The optional Tunnel mode preserves the authenticated loopback MCP endpoint and requires no inbound port. Deferring public connectivity does not make the core installation fail.

## Manage and connect

Open the interactive management console:

```bash
sudo ai-server-agent-manage
```

Useful commands:

```bash
sudo ai-server-agent-manage status
sudo ai-server-agent-manage runtime-show
sudo ai-server-agent-manage cleanup status
sudo ai-server-agent-manage update
sudo ai-server-agent-manage repair
```

Optional daily [host maintenance](docs/OPERATIONS.md#optional-development-host-maintenance) can reclaim stale development caches/build intermediates and explicitly released [managed scratch](docs/OPERATIONS.md#managed-disposable-work-resources) on compatible builds without changing project usage limits. It is disabled until explicitly enabled.

Use the [ChatGPT connection guide](docs/CONNECT_CHATGPT.md) to set up a custom MCP connection. The [operator guide](docs/OPERATIONS.md) covers authentication, connection modes, safe updates, service management, and uninstalling.

## What you can do

| Capability | Examples |
| --- | --- |
| Server operations | Run worker commands, request authorized root operations, inspect files and services |
| Local tools and structured execution | Direct executable/argv/stdin as worker or authorized root, including persistent programs; connect to independently installed MCP servers as worker when supported by the installed build ([tool contracts](docs/TOOL-REFERENCE.md#local-mcp-servers)) |
| Projects and Git | Discover repositories/worktrees, search and edit source safely, use Git CLI |
| Longer tasks | Run persistent jobs and bounded worker/root terminals. After a lost reply, [check the job and its effects](docs/TOOL-REFERENCE.md#persistent-jobs) before retrying. Compatible terminals support longer pastes and optional output waiting |
| Testing and browsers | Run tests, managed Browser sessions, isolated profiles, bounded screenshots and private traces when supported by the installed build |
| Disposable test environments | Discover and manage optional local Incus containers/VMs with verified identity and recoverable operations; Incus remains an optional host dependency |
| Protected service access | Keep service credentials private for Host, Guest, HTTP, SSH, SQL and Browser operations. The human owner can retrieve a stored ready secret from a local root terminal (see [Operations](docs/OPERATIONS.md#service-credentials-provisioning-and-operator-retrieval)); MCP credential records expose metadata, not secrets |
| Code intelligence | Use Go/gopls and optional language-aware analysis; compatible builds support [explicit native Cargo-aware Rust project analysis](docs/DEVELOPER-RUNTIME.md#rust-project-workflow-and-optional-tools) as worker, distinct from passive source inspection; supported SQL source navigation stays offline and never executes SQL |
| Debugging | Use Go/Delve and supported optional debuggers; check actual adapter readiness |
| File transfer | Transfer and inspect files in bounded, integrity-aware chunks |

Compatible optional language servers and debuggers can be selected/upgraded with verified root-owned resource profiles **once the installed Agent binary supports** the `optional-adapter` command; see [optional adapter provisioning and rollback](docs/OPERATIONS.md#optional-adapter-provisioning-and-version-changes). Ordinary OS-managed CLI tools keep their usual update path, and native ABI/protocol changes still need real compatibility testing. Stable versions through `v0.1.28` do not include this profile-selection command; verify the installed Agent rather than inferring capability from `main` or a published release.

Browser concurrency, private traces, opt-in Chromium OS sandbox, image fitting/region selection and staged JPEG windows, longer Terminal input/output waiting and offline SQL navigation depend on the **installed Agent build**; `main` may be ahead of the latest published Stable. Optional adapters and native file/image presentation also depend on the host and AI client. Check the [latest published Stable](https://github.com/ach1992/ai-server-agent/releases/latest), authenticated `agent_environment`, per-tool readiness and freshly discovered client tools. Merging source or publishing a Release does not upgrade an installed host or prove native client attachment rendering. See the [MCP tool reference](docs/TOOL-REFERENCE.md) for detailed boundaries.

## Server purpose: Development, Validation or Production

A supported Agent can describe its intended use as **Development** (build/debug), **Validation** (test/acceptance) or **Production** (live workloads; inspect first, request fresh consent for each change). These are **AI guidance, not enforced permission tiers**; all authorized tools remain accessible. The Production choice is available starting with Stable `v0.1.15` (not in `v0.1.14`). See [Environment profiles](docs/ENVIRONMENT-PROFILES.md) for setup and the approval limitation.

## Security

Treat a root-authorized connection as access to the underlying server. The Agent uses bearer authentication, approval and protected execution boundaries, but it does not make arbitrary root shell commands harmless. Keep credentials private and use dedicated hosts and appropriate operator controls. [Security policy](SECURITY.md).

## More information

Find the [latest published release](https://github.com/ach1992/ai-server-agent/releases), [installation and troubleshooting guide](docs/OPERATIONS.md), [ChatGPT setup guide](docs/CONNECT_CHATGPT.md), and [tool reference](docs/TOOL-REFERENCE.md).

Each concern has one primary source of truth:

| Need | Authoritative source |
| --- | --- |
| Durable product mission, accepted scope, non-goals and completion criteria | [PROJECT-SPEC](docs/PROJECT-SPEC.md) |
| Host architecture, security and lifecycle implementation | [ARCHITECTURE](docs/ARCHITECTURE.md) |
| Developer Runtime capability design and optional-adapter boundaries | [DEVELOPER-RUNTIME](docs/DEVELOPER-RUNTIME.md) |
| Reproducible acceptance, limitations and test procedures | [TESTING](docs/TESTING.md) |
| Repository conventions and AI contributor rules | [AGENTS](AGENTS.md) |
| Unresolved outcomes, active changes, validation and delivery | [open Issues](https://github.com/ach1992/ai-server-agent/issues?q=is%3Aissue+is%3Aopen), [PRs](https://github.com/ach1992/ai-server-agent/pulls), [CI](https://github.com/ach1992/ai-server-agent/actions) and [Releases](https://github.com/ach1992/ai-server-agent/releases) |

Closed Issues and historical PRs are evidence, not instructions to redo the work. Owner-parked ideas are **not** authorized implementation work until explicitly activated.

## License

AI Server Agent is licensed under the [GNU Affero General Public License v3.0 only](LICENSE) (`AGPL-3.0-only`).

Effective upon this licensing transition, AGPL-3.0-only is the official licensing policy for all versions of AI Server Agent, including historical versions, to the extent permitted by applicable law and previously granted license rights.

Copyright (c) 2026 ACh.

Third-party components retain their respective licenses. Corresponding source and build scripts for official releases are available from their exact [release tags](https://github.com/ach1992/ai-server-agent/tags).
