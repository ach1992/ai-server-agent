# Architecture

**Authority:** [PROJECT-SPEC.md](PROJECT-SPEC.md) defines Owner-approved product intent and non-goals. This document owns concrete host/process/trust/lifecycle design. [DEVELOPER-RUNTIME.md](DEVELOPER-RUNTIME.md) owns developer capability composition; the [README](../README.md) is user-facing usage/navigation, not a parallel product specification.

## 1. Supported release target

The supported stable release target is **Ubuntu 22.04+ and Debian 11+ on amd64/x86_64 and arm64/aarch64** with systemd on authorized Linux hosts. Development/Validation are the normal engineering uses; Production is an advisory environment purpose, not a different binary, separate access tier or proof of compatibility with every live workload. Current `main` follows the same platform policy. The identity of the latest immutable release is intentionally not hard-coded in this architecture document; GitHub Releases is authoritative, with README carrying the supported stable install command.

Platform compatibility is intentionally small and explicit: `install.sh` owns runtime distro/version validation and architecture normalization; the standalone stable bootstrap mirrors only the minimum distro policy needed before it can safely install `jq`; `scripts/release-arches.txt` owns the release artifact architecture list; CI asserts those boundaries stay aligned. New supported platforms should extend those policy/list/test boundaries rather than introduce parallel installer or release paths.

The control plane intentionally coexists with normal server software. It does not require or own nginx, Apache, Caddy, Docker, PHP, databases, Node.js, Python, `cloudflared`, or ports 80/443.

## 2. Process and trust boundaries

AI Server Agent is split into two long-running services:

- `ai-server-agent.service`: MCP/API process running as the unprivileged `aiagent` account.
- `ai-server-agent-executor.service`: root executor reachable through the Agent-owned Unix socket. The child-process containment parent is the Executor's verified systemd cgroup. An independent root-managed validation instance can explicitly bind a different `executor_service_unit` in its own protected config; ordinary installs default to `ai-server-agent-executor.service`, and MCP callers never select cgroup parents.

Ordinary shell work runs as `aiworker` in `/srv/ai-workspace`. Root shell work is explicit and uses the same policy/approval evaluation before execution. Direct structured executable/argv calls select the same worker or root identity, use the same execution and admission machinery, and have no implicit shell parsing. Root direct execution reuses the existing policy/approval heuristic and protected host credential descriptor, not a new authorization model.

The arbitrary root-shell capability is intentionally broad. Pattern/path policy and `approval_required` are defense-in-depth guardrails for recognized risky operations; they are **not** a complete sandbox or proof that every destructive/equivalent shell expression can be classified from command text. Any external principal/client granted root-shell authority must therefore be treated as root-capable. Structured privileged operations may narrow common workflows in the future, but they do not redefine the trust boundary of the escape hatch.

The current MCP `read_file` and `write_file` surfaces also execute through the privileged root executor. `read_file` is broad root-readable host-file authority, and `write_file` is broad root-file mutation that can create root-equivalent effects. Protected Agent-resource approval checks are additional guardrails, not a complete sensitive-file sandbox. Any integration/permission layer must represent that authority honestly rather than treating “read-only” as low privilege or file write as a non-root shortcut.

The file data path is deliberately regular-file-only and bounded. Reads open a stable resolved file object before approval/data access, classify both requested and effective paths, reject special/kernel-control file surfaces, return at most 1 MiB raw bytes per range with explicit binary-safe encoding, and expose a metadata-derived `file_version` consistency token. Multi-range readers can require that token on later calls so a concurrent replacement/change becomes `file_changed` instead of mixed-generation output.

Complete-file writes use a held resolved parent-directory descriptor rather than recursively creating arbitrary root paths. Existing final symlinks/special nodes are rejected. Content is written to an exclusive sibling temporary file, fsynced and assigned the intended ownership/mode. When an existing target carries a `file_version` precondition, commit uses `RENAME_EXCHANGE`: the exact object displaced at the atomic boundary is retained under the temporary name and checked against the validated inode/state. A commit-boundary mismatch is rolled back only when both exchanged identities can be proven; otherwise completion is reported as unknown. New targets use `RENAME_NOREPLACE` for race-safe `must_not_exist`. Before ordinary success, the destination is verified to be the prepared replacement inode, the parent directory is fsynced, and identity is verified again. This prevents partial truncation, silent optimistic lost updates and false `written` responses while keeping the broad root authority explicit.

The public MCP surface uses bearer authentication. Direct public mode also requires native TLS. The bearer-authenticated MCP control plane is one authorization domain: root and worker jobs are different execution modes, not different external principals.

### Browser runtime and shared profile

Browser is an optional capability layered on the same bounded executor foundation; Node.js/Playwright/Chromium are not core host dependencies. Browser maintenance/setup is globally exclusive and cannot run over admitted Browser sessions. The legacy shared profile retains exclusive admission; independent isolated managed sessions and runs use their own bounded admission (default two isolated slots, configurable 1–64, additionally constrained by existing worker/session limits). Acquisition fails fast (`resource_limit`) instead of queuing, and private cgroup teardown must be proven before releasing an isolated slot. Browser execution carries an explicit executor timeout and request cancellation into the worker process group; the default run budget is 90 seconds and the caller may request up to five minutes. Setup has a separate bounded twenty-minute budget appropriate to downloads/package installation and takes the global root lifecycle lock before changing Agent-owned runtime or host packages, so it cannot race install/update/uninstall/purge. Executor output framing supplies the same bounded raw-byte accounting, truncation and UTF-8/base64 behavior as synchronous commands.

The desired runtime is a small pinned manifest: Node `v24.18.1`, Playwright `1.61.1`, Chromium revision `1228` / browser `149.0.7827.55`, and FFmpeg revision `1011`. Setup stages a replacement under the root-controlled engine parent, verifies the architecture-specific Node SHA-256, installs exact Playwright dependencies with the repository-embedded lockfile/integrity metadata, installs the Playwright browser build, verifies runtime/package/browser metadata, installation markers, and architecture-specific SHA-256 content-tree digests, then swaps the verified runtime into `/opt/ai-server-agent/browser`. Existing runtime presence alone never establishes readiness. The activation path is crash-aware: if the engine pathname is absent and exactly one prior `.browser-old.*` runtime exists, the next setup restores it before cleaning stale stage state; multiple backups fail closed rather than guessing which runtime is authoritative. `browser_status` independently checks the installed manifest plus executable/package/browser evidence and exposes only bounded non-secret version/readiness information.

Browser scripts are capped at 128 KiB. The MCP request remains below the generic transport ceiling; the script is encoded inside the already-bounded executor command body, delivered to Bash through stdin (not `bash -c` argv), decoded into a worker-only per-run temporary file, and removed on exit. The generated Playwright runner enables ordinary HTTPS certificate validation by default. A caller may opt into `ignore_https_errors` only for that individual run.

The persistent profile under Agent state is deliberately Agent-wide shared authenticated browser state, not a per-principal sandbox. Browser users with authority can therefore reuse or affect the same cookies/local-storage/session state. Setup preserves that profile. Runtime temp/download directories, the browser runner, and ordinary relative artifacts share a disposable per-run working directory that is cleaned/bounded separately so disk housekeeping does not silently erase durable login/session state. Per-run disposable data is capped at 256 MiB; execution enforces a 512 MiB state-filesystem reserve continuously, while setup requires a 2 GiB engine-filesystem reserve before staging the pinned runtime. Deliberately selected absolute worker-visible paths remain ordinary worker filesystem authority; `browser_run` is not a filesystem sandbox. Cross-call isolated managed Browser sessions retain the dedicated `aibrowser` identity *inside a per-session user namespace* but map it to a distinct host filesystem UID from a bounded reserved pool, with independently owned 0700 scratch/profile and no access to the worker worktree; workspace remains an authentication binding, not the process CWD. The root Executor owns the searchable scratch parent and verified whole-cgroup cleanup. Shared/default managed Browser keeps the existing `aiworker` identity and shared profile but cannot create retained Trace ZIPs. Explicit `chromium_sandbox=true` remains available only for isolated managed sessions: the Executor verifies the pinned renderer's private cgroup, same per-session mapped host UID and dedicated `aibrowser` host GID, seccomp-BPF/no-new-privileges and separate renderer user/PID namespaces at startup, or fails closed without a no-sandbox fallback. Default remains off across otherwise supported hosts until real namespace/AppArmor compatibility is demonstrated. The per-session UID mapping is an integrity mechanism, not separate per-Principal login-account management, an unrestricted-code sandbox or confinement against approved root.

### Optional local MCP integration

The Agent serves its original authenticated MCP API; independently installed downstream MCP servers are reached by an SDK client inside a worker-credential helper belonging to the existing private process-session broker. It uses stdio or explicitly selected local Streamable HTTP/Unix sockets. The privileged Executor does not connect to downstream servers or execute their tools as root. The original session owner, workspace, capacity, timeout and process-group identity govern reuse and cleanup. The private worker pipe carries bounded requests and streams SDK-serialized results through the existing output recovery store; it is not an additional MCP service, generic network listener or registry. No standalone process-manager or package-manager dependency is added. See [tool contracts](TOOL-REFERENCE.md#local-mcp-servers) for actual supported operations and compatibility qualifications.

### AI-client / vendor boundary

The Agent core is **AI-client and AI-vendor neutral**.

Its durable responsibilities are server capabilities, execution policy, approval enforcement, workspace/files/jobs/browser behavior, lifecycle, audit/security and MCP tool semantics. None of those may depend on ChatGPT/OpenAI UI behavior, product plans, confirmation UX or a provider-specific safety layer.

MCP is the current primary common external protocol; it is not an OpenAI-specific protocol. ChatGPT is the current first validated/documented client path. A future supported AI/MCP client must reuse the same core capabilities and server-side safety rather than forking executor/policy logic.

Keep these dimensions separate:

```text
AI client/profile integration
        |
protocol/authentication adapter
        |
MCP (current primary surface)
        |
AI Server Agent core
        |
executor / policy / jobs / files / browser / lifecycle
```

Provider-specific setup/authentication/connectivity remains at explicit integration boundaries. For example, `docs/CONNECT_CHATGPT.md` and any OpenAI-specific tunnel mode are ChatGPT/OpenAI integration surfaces, not core architecture.

Do not add a speculative provider/plugin framework. A new client/provider is admitted only after current protocol/auth/tool/approval/network behavior is verified and bounded. Passing ChatGPT acceptance proves the ChatGPT integration, not universal compatibility.

The Agent must not require OpenAI credentials for core operation. Provider-specific credentials/state, if introduced later, remain isolated from core state and from other providers.

### Environment purpose versus connection and authority

**Implemented originally in immutable Stable `v0.1.13`:** Development and Validation Environment Purpose Profiles with an optional non-secret server label. Production joined these advisory profiles in immutable Stable `v0.1.15` and later. Initial Development/Validation installed-client acceptance is recorded in completed Issue #143; new client/host claims still require direct verification. All profiles reuse the same binary, processes, MCP tool inventory, root/worker execution boundaries, bearer principals, and optional adapter installation mechanisms.

A profile helps an AI client identify the server's purpose: Development for source/build/debug, Validation for tests and acceptance, Production for live workloads with an advisory preference for passive inspection and fresh consent before each state-changing action. Profiles do not enforce human consent or create read-only access; a client might ignore instructions. A profile must not grant, revoke, or conceal capabilities, change Root approval behavior, install/remove GitHub credentials, or silently enforce server-side policies. It is independent from local/public/Cloudflare connectivity mode and the authenticated principal identity. Selected purpose should be discoverable through authenticated `agent_environment` data and concise MCP server instructions, subject to actual AI-client support for instruction presentation.

The existing Agent configuration persists the selected purpose, and management commands update it without an additional daemon, profile-specific installer or permission engine. Verify client discovery on the actual installed build; clean-host and combined workflow acceptance are distinct from the already-completed profile feature.

### Root command environment

Root commands must not inherit worker-controlled ambient shell state. The executor uses:

- `HOME=/root`;
- working directory `/root`;
- a minimal explicit environment and fixed command `PATH`;
- `/bin/bash --noprofile --norc -c`;
- no inherited `BASH_ENV` or `ENV`.

Worker commands default to the configured workspace root as CWD. Worker HOME/XDG use the shared Agent-managed private worker home outside project worktrees; root commands use `/root`.

### Synchronous executor foundation

Synchronous MCP command calls carry request cancellation into the private executor. Process-group termination sends TERM, waits for a bounded grace period, then uses KILL when required; ordinary same-process-group children are also cleaned up after the shell exits. Direct `run_command` / `run_root_command` use operator-configured `command_timeout_seconds` (default 300, supported 10–1800 seconds). The private executor enforces a 30-minute hard/default ceiling for internal synchronous `run` callers so browser-specific budgets can be tightened separately without permitting unbounded execution. A child that deliberately escapes the command process group cannot be proven stopped by this mechanism; such work is outside the supported synchronous model and belongs in `start_job` or an intentionally managed service.

Worker and root synchronous execution use separate non-queueing capacity guards. Worker capacity defaults to `min(GOMAXPROCS, 64)` (floor one, no idle child processes) and can be configured to 1–64 slots; root capacity remains one. Saturation returns a structured retryable `busy/resource_limit` result immediately rather than maintaining an implicit queue. The private executor request and response frames are capped at 8 MiB. Serialized oversize inputs are rejected before dispatch. If a full response cannot fit, the bounded error envelope separates delivery failure from the original observed outcome (`delivery.original_*`), preserves correlation, available recovery identities and process evidence, and explicitly identifies omitted fields. The caller must not replay an uncertain effect merely because its complete response was not delivered.

Command bodies are capped at 256 KiB and enter the sanitized Bash process through stdin rather than a raw `-c <command>` argv element. Synchronous stdout/stderr is retained in a 1 MiB in-memory head/tail collector while the process runs, so producer volume cannot grow executor memory without bound. Results preserve raw byte counts, returned-byte counts, UTF-8 versus base64 encoding, truncation/omission metadata, exit status, duration and timeout state. MCP structured content carries the full bounded result; the human-readable text fallback does not duplicate a large output field. For larger outputs, it retains bounded source/continuation and job-retention metadata needed to request a smaller segment when a client does not display structured content. The post-#238 source contract additionally retains actual error classification, correlation IDs, timeout/retry and degraded-audit status in the budgeted text fallback, with explicit diagnostic truncation when a redacted/escaped message is clipped; provider stderr does not change reason classification and the typed result is preserved. The existing synchronous retained-output spool can recover the exact captured stream through job_output when a recovery ID is returned; it does not fabricate bytes beyond retention or constitute a general binary-artifact transfer system (#99).

**Worker execution model:** commands, jobs and stateful worker sessions reuse one Agent-managed worker HOME/XDG while each operation selects an explicit workspace CWD where supported. This is shared runtime state, **not** per-project isolation or trust. Installed builds and optional adapter readiness must be checked independently (see [Developer Runtime](DEVELOPER-RUNTIME.md)).

### Persistent jobs

Persistent jobs run as transient systemd units and survive MCP/client reconnects. Job metadata lives under the root-controlled state container `/var/lib/ai-server-agent/jobs`. The executor admits six persistent tasks and three independent persistent services by default; each has a separate operator-configurable 1–64 quota, while unprivileged synchronous commands support an independent auto/1–64 quota and the shared LSP/DAP/terminal/Browser/local MCP process-session broker has an operator-configurable 1–64 quota (default 8). Exhausted admission returns a retryable resource-limit response without queuing. Protected inventory, restart survival and filesystem safety reservations scale with active/configured per-kind capacity; these are not unlimited host resources.

The raw shell body is capped at 256 KiB and written to a short-lived protected handoff file before launch. `systemd-run` receives only fixed runner/path arguments plus the sanitized execution environment; the fixed `job-runner` validates and consumes the handoff, removes it, and feeds the body to Bash through stdin. This removes the Agent-created raw command copy from systemd/process argv and from the slice's durable idempotency state. Full secret-safe audit/correlation policy remains owned by #41.

Bash jobs use a bounded on-disk ring for merged stdout/stderr; direct program jobs use independent stdout and stderr rings. The administrator-configured per-stream capture capacity defaults to 8 MiB (job_capture_mib=0); the protected claim and existing ring header record the admission-time capacity. Changes affect new admissions, not existing offsets or data. Allocate the actual new rings before dispatch under the shared disk admission lock; release unused preallocation when the runner closes. The existing merged Bash path on filesystems without fallocate accounts for outstanding lazy growth. Admission and synchronous spooling account for actual additional growth of active/pending rings and fixed audit/state overhead, not the already allocated bytes of completed artifacts or all unused future slots. Audit admission initializes from surviving growth obligations and then follows only protected locators of lazy rings, updating the reserve as blocks are allocated or the obligation ends. Concurrent audit and spool observations validate the protected started-publication generation across PID1 membership and claim reads. An overlapping publication invalidates that observation before any reserve or locator removal is committed; repeat the read, not the launch. The publication bracket covers only the claim write, not execution, and stable observations incur no extra PID1 probe. If trusted active inventory is unavailable, a complete conservative scan of legacy and variable-capacity obligations is used for spool/audit accounting; malformed or incomplete protected observations fail explicitly rather than establishing a reserve; persistent launch still requires trusted active classification. Both execution modes use the fixed job-runner and protected one-time handoff, preserving legacy Bash status and ring/flat transcript recovery. job_output returns logical offsets, explicit retention truncation and bounded byte windows (Base64 for binary). job_retained_sets=0 retains the default newest 32 terminal artifact sets and separate failed-claim history; an explicit override changes normal cleanup. Unresolved launching claims are not expired using worker status evidence. Expiry rechecks the exact unit; root-owned non-process artifacts need no PID1 call. Retained claim lookup no longer has a fixed history count ceiling; runtime discovery uses scope-bound pages with an explicit continuation. Older binaries requiring 8 MiB rings or fixed history cannot safely read or preserve incompatible actual storage after a settings reset; managed downgrade preflights actual state before binary replacement, including unresolved launching claims that legacy retention cannot safely preserve.

Version-1 execution plans share this same supervised task, worker runner, operation claim, lifecycle lock and two per-job rings. A root-owned fixed-record manifest retains stage IDs/stream modes only. A worker-owned, physically reserved journal has separate checksummed dispatch and terminal slots for each ordinal; full plan intent is bound by the existing keyed operation fingerprint and transient handoff. The stage runner drains streams and syncs their captured offsets before committing a terminal receipt; aggregate terminal extension precedes the existing numeric status. Metadata allocation is linear (56 + 2×64 logical bytes per stage plus file/block overhead), accounted with the existing disk-growth reserve, and retained/expired with its job. Stage-indexed retrieval validates the protected manifest and the contiguous receipt prefix; an interrupted or inconsistent suffix is explicit unknown rather than presumed success. Stop uses existing exact-unit proof; worker observations are not root attestation. See [tool contract](TOOL-REFERENCE.md#recoverable-engineering-plans-version-1).

Job log/status/runner files are created with exclusive, no-follow semantics. Reads reject symlinks, non-regular files, unexpected owners, and world-writable files. Root-owned versus `aiworker`-owned job files record execution provenance and protect filesystem replacement; they are not a separate bearer-auth authorization partition.

Every persistent launch gets a root-owned recovery claim containing a keyed fingerprint over the material command/root request rather than plaintext command content; callers may additionally supply `operation_id` for durable retry identity. Same-key/same-material retries recover or return the same job handle; same-key/different-material reuse fails closed. A crash while only the pre-launch claim exists can rebuild the protected handoff from a fingerprint-matched retry; once launch may have happened, reconciliation requires durable runner/unit evidence and never starts a differently identified duplicate merely because completion is uncertain. Stale pre-launch claims older than the executor's broad connection deadline are reconciled on later job admission: active/pending execution evidence promotes them to started, terminal/inactive evidence without a durable exit status becomes `unknown_completion`, while no execution evidence retires the protected handoff and marks the claim failed. Failed claims and terminal history age out according to configured retention; unresolved launches are preserved, without a fixed total protected-claim count ceiling. Runtime discovery progressively reads protected records and does not create a second job database.

The bearer-authenticated surface uses a bounded named-principal namespace. The server matches a versioned one-way credential verifier, derives a stable non-secret principal ID/class/name, and attaches that identity to request context; request parameters cannot override it. `direct/default` and optional `direct/secondary` are independent direct-MCP client identities with separately managed bearer credentials, not different permission tiers. Pre-retirement stores containing the old `mcp-gateway` entry remain readable, but that entry **cannot authenticate** and is replaced when a secondary credential is issued. Persistent-job `operation_id` claims are scoped to the authenticated principal; migrated legacy direct/default claims remain readable for compatibility.

Named credential activation is transactional at the local service boundary. Installer migration first builds the verifier-backed store from the existing direct bearer without rotating it, switches configuration, restarts the MCP service, and proves that same credential reaches the authenticated MCP path before deleting legacy plaintext files. A failed migration restores the previous config and leaves the legacy credential available only for recovery. Later rotation replaces exactly one principal record, restarts the MCP service, verifies the newly issued value locally without placing it in process argv, and restores the prior store on activation failure. Successful rotation has immediate cutover with no grace overlap. Safe uninstall preserves credential state; repair/update preserve it; purge removes it.

Safe uninstall/purge first reconciles active `ai-job-*.service` units and refuses while any are active, preventing removal of the Agent control plane from silently orphaning still-running persistent work.

### Standalone execution and data boundary

AI Server Agent owns its host capabilities and security boundaries. All supported capabilities are available through its authenticated standalone MCP interface; installation, operation and release must not depend on an upstream aggregator or separate connector. The bounded execution/data and audit controls protect the same host operations for every authorized client.

Keep the MCP tools, structured results, Executor and policy boundary client-neutral. Do not add provider-specific execution paths, freeze the tool inventory for a hypothetical intermediary or build speculative connector frameworks. Public MCP evolution follows the additive-first policy in `DEVELOPER-RUNTIME.md`.

The durable execution/data rules are:

- ordinary synchronous commands remain low-overhead bounded request/response operations;
- command/browser output is bounded while it is produced, with explicit truncation/encoding/timing metadata rather than unbounded buffering followed by silent clipping;
- expected long/high-output work uses persistent jobs plus ranged `job_output`, not ever-larger synchronous timeouts;
- file reads are ranged/bounded and binary-safe; workspace_stat reuses the worker-confined file path to expose regular-file size/version without reading source bytes, allowing callers to request only deliberate small, version-pinned ranges; ordinary complete-file writes are bounded, atomic where filesystem semantics allow, and symlink-safe;
- persistent job count and underlying log growth are bounded while offset/continuation semantics remain reliable;
- browser input/runtime/output is bounded and one hung run cannot hold the browser path forever;
- transport timeout/disconnect is not treated as proof that a mutating host command stopped;
- structured machine results are the integration contract; large payloads are not duplicated in full merely to provide both text and structured representations.

The durable local audit rules are:

- external principal + request/operation/job/approval correlation is non-secret and structured;
- raw arbitrary shell command text and privileged host-file paths are kept fingerprint-only;
- structured worker workspace writes, batch edits and transfer commits record only bounded, validated workspace-relative intended target paths (at most 12 names of 256 bytes each, with omission count); actual per-file outcomes remain in tool responses; paths may contain sensitive filenames, so audit storage stays protected;
- audit storage is locally bounded/rotated and remains usable without a mandatory telemetry service.

These are host-protection and integration-contract requirements, not a move toward a distributed scheduler, generic file-transfer service, mandatory Redis/queue, container runtime, or fleet controller.

## 3. Filesystem trust model

Important paths:

| Path | Purpose / trust |
| --- | --- |
| `/usr/local/bin/ai-server-agent` | installed agent binary |
| `/usr/local/sbin/ai-server-agent-manage` | supported privileged management entrypoint/wrapper |
| `/usr/local/lib/ai-server-agent` | installed management/update/uninstall implementation |
| `/etc/ai-server-agent` | root-controlled configuration |
| `/etc/ai-server-agent/control` | root-only install identity, Cloudflare journal/backup, internal control state |
| `/var/lib/ai-server-agent` | root-controlled state container |
| `/var/lib/ai-server-agent/runtime` | root-controlled runtime container |
| `/var/lib/ai-server-agent/jobs` | root-controlled persistent-job container |
| `/var/log/ai-server-agent` | Agent logs/audit data |
| `/srv/ai-workspace` | `aiworker` writable project workspace; preserved by purge |
| `/run/lock/ai-server-agent` | purge-safe root lifecycle lock namespace |

Root-consumed control state must not be replaceable by `aiworker`/`aiagent`. Install/migration paths reject or repair unsafe legacy container layouts and symlinks where the supported migration semantics allow it.

## 4. Privileged management lifecycle

There are two lock layers with different scopes.

### Global lifecycle serialization

The installed `/usr/local/sbin/ai-server-agent-manage` wrapper acquires:

`/run/lock/ai-server-agent/management.lock`

before entering `manage.sh`. Install, update, uninstall and purge use the same root-only lifecycle lock (or inherit its open descriptor when invoked through management). This namespace is outside Agent config/state so purge cannot remove the lock while a concurrent operation is active.

Persistent-job admission participates in the same namespace with a shared lock held from before admission/recovery mutation through the `systemd-run` launch outcome. Destructive lifecycle operations take the exclusive lock, so uninstall/purge cannot pass their active-job check and then race with a newly admitted persistent job. Because `/run` is volatile, the privileged executor unit runs a root-owned startup helper that creates the lock directory/file only when absent, never replaces an existing lock inode, and fails closed on unsafe pre-existing ownership, mode, symlink, or file type. The executor then fails closed when the lifecycle lock cannot be validated/acquired safely.

This is the authoritative cross-operation lifecycle lock for privileged state mutation and persistent-job launch exclusion.

### Cloudflare/internal management lock

`manage.sh` also uses a root-only lock under `/etc/ai-server-agent/control` around connection-management internals. It protects transaction-local management state, but it is not the purge-safe global lifecycle namespace.

New privileged state-mutating entrypoints must participate in the global lifecycle serialization model rather than relying only on the internal control lock.

## 5. Connection modes

### Local/private

The default local endpoint binds to loopback and remains bearer-authenticated. This is appropriate for private connectivity such as a separately managed secure MCP tunnel.

### Manual public TLS

The operator supplies an existing certificate/key pair. The manager validates hostname/key pairing, installs them under `/etc/ai-server-agent/tls`, switches the Agent to public/native TLS, restarts services, and restores the previous local TLS/config state if activation fails.

### Agent-managed OpenAI Secure MCP Tunnel

This optional integration runs a version-pinned official OpenAI narrow Runtime as its own systemd service, with DynamicUser, LoadCredential, root-protected source secrets, local-only MCP target and Unix-domain health socket. Agent protocol, root/worker boundaries and direct authentication are unchanged. The nonsecret provider and Tunnel ID/principal live in managed state, with separate root-only Runtime key and local Authorization header files. The named credential store retains the verifier record. OpenAI grants control who may invoke the shared dedicated Agent principal; Agent does not receive per-user OpenAI attribution. No reverse proxy, public listener, inbound health port, remote CRUD, Admin credential or changes to ports 80/443 are required.

A lifecycle-locked local rollback snapshot covers prior connection/config/credential/secret/unit state, and historical downgrade captures the exact installed lifecycle before handing off to the older installer. Failed handoff restores and verifies that lifecycle before reactivating the Tunnel; an incomplete recovery remains protected and suspended. Native systemd dependencies pull in the enabled Tunnel on core start, but not after explicit disable. Same healthy listener switching preserves core processes. The manager commits after local authentication, Runtime readiness and actual successful polling. Local recovery and remote readiness are distinct. Runtime archive and executable bytes are pinned to reviewed provenance; cached verified payloads are reused. Switching, repair, update, safe uninstall and purge manage only the owned local service. External/operator-managed tunnels are not adopted. See [Operations](OPERATIONS.md#agent-managed-openai-secure-mcp-tunnel).

### Guided Cloudflare

The Cloudflare path manages only the selected MCP hostname. It may create/reconcile:

- a proxied `A` DNS record;
- a hostname-scoped Origin Rule for the Agent port;
- a hostname-scoped Configuration Rule setting SSL to `strict`;
- a Cloudflare Origin CA certificate.

It does **not** change whole-zone SSL mode.

Existing external DNS/rules are not silently adopted or overwritten. The manager reuses a matching external proxied DNS record without taking ownership, and otherwise fails closed on conflicts or ambiguous ownership.

Origin Rule and Configuration Rule discovery is intentionally phase-specific. The manager reads the exact zone phase entrypoint for `http_request_origin` or `http_config_settings`; it does not enumerate the zone's broad Rulesets collection and infer absence from pagination. An authoritative 404 means the phase entrypoint is absent.

Cloudflare can retain an existing phase Ruleset after its last Rule is removed and, in live provider responses, omit `rules` from both the phase entrypoint and the exact current Ruleset. Ruleset interpretation therefore has one shared resolver used by discovery, post-create verification, and cleanup/recovery reads. The resolver validates the zone Ruleset identity, follows the exact current Ruleset ID, and—when the current response still omits `rules`—reads the exact current version and requires matching Ruleset ID, zone kind, phase, and version before normalizing an omitted/null rule collection to `rules:[]`. If the authoritative version read contains Rules, those Rules are preserved rather than assuming emptiness.

This consistency chain also acts as a concurrency boundary: phase/current/version identity drift, malformed or wrong-type Rules, duplicate Rule IDs, contradictory not-found state, or non-404 provider failures fail closed before any absence-based CREATE or destructive recovery decision. Cloudflare Rulesets failures emit secret-safe diagnostics identifying the failing read stage plus phase/Ruleset/version context when known; API tokens and Authorization material are never included in those diagnostics.

## 6. Cloudflare transaction and recovery model

Cloudflare configuration is a root-only durable transaction. The journal is:

`/etc/ai-server-agent/control/cloudflare-transaction.json`

and the durable pre-local-mutation rollback snapshot is:

`/etc/ai-server-agent/control/cloudflare-transaction-backup/`

The current journal schema is version 3.

### State machine

Normal commit path:

`prepared -> applying -> committing -> committed`

Recovery/rollback path:

`prepared | applying | unproven committing -> rolling_back -> rolled_back`

The journal validator enforces semantic relationships, not only JSON types:

- pending kind is bound to the correct Cloudflare ruleset phase;
- pending zone/hostname must match the transaction identity;
- every pending create kind carries the kind-specific durable ownership/representation evidence needed by its recovery path;
- pending creates cannot survive into local `applying`, `committing`, or `committed` state;
- commit identity must exactly match the transaction/resource identity;
- `rolled_back` is terminal only when pending evidence, commit intent, rollback-owned resources, and certificate ownership are empty;
- malformed, contradictory, unsafe-owner/mode, or unknown-schema journals fail closed and remain untouched.

### Durable local rollback snapshot

Before the first remote create, the manager creates the root-only local backup and records `backup_ready=true`. Local config/TLS/managed-state mutation does not begin until remote resources are reconciled and checkpointed.

If the process dies after local mutation but before a proven commit, a fresh process restores the durable local snapshot before entering `rolling_back`.

### Commit identity

Before replacing trusted managed state, the manager durably records the exact intended hostname, port, Cloudflare IDs, ownership flags, and fingerprints and moves to `committing`.

A fresh process may finalize `committing`/`committed` without rollback only when current trusted `managed.json` exactly matches that durable commit identity. Otherwise it restores local state and rolls back transaction-created remote resources.

### Remote ownership and concurrent drift

For confirmed Agent-owned DNS/rules, the manager stores canonical full-resource fingerprints and immediately re-reads the current resource before destructive cleanup. If representation changed, automatic deletion fails closed.

For response-lost POSTs, discovery identity alone is insufficient. Before the POST, the journal stores the pending create kind and transaction identity plus the exact request-controlled semantic fingerprint. DNS/rule creates also carry an unpredictable Agent marker/nonce used to discover only the Agent-created candidate.

Origin CA uses the newly generated CSR as its unpredictable discovery value. The durable Origin CA fingerprint covers `csr`, the hostname set, `request_type`, and `requested_validity`. Recovery first discovers a unique candidate by CSR, then GETs that exact certificate ID, recomputes the complete semantic fingerprint, and revokes only when it still equals the durable pre-POST intent. Ambiguity, representation mismatch, or exact-ID read failure preserves the pending recovery state and fails closed.

DNS/rule recovery likewise re-reads the exact discovered resource by ID, recomputes the semantic fingerprint, and deletes only if the current representation still matches the durable pre-POST representation. Competing lookalikes, multiple matches, missing representation proof, or drift remain unresolved rather than being destructively guessed.

Ruleset recovery deletes only the exact Agent rule, never the shared Ruleset container.

The current design deliberately avoids unconditional in-place mutation of previously recorded Cloudflare DNS/rules when a compare-and-swap guarantee is unavailable; drift is surfaced for explicit resolution instead.

## 7. Stable install/update trust

Stable and source channels are distinct.

### Stable bootstrap and first install

Initial Stable installation begins with the **permanent, version-free URL** `https://raw.githubusercontent.com/ach1992/ai-server-agent/main/scripts/install-stable.sh`. This deliberately reads reviewed **mutable `main`** source, not an immutable tagged bootstrap. Protecting and reviewing `main` is therefore a real supply-chain boundary: the bootstrap itself is not authenticated by an immutable release digest. Changes to it must continue to install the currently published Stable (including explicit-version selections) before any new Stable is published.

The bootstrap starts as the invoking user (`curl ... | bash`, **not** `sudo bash`). If required OS prerequisites such as `jq`/CA certificates are missing on supported Debian/Ubuntu hosts, it may run `sudo apt-get update/install` **before** the release installer is authenticated. Do not describe the entire bootstrap as free of privileged operations before release verification; the following digest gate applies to the **downloaded release `install.sh`**, not to OS package prerequisites or the mutable bootstrap source.

For the selected explicit tag or GitHub's latest release, the bootstrap:

1. verifies that the selected release is published, non-draft, non-prerelease and immutable;
2. requires one exact tag-scoped uploaded `install.sh` asset and its GitHub release-asset `sha256:` digest;
3. downloads that installer without elevated execution and checks its SHA-256 against the release digest;
4. crosses the privilege boundary using a fixed helper to copy the verified candidate into root-owned `0700` staging;
5. independently checks the root-controlled copy against the same expected digest and executes **only** that copy.

Once authenticated, the release-scoped installer pins the selected release version/ref, rejects `AI_SERVER_AGENT_BINARY` overrides, and verifies release archives against `SHA256SUMS`. The root staging check prevents a user-writable candidate being replaced between initial hashing and privileged execution. The immutable release and its tag are the **installation target**, distinct from the intentionally mutable bootstrap source.

Do **not** pipe `releases/.../install.sh` into `sudo bash`, execute `main/install.sh` as root, or use mutable `main` binaries as the Stable installation target. Official commands and operator instructions are in [Operations](OPERATIONS.md#install-the-latest-stable-release). Stable release architectures are declared in `scripts/release-arches.txt` (amd64 and arm64).

### Stable update

Trusted install identity is strict root-only JSON under `/etc/ai-server-agent/control/install-state.json`. Missing, malformed, contradictory, or unsafe identity fails closed; the updater does not guess `main`.

The already-installed trusted updater applies the same release identity/digest invariant without needing the external bootstrap. For the stable channel it:

1. resolves an explicit tag or the latest published immutable release;
2. requires the release to be non-draft, non-prerelease and immutable;
3. requires exactly one uploaded `install.sh` asset at the exact tag-scoped release URL;
4. requires the GitHub release asset `sha256:` digest;
5. downloads `install.sh` and verifies its bytes against that digest before execution;
6. requires the authenticated installer to declare the reviewed installed privileged lifecycle/startup trust contract, rejecting historical installers that lack it;
7. performs existing credential/config compatibility checks and executes only an eligible installer;
8. lets the release-scoped installer verify the archive with `SHA256SUMS`.

Source updates resolve the selected source ref to a commit SHA and remain a separate development/source mechanism.

## 8. Release provenance

Clean Git builds stage the committed tree with `git archive`, excluding ignored/untracked local files; binaries, release helpers and installer come from that same staged source. Explicit dirty/local builds retain their distinct provenance. Publication requires the latest complete successful exact-main push CI and Security runs (a newer failed or pending attempt cannot be hidden by filtering only successful runs).


Release publication is manual-dispatch and exact-SHA based. The workflow requires:

- an exact validated `main` SHA;
- successful `main` push CI and High Assurance Security for that SHA;
- promotion of the exact CI-produced release artifact rather than rebuilding the release payload; prepare artifacts only for release/packaging changes or an explicit CI dispatch on current main;
- an absent release/tag before create-only tag creation;
- operator confirmation that repository release immutability is enabled;
- operator confirmation that the release-tag ruleset protects the release tag pattern from update/delete and has no bypass actor capable of moving/deleting the tag;
- exact tag creation at the validated SHA before `gh release create --verify-tag`;
- post-publication verification that the release is immutable, the tag still resolves to the validated SHA, and release/asset attestations verify.

The workflow intentionally does **not** treat a missing `bypass_actors` field from its `GITHUB_TOKEN` ruleset response as proof that no bypass actors exist. That property is an explicit operator gate because the workflow credential cannot authoritatively establish it.

## 9. Preservation and removal

Normal uninstall removes Agent services, binary, management command and `/usr/local/lib/ai-server-agent`, **including optional adapter resources stored beneath that directory**. It preserves Agent configuration/state/logs, identities, `/srv/ai-workspace` and the separate `/opt/ai-server-agent` Browser runtime for reinstall/repair. Reinstalling does not automatically re-provision removed optional adapters; check actual installed readiness before using them.

Purge additionally removes Agent-owned config/state/log/runtime (including the Browser runtime) and the `aiagent`/`aibrowser` identities, but intentionally preserves:

- `/srv/ai-workspace`;
- `aiworker` and its group.

Cloudflare resources are not silently deleted by purge. Recorded Cloudflare resources must be cleaned through the ownership-aware Cloudflare cleanup path when desired.

## 10. Accepted Developer Runtime target architecture

`docs/DEVELOPER-RUNTIME.md` is the canonical owner of the accepted **target** AI-native Developer Runtime architecture.

The target is deliberately value-first:

- common, high-impact development workflows receive first-class structured capabilities;
- uncommon work remains possible through mature Linux/CLI/root/PTY escape hatches;
- future-proofing preserves cheap extension seams instead of pre-building hypothetical providers/backends;
- complexity must create observable workflow/correctness/reliability value.

Core target capabilities include repository/worktree identity, safe worker editing, text + ast-grep structural search, LSP, persistent worker/root PTY, DAP and Playwright-backed browser/E2E validation.

**Multi-language extension direction (optional slices delivered; acceptance evidence in closed #149):** Keep the existing public `code_*`/`debug_*` families and executor-owned #66 session substrate. LSP/DAP must expose shared protocol/lifecycle/authorization/worker-file contracts; thin bounded language/adapter profiles own actual supported capabilities, trusted transitive launch/toolchain readiness, target-process ownership, and unavoidable language-specific launch/attach differences. DAP must not terminate a separately service-owned target when a debug session detaches; read-only LSP must reject unsolicited writes. Do not make optional language runtimes core dependencies or introduce another broker, universal plugin framework, language-specific file writer or Agent-side database.

**Shared-runtime verification boundary:** The accepted clean-install baseline shares one Agent/Executor across identifiable workspaces and recoverable jobs without requiring speculative migration of obsolete Agent state. [Issue #137](https://github.com/ach1992/ai-server-agent/issues/137) was accepted on bounded real-host first-install and connected-client evidence; this does **not** imply that every optional host component, client combination or fault scenario was exercised. Revisit uncovered cases when an actual defect, platform/client change or high-consequence change justifies targeted validation. Stable installer/update integrity, worker/root boundaries, public MCP compatibility and preservation of occupied hosts remain required. #149 owns advanced adapters; #99 owns conditional native client file/media delivery.

This architecture document remains authoritative for overall host/process/trust/lifecycle boundaries. `docs/DEVELOPER-RUNTIME.md` owns the detailed development-capability composition and Layer-1/Layer-2/deferred boundary.

**Delivery evidence is separate from architecture:** current source and the user-facing [README](../README.md)/[Tool Reference](TOOL-REFERENCE.md) describe supported behavior; immutable [GitHub Releases](https://github.com/ach1992/ai-server-agent/releases) own published versions. [Issue #59](https://github.com/ach1992/ai-server-agent/issues/59) records the Owner-accepted bounded workflow evidence and the explicitly discontinued exhaustive test program; [#99](https://github.com/ach1992/ai-server-agent/issues/99) retains the conditional native client file/media delivery gap. Integration or successful tests do not prove every optional tool, client or host.


### Optional native Incus, protected service access and authenticated Browser (Issue #65 Revs 3–4)

The `managed_environment` tool runs through the **existing authenticated root Executor**. Its optional native `incus --force-local` CLI operates against the local Incus daemon only; Agent startup needs no Incus package, new daemon, database or fleet manager. The Agent-owned host identity (`instance_id`) and native Incus `volatile.uuid` bind each mutation. The `Managed` field indicates whether an instance carries the Agent's creation tag; it is descriptive provenance, not a separate permission to operate. An authorized root operator can also manage guests already present in the actual local Incus inventory with the same exact project/name/observed native UUID checks and legitimate destructive-approval gates; no "adopt" marker, extra registry or implicit configuration edit is needed. Agent-created instances additionally store a stable `user.asa.operation` and purpose identifier, then reconcile native state before reporting success. The root Executor durably fsyncs only the minimal creation intent under `state_dir/managed-incus/create-intents.json` **before** executing the native launch. A timed-out or interrupted launch remains uncertain across restarts and changing chat/instance names until Incus exposes a valid native UUID; retrying the same operation never re-launches. On verified creation, the journal durably binds the original native `volatile.uuid`; a replacement with identical project/name/Agent tags and a new UUID fails reconciliation and subsequent mutation identity checks. Mutation guards match the protected journal by host/project/name even if an external administrator changes or deletes the operation/work tags; mismatched UUIDs and tags fail closed. An uncertain `submitted` intent can only be marked `abandoned` with explicit current approval, exact identity, and two complete all-project checks confirming no native instance **and no outstanding native Incus background operations**. Native all-project inventory must be a non-null array of explicitly scoped valid project/name identities; missing or malformed identity rows fail closed rather than being inferred as the default project. This is intentionally conservative because an interrupted CLI may not preserve its native operation ID. No native guest is deleted or operation canceled by abandonment. The old operation ID remains a tombstone, while a fresh ID can reattempt the now-free project/name. `pending_creates` lists retained intent metadata and history (including abandoned tombstones) without claiming Incus success. This minimal safety journal is not a second guest registry; live Incus remains authoritative. Reused names with a different native UUID/operation/tag refuse instead of silently modifying a foreign resource. Explicit native `storage_pool` selection, queried pool resources (`/1.0/storage-pools/<name>/resources`), host available RAM, and actual root-disk device limits are used for bounded preflight. A reported pool capacity does not guarantee that every driver/volume/image provisioning will succeed; unknown/unavailable pool metrics fail with a diagnostic instead of trusting `/var/lib/incus` filesystem capacity. Native `volatile.uuid` must be well-formed before creation is reported as successful. If VM KVM or `incus-agent` is missing, report the specific dependency instead of claiming guest execution. Agent mutations share an OS lock and re-inspect the native project/name/UUID immediately before executing each name-based CLI call, then check post-command identity where possible. **Incus CLI does not provide a UUID-conditional atomic start/stop/exec/snapshot/restore/delete.** An independent privileged native actor can still replace a guest in the final check-to-operation interval; this residual external-actor race is explicitly not claimed away, even on verified deletion. Preserve current scoped approval and observe unexpected identity drift/uncertain results rather than retrying destructively.

The **separate protected target-service credential store** under `state_dir/service-access` (0700 directory, 0600 atomic JSON and lock files, root-Executor owned) is an explicit exception to the older prohibition against secrets in *general* managed state. The inbound MCP bearer verifier source under `/etc` remains independent. Only opaque `svc_` references and non-secret metadata reach MCP. Stored secret values are supplied to native guest stdin or the existing pinned Playwright isolated Browser stdin via protected Executor operations, never in argument vectors, tool schemas, transcripts or regular audit. Read paths enforce expiry immediately, and explicit maintenance lazily removes expired secret bytes while retaining diagnostic metadata. Normal Agent upgrade/repair/uninstall already preserve its state directory; explicit purge erases it. It is deliberately not an encryption/KMS/Vault service: host root can read the file.

A credential-derived Browser session must be an **isolated** managed Chromium session bound to its original authenticated principal/workspace and credential reference. Login verifies the native guest UUID when attached and pins the credential-entry page and actual form submission to the registered origin. A separately specified post-authentication SSO/dashboard `success_url` may have a different origin, but success requires an exact matching result origin and the specified URL prefix after submission, or a newly visible success element. Cross-origin credential injection or form submission remains refused. An unverified login cannot be followed by snapshots, traces, navigation or other Browser operations through that handle; close remains possible. After verified protected login, the same Browser session remains fully usable for browser_session_flow (including snapshots, console and network evidence), browser_session_capture, browser_session_image, browser_session_trace, and custom browser_session_script Playwright JavaScript. The Owner explicitly rejected the former blanket post-login visual/diagnostic prohibition. This is not a second Browser/profile/credential transport: scripts run with the existing authenticated page/context under the already-admitted Browser OS identity, while the root-private credential is never passed in user script arguments. A custom script can inspect, diagnose or change the authorized target; execution is not automatically retried after an uncertain outcome. Output is finite, framed JSON with explicit oversized-result errors. The runner clears retained password fields after successful same-page login as a best-effort hygiene step; arbitrary third-party page content, JS logs, and trace ZIPs may expose sensitive data and cannot be guaranteed secret-free. Unverified login, expiry and revoked references block further actions (close remains available). Optional service-readiness GET and CSS login-error/MFA selectors produce differentiated diagnostics only when directly observed; inconclusive failures remain unconfirmed. An old session is never used as durable recovery evidence. A target application might still redirect or disclose entered credentials itself; that external page behavior is not an Agent isolation guarantee. The original Browser cgroup/admission/cleanup/approval model remains unchanged. For concurrent isolated Browser sessions, the root Executor reserves a unique mapped host UID for the life of each admitted process, creates the 0700 profile/trace under root-owned `runtime/browser/isolated-sessions` and atomically launches Node with `CLONE_NEWUSER` into the original private cgroup. The original pinned Node process runs directly: kernel filesystem ownership denies peer writes/truncation and chmod/utimes, without a redundant Landlock stage that prevented Chromium's optional nested user-namespace sandbox from launching. Own profile/trace operations and full authenticated Playwright remain available; other authorized file reads remain possible, although private peer 0700/0600 paths are no longer readable because host UID ownership differs. A unique UID remains reserved through uncertain cleanup, and the Executor reclaims exact profile/trace paths only after verified whole-cgroup stop; no OS account per session or separate Browser daemon is introduced. The old isolated scratch tree is preserved for installed-build rollback. Shared-profile/browser_run behavior is unchanged. Isolated mode requires Linux user-namespace support; no Browser-specific Landlock ABI 3 dependency remains.
