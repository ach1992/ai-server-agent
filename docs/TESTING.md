# Testing and Validation

[PROJECT-SPEC.md](PROJECT-SPEC.md) owns product success criteria. This document describes how current implementation and future accepted capabilities prove them. [README.md](../README.md) is the user-facing entrypoint, not a release-evidence archive.

This is the durable testing/acceptance model, **not** a historical release log. Official [GitHub Releases](https://github.com/ach1992/ai-server-agent/releases) establish published identity. [Issues #137](https://github.com/ach1992/ai-server-agent/issues/137) and [#59](https://github.com/ach1992/ai-server-agent/issues/59) record the Owner-accepted bounded first-install/workflow evidence and the explicit decision not to require an exhaustive host-loss/soak matrix. [Issue #99](https://github.com/ach1992/ai-server-agent/issues/99) retains conditional native file/media client support; previous transfer evidence does not imply native attachment rendering. New or high-risk changes still require the relevant exact-candidate tests and review.

## Installed Environment Profile acceptance (availability is version-dependent)

The original Development/Validation purpose profiles (original source/installed acceptance: completed [#143](https://github.com/ach1992/ai-server-agent/issues/143)) and the later version-gated Production advisory profile have a focused verification contract:

- Fresh interactive installation clearly explains and records the chosen purpose; noninteractive install uses an explicit safe default or configured purpose. The selected fresh-installed CI acceptance uses `tests/installed_first_run.py` to answer the actual Validation, connection-deferral and credential-decline PTY prompts only when observed, after prerequisite setup. The private transcript retains existing health/deferral assertions; the bounded fixture timeout identifies the missing stage and never replaces interaction with noninteractive installation. `test_installed_first_run.py` exercises lost pre-fed input, fragmented prompts, early exit, timeout and credential redaction without host mutation.
- A post-install operator can inspect and switch the non-secret purpose/label without reinstalling; invalid or contradictory values fail clearly and preserve the previous effective configuration.
- Reinstall/update/repair of the **new baseline** preserve the selected profile, with no speculative migration promise from legacy Agents.
- All three profiles advertise an unchanged MCP tool/capability inventory and Root/worker authorization model. Production must explicitly advise passive inspection and fresh consent before every change while acknowledging the Agent cannot verify approval; profile selection must not provision/revoke credentials or silently restrict tools.
- Authenticated `agent_environment` and MCP `initialize` instructions advertise accurate purpose; client-specific actual delivery of instructions is verified and documented rather than assumed. Exercise the standalone direct-MCP client path.
- Verify the feature on a fresh authorized installation, with configuration/management/service restart and rollback/error behavior appropriate to its implementation. For Production, check authenticated MCP guidance, unchanged tool/Root/worker inventory and credential identity, plus a successful switch back to Development/Validation; older releases without Production support (including `v0.1.14`) must not be assumed to accept its config during rollback. No production or connected-occupied-host mutation without separate approval.

Source/CI coverage does not substitute for installed feature proof. Consult the installed release, completed #143, and the bounded evidence in completed #137/#59; do not reactivate an exhaustive clean-host or cross-client program without a concrete need. Older Stable releases may not include these commands. For an upgraded real MCP client, distinguish **fresh server `tools/list`** from potentially cached client-facing tool descriptions and schemas; retry supported client discovery/refresh before diagnosing the server binary. Do not use an Agent restart or speculative client UI work as a substitute for identifying that boundary.

## Direct MCP transfer acceptance

Run `TestDirectMCPTransferSourceAcceptance` for the normal unprivileged official MCP SDK integration suite. For an **opt-in existing installed executable**, run `TestDirectMCPTransferInstalledAcceptance` with its absolute executable path and pinned SHA256; this launches isolated real Agent and Executor subprocesses rather than touching protected services. Both modes verify 32 KiB text, 5 MiB+43-byte and 33 MiB+13-byte binary transfers, resumability, exact integrity, versioned ranged egress and atomic commit. Installed mode additionally tests isolated Executor restart, different principals/workspaces, malformed requests, security boundaries, resource budgets, measured HTTP bodies and worker process resources, and runs a **separate compiled example MCP client** that resumes an interrupted upload and reconstructs a new local binary file.

The exact commands, acceptance criteria and honest limitations are maintained once in [WORKSPACE-TRANSFER-ACCEPTANCE.md](WORKSPACE-TRANSFER-ACCEPTANCE.md). The runnable consumer is [`examples/workspace-transfer-client`](../examples/workspace-transfer-client). `-short` omits the expensive real-process suite. Neither mode requires root, service restart or Stable publication. On an occupied host, including when the source test itself runs as an Agent Job, global systemd job inventory can conflict with the isolated fixture's job claims and produce pre-action `audit_unavailable`. Use a disposable runner for this real-process acceptance rather than changing audit policy or stopping unrelated work. Both modes use disposable same-UID test state; **neither** proves the protected live root/worker split, connected ChatGPT UI attachment presentation or Stable deployment. Native client attachment rendering remains conditional under #99; the extra #59 full-matrix program was closed as not planned.

## Operator console / first-run UX acceptance

The stable manager/installer UX is documented for operators in [Operations](OPERATIONS.md#interactive-console-navigation-and-safe-cancellation). Test actual behavior rather than maintaining a second inventory of UI source functions or error strings:

- Run `tests/operator_menu.sh` and `tests/operator_presentation.sh` for real pseudo-TTY menu navigation, contextual installed identity, readable narrow terminals, `NO_COLOR`/non-TTY semantics, invalid input recovery, nested Back/Cancel and sensitive output sanitization.
- Verify first-run installer/profile/connection paths, protected precommit cancellation and default-No destructive confirmation without changes. Read-only Ctrl+C should return safely where supported; protected lifecycle/Cloudflare changes must not abandon transaction state or claim an unverified rollback.
- Cover the meaningful operator-visible paths beyond the main menu: credential issue/revoke/one-time bearer reveal, runtime/profile adjustment, update/repair/uninstall, and diagnostic/rollback outcomes. Check both piped-installer input **with a real controlling PTY** and fully unattended input **without an available `/dev/tty`**, including 80x24/narrow display, UTF-8 retention, safe control-character escaping and secret-safe output. Preserve the distinction between reproducible simulated tests and separately authorized installed/Cloudflare acceptance.
- The opt-in `tests/installed_operator_console.sh` runs **only** on a disposable GitHub-hosted CI runner after a fresh exact-candidate install; the runtime acceptance runs before it only when independently selected. It uses the installed `ai-server-agent-manage` entrypoint and actual PTY input to prove 50-column `NO_COLOR`, nested invalid/retry/Back and pre-commit `b` without config/credential/state/PID mutation. It injects a bounded in-flight Ctrl+C during an installed manager read-only view and during an installed protected `runtime_apply` transaction with a one-shot restart failure. The latter must complete with verified exact configuration rollback and healthy services before returning to the menu. A no-Ctrl+C negative control exercises that same rollback but must lack the installed menu's SIGINT witness; the positive path gates signal delivery on an in-flight restart marker, observes the original installed handler's flag and requires both witness and recovery. The test is root-capable and deliberately opt-in; **do not run it on occupied Development/Validation hosts or against real Cloudflare**. The injected slow read-only view proves the installed menu signal handling, not the latency of a real service command. The already-established separate `tests/installed_runtime_settings.sh` covers actual rollback/health under a controlled failure.
- Distinguish hermetic PTY and mocked failure behavior from installed first-run validation on a fresh authorized disposable host. [Issue #147](https://github.com/ach1992/ai-server-agent/issues/147) is closed/completed: its bounded installed-console and Ctrl+C recovery acceptance passed in immutable Stable v0.1.18. That CI-backed acceptance does not imply human-observed use on every supported host or completion of unrun combinations. Revisit only when a concrete defect, risk or relevant behavior change warrants targeted validation.

## 1. Supported platform policy and validation matrix

The supported platform policy validated by current source is:

- Ubuntu 22.04 or newer
- Debian 11 or newer
- amd64/x86_64
- arm64/aarch64
- systemd
- dedicated development/test server use

Release-specific status is not duplicated in this validation model; GitHub Releases is authoritative for the latest immutable stable version, and README carries the current stable install command.

`tests/platform_compatibility.sh` is the deterministic policy contract. It covers Ubuntu 22.04/24.04/26.04, Debian 11/12/13, both supported architecture aliases, rejection of older/unsupported systems, alignment of installer/bootstrap distro minimums, and the release architecture list. CI also uses real Debian 11/12/13 containers. Debian 12/13 install the Agent's minimal host dependencies from their maintained repositories and run the stable host check. Debian 11, whose upstream LTS ended on 2026-08-31, is retained as a legacy application-compatibility contract without making CI or the installer rewrite its package sources. Native lifecycle validation remains proportional: the main CI job exercises Ubuntu 22.04 amd64 deeply, while a dedicated GitHub-hosted arm64 job builds/tests and performs install/systemd/root-boundary validation on Ubuntu 24.04 arm64. The release builder cross-builds and checksums every architecture declared in `scripts/release-arches.txt`.

Adding a platform is not a reason to duplicate the full security suite across every matrix cell. Extend the policy/list and focused compatibility evidence, then add native lifecycle coverage where a materially distinct runtime behavior requires it.

## 2. Validation layers

Use the narrowest relevant check first, then the applicable broader layer.

Hosted Go acceptance dependencies are resolved from the actual named proof
entrypoints through test declarations, transitive shared helpers, package
initializers and subprocess test names on both sides of the changed range.
The native AST analysis has no module-resolution or product-build cost;
unavailable/incomplete analysis retains the affected package's hosted proofs.
The inventory regression checks actual workflow/Browser proof names and gate
registration, including the structured program, Local MCP and Cargo root
proof group. The inventory checks literal and grouped Go test selectors
(including whitespace and equals forms) in hosted workflows and the Browser
runner. Unknown selectors fail the lightweight contract rather than being
silently omitted. The installed Local MCP acceptance directly launches a
compiled Executor test binary; its TestMain entrypoint and transitive test
helpers also select installed runtime acceptance. The graph reader batches
exact tree blobs through Git and falls back conservatively on invalid or
incomplete evidence. Explicitly authorized
host-only/manual proofs remain separate.
Both hosted and local lightweight checks consume the same emitted plan;
an unhandled check flag is an error. Manual Python and shell fixture edits
receive syntax checks in that same lightweight consumer, including both
Rust native fixtures. Python is compiled in memory (not executed); scope-level
compilation errors fail without bytecode files. These checks do not allocate
a product build or a separate core acceptance runner. The optional resource JSON manifests retain
their affected-package validation. The worker Local MCP client uses
affected Go packages, the real root worker-identity proof and installed
Local MCP runtime acceptance. Changes confined to public Local MCP
registration/forwarding use affected Go packages and installed runtime
acceptance; shared protocol or broker changes still select their broader
dependencies. README/Operations edits run only a
focused literal installer-command trust check in the existing classifier,
not Stable provisioning or product tests. Local dirty classification preserves
staged/unstaged modes and actual file types and syntax-checks new shell inputs;
it is not exact-commit validation evidence.

### Go correctness

CI and local development share `scripts/ci-change-scope.sh` and
`scripts/ci-go-packages.py`. The Go package plan uses `go list` imports:
production edits select the owning package, transitive consumers and test
consumers; test-only edits select the owning package. Missing/deleted
packages and unknown/shared validation inputs fall back conservatively.
The selected packages receive formatting, vet and uncached race tests;
native arm64 tests run for binary or architecture-sensitive changes.
Go build caches may be reused, but selected behavioral tests run afresh.

For a deliberate full module sweep (not the routine development default):

```bash
test -z "$(gofmt -l .)"
go vet ./...
go test -race -vet=off -count=1 ./...
```

Production binary and installation checks are selected independently.

**Optional development-host maintenance:** the cachemaintenance package covers
preview/apply, native cache markers and leases, nested mount boundaries and
actual Linux worker process-title observation. Run the optional native
regeneration and bind-mount proofs on a suitable development fixture:

```bash
ASA_NATIVE_MAINTENANCE_TEST=1 ASA_NATIVE_MAINTENANCE_MOUNT_TEST=1 go test ./internal/cachemaintenance -run '^TestMaintenanceNative' -count=1 -v
```

Managed disposable scratch tests in the same package exercise explicit
release, retention/pressure, pin/resume, read-only preview, stable identity,
unregistered/malformed data, native child lease after wrapper death,
concurrent first-use publication, discovery overlapping unpublished allocation,
interrupted initialization diagnostics, pressure-only committed-retirement
recovery, concurrent independent allocation/cleanup, Git and symlink preservation,
real unprivileged removal failure/retry and interrupted retirement. The
installed maintenance acceptance uses the actual candidate worker CLI,
manager preview and timer oneshot to reclaim a released fixture and preserve
a pinned fixture until explicitly unpinned. These tests do not change occupied
Agent hosts or prove arbitrary detached native-process quiescence. The native
scratch help and authenticated MCP discovery tests verify that clients can
find the optional workflow, get actionable syntax and distinguish inspection,
preservation, release and maintenance scope without creating resources.
Protocol metadata delivery is not proof of every model's decision quality.
For model-facing changes, verify authenticated initialization, actual tool
metadata/parameter provenance, and representative decision paths: ordinary
versus recoverable execution, file versions and partial writes, job/stage
outcomes versus output EOF, optional readiness, session recovery, and
worker/host/guest and protected credential boundaries. Verify public native
help without allocating resources or starting services. Reuse existing
behavioral acceptance; assess actual client discovery and independent model
decisions separately. Metadata footprint measurements (description, schema
and initialization sizes) are informational; verify the quality criteria in
[Product Specification](PROJECT-SPEC.md#5-client-and-connection-independence)
rather than asserting fixed authored-text length ceilings. Keep actual bounded
result-delivery and resource tests.

The mount proof requires native util-linux user/mount namespaces and creates
its own private namespace and temporary bind mount; no installed cache or
host mount topology is changed. The requested opt-in test fails if the
namespace or mount cannot be established. CI selects the disposable installed
manager/timer acceptance for production cachemaintenance source changes.
`bash tests/installed_maintenance.sh --native-fixture` exercises the same
native-system maintenance functions with isolated shell fixtures, including
pressure-query errors, early stop after pressure relief, historical Snap
revision discovery/revalidation against the native current inventory (including
intentionally disabled current revisions and empty/failed inventories), and
partial-result exit status; the installed acceptance
also runs these fixtures. No actual package or journal mutation occurs in the
fixture mode. These source and native fixture proofs do not establish installed
Dev Server maintenance activation or real workload contention.

If a **heavy development/test command** fails with `ENOSPC` or an explicit spool/audit capacity reserve error, first inspect the filesystem actually holding its scratch/test-state files (for example `df -hT /tmp /var/tmp`), including available bytes versus the reported reserve. Where `/tmp` is a constrained tmpfs and `/var/tmp` is a writable disk-backed filesystem with enough headroom, rerun **only the affected command** with short, per-command scratch paths:

```bash
TMPDIR=/var/tmp GOTMPDIR=/var/tmp go test ./...
# Or, for the local validation workflow:
TMPDIR=/var/tmp GOTMPDIR=/var/tmp bash scripts/dev-check.sh --base origin/main --head HEAD
```

`GOTMPDIR` controls Go command/test scratch; `TMPDIR` also covers `os.TempDir`, directly executed test binaries and other subprocesses. Neither is the persistent `GOCACHE`. Keep paths short for Linux Unix-domain socket pathname limits, honor explicit project/tool requirements, and rely on normal completed-task cleanup. **Do not** globally override temp paths, weaken capacity reserves, clear `GOCACHE`, or delete shared/unknown files to make a test pass. No special temp configuration is needed when the selected filesystem has adequate capacity.

**Direct single-target SQL DML columns:** `TestSQLDirectDMLColumnNavigationAcrossDialects`, `TestSQLDirectDMLColumnNavigationPreservesSafeScopes`, `TestSQLDirectDMLColumnNavigationDoesNotMakeConstantsOrTextColumns` and `TestSQLDirectDMLWorkerCrossFileNavigation` verify PostgreSQL/MySQL/MariaDB UPDATE assignment and DELETE/UPDATE WHERE column links, SQL keyword handling, unknown qualifiers/unsupported whole-statement fail-closed behavior, unprivileged Landlocked cross-file migration definition/references, and stale source/declaration rejection. The real authenticated MCP SDK/Agent/Executor acceptance `TestDirectMCPSQLSelectAliasClientAcceptance` also includes UPDATE/DELETE migration navigation and verifies `DIRECT_SQL_DML_MCP_PASS` before its existing overall PASS marker. This is source/isolated-client acceptance, not a claim that any installed binary or database has been upgraded or queried.

When SQL SELECT alias navigation changes, the Go-scope CI acceptance runs a real unprivileged Worker/Landlock `code_definition`/`code_references` path across multiple Migration files, and a separate bearer-authenticated direct MCP SDK/Agent/Executor path for `SELECT/JOIN` aliases. The CI job also runs the existing direct-DML, column, constraint and source-history Worker tests with the same trusted ripgrep/Landlock prerequisites and requires each named PASS. It explicitly rejects a skipped worker/MCP test and requires the direct-client `DIRECT_REAL_SQL_ALIAS_MCP_PASS` marker, matching the exact candidate HEAD/tree. These run on disposable isolated fixtures and never connect to a database; they prove source-integrated protocol behavior, not a refreshed installed Stable or a ChatGPT UI. Unavailable `/usr/bin/rg` or Landlock v2 cannot be reported as an acceptance PASS.

The main CI job additionally requires **non-skipped real worker/Landlock SQL materialized-view navigation** when SQL or its shared runtime dependencies change: it executes `TestSQLMaterializedViewWorkerCrossFileHistory` under `ASA_REQUIRE_SQL_MATERIALIZED_WORKER=1` and checks the named verbose PASS, refusing SKIP. Unlike the regular nonverbose package suite, this verifies actual unprivileged helper invocation, bounded cross-file search, source versioning and PostgreSQL migration lifecycle/ambiguity behavior on the exact PR HEAD. The strict test mode rejects missing Landlock v2 or trusted `/usr/bin/rg` instead of treating missing prerequisites as success. On the disposable CI Ubuntu runner, the test job provisions the signed distribution `ripgrep` package *only if the trusted system path is absent*, then checks every executable-path component for root ownership, writable modes and symlinks; this does not change any installed Agent host. It does **not** establish installed Agent or live database behavior.

After trusted ripgrep provisioning, the same CI job also enforces **non-skipped ordinary PostgreSQL relation-move Worker/Landlock acceptance** through `TestSQLPostgresOrdinaryMovesRealWorkerDefinition` with `ASA_REQUIRE_SQL_ORDINARY_WORKER=1`. It requires a non-root Worker, Landlock ABI v2 and trusted `/usr/bin/rg`; CI checks explicit PASS for schema move, VIEW rename and TABLE rename and rejects a SKIP. A native arm64 portable unit run may still skip unavailable optional search dependencies, but that is never counted as meeting the separate mandatory Ubuntu Worker gate.

Configurable worker-command, persistent-task, persistent-service and shared stdio-session slot regressions prove validated auto/1..64 and 1..64 per-kind admissions, CPU-aware command defaults, unchanged root command isolation, protected high-water restart recovery, inventory/log/audit space reservations, operator persistence, installed-runtime visibility, and safe rollback.

The opt-in `tests/installed_runtime_settings.sh` acceptance runs only on a freshly installed disposable GitHub Actions Ubuntu runner, after private bearer activation. It uses real systemd Agent/Executor services, privileged `runtime-set/reset`, authenticated direct MCP calls and actual worker/job/transfer operations to distinguish persisted settings from effective behavior: eight concurrent worker commands, eight real tasks downscaled to one without cancelling existing units, independent service admission (source-level 64-task/64-service boundary proofs). Mixed LSP/DAP plus recovered Terminal registry proofs also cover cross-restart 64-slot occupancy, 64-to-1 downscaling, non-double-counted Control Mode reconnects, concurrency with newly published scope reservations, invalid root-owned record fail-closed behavior, and optional real tmux reconnect/close with exact owner and epoch checks, transfer quota exhaustion and abort recovery, 10-second command timeout followed by reset, and one-shot real restart-failure rollback. It must never run on occupied Development/Validation servers and does not prove client-specific ChatGPT UI refresh or arbitrary host crash recovery. The separate hermetic `tests/operator_menu.sh` drives a real pseudo-TTY to exercise narrow-console presentation, nested Back/Cancel paths, invalid inputs, no-color output, and failure isolation without privileged mutations. It is independently selected and run alongside the separate runtime-settings and presentation contracts when affected; it does **not** replace real first-install console acceptance.

The executor-foundation tests specifically exercise separate bounded worker/root capacity, immediate and bounded-wait admission, structured resource-limit results, bounded timeout selection, graceful TERM/KILL process-group cancellation, same-process-group background cleanup, peer-close context cancellation, and both sides of the private executor response-frame limit. The command/jobs tests additionally cover production-time head/tail output bounding, binary-safe base64 results, physical persistent-log bounds with logical retention offsets, protected command-file consumption, idempotent retry/conflict behavior, raw-command absence from Agent-created systemd argv/audit/idempotency claims, and fail-fast persistent-job capacity, replay admission enforcement, interrupted-job reconciliation, and bounded terminal-artifact retention. Recovery regressions specifically cover failed `systemd-run` with a loaded-but-inactive unit, authoritative active-unit state dominating worker-writable numeric/unknown status markers, command-handoff retirement across runner setup/validation failures, surfaced terminal-cleanup errors, and shared lifecycle-lock exclusion held through persistent-job launch. These tests complement, rather than replace, the privileged lifecycle/security jobs. Issue #264 regressions use authenticated isolated executor connections to reproduce two-slot contention, verify short-operation progress, disabled/full/expired waits, cancellation before a worktree mutation, explicit idempotent recovery, independent root capacity and conservative transport replay classification. The disposable installed MCP test additionally exercises real CPU- and I/O-style worker holders with the same two-slot profile, compares disabled and enabled wait, and observes aggregate contention counters.

The DAP recovery regression `TestDAPWorkerContentionDoesNotParkRecovery` exercises a broker-owned session with pinned source checks, both worker slots occupied and the maximum configured wait. Concurrent recovery must not wait for ordinary worker admission; the existing source/ownership checks and verified broker cleanup still apply.

For the retained-input resource comparison (not a mandatory per-CI benchmark), run as the ordinary unprivileged development account on a sufficiently provisioned Linux host:

```bash
TMPDIR=/var/tmp GOTMPDIR=/var/tmp ASA_WORKER_ADMISSION_MEMORY_PROBE=1 go test ./internal/mcp -run '^TestWorkerAdmissionMemoryComparison$' -count=1 -v
```

This builds the actual Agent and a separate test Executor process using the production authenticated server and helper path, with two task-local reservations rather than privileged host workloads. Fresh processes per mode compare disabled and enabled waiting for two concurrent workspace edit batches of 2.25 MiB each (three 768 KiB files). Linux /proc reports RSS and per-process lifetime VmHWM, with baseline, saturated and post-recovery observations. The probe checks the actual waiter count, full-queue refusal, cancellation without a file mutation, and successful release of the other request. RSS includes the Go runtime, HTTP/JSON processing and allocator retention; a single sample is not an exact heap-retention measurement, a general memory ceiling, or an AI billing result. No process-memory threshold or extra payload cap is enforced by the probe.


### Shell syntax

CI validates the established installer, updater, uninstaller, management, release-builder and security-test paths. `tests/stable_bootstrap.sh` also syntax-checks the stable bootstrap before exercising it behaviorally.

**Privileged installer path-trust source acceptance (Issue #188):** The candidate root installer refuses symlinked, non-root-owned, group/world-writable or hardlinked executable/management destinations and refuses untrusted root `PATH` entries **before lifecycle locks, package operations, binary replacement, credentials or service activation**. `tests/privileged_install_paths.sh` exercises the exact production preflight functions against private root-owned `/run` fixtures (secure positive; writable/non-root/symlink/hardlink/missing-parent negatives), and extracts and runs the actual installed-helper generator there, checking generated script syntax, safe update planning and confirmation-gated purge refusal without changing installed services. Remediation of the independent review's privileged command-search findings additionally covers lossless PATH parsing and control-character rejection, selected command leaf ownership/mode and resolved symlink ancestry (not merely PATH directory modes), supported trusted `/run` command shims, and both successful/denied full root `--check-platform` invocations without executing an unsafe `tr`. Root-mode command target trust is checked before any normal PATH-resolved tool use and again after provisioning optional packages; non-root platform probes retain their existing contract. The root-trust workflow additionally verifies that the full installer `--check` fails on the GitHub image's untrusted destination, when present. Only then does `scripts/ci-prepare-trusted-install-paths.sh` normalize known `root:root` `/usr/local/{bin,sbin,lib}` **on an expressly GitHub-hosted disposable runner**. The production installer never repairs shared real-host directories automatically; an unsafe operator host must be examined and remediated separately. The installed management wrapper regenerates those root path and selected-command predicates from the installer and checks its own path plus management/update/uninstall/startup helper paths before a lifecycle lock or helper execution. A CI-only, explicitly disposable installed test rejects post-install writable library drift, checks no config mutation, and verifies that an early sanitized management wrapper prevents inherited Bash startup files and exported functions from reaching root-owned Bash command shims, while retaining an inherited test credential FD3. The installer also embeds these existing root-path/PATH/selected-command validators and an early Bash-environment scrub into the installed direct `update.sh` and `uninstall.sh` entrypoints, before state reads, confirmation or lifecycle mutation. Because the direct updater later executes the active Agent by absolute pathname for credential compatibility, its generated preflight additionally checks `/usr/local/bin/ai-server-agent` ownership, regular-file type, executable mode, leaf and ancestor permissions, symlink and hardlink safety; a genuinely absent binary remains eligible for recovery planning, never for execution of untrusted existing bytes. The disposable regression exercises direct helper leaf/ancestor drift, active Agent executable leaf/ancestor drift (including an offline-guarded non-plan update), unsafe selected commands, safe update planning, noninteractive uninstall refusal, trusted Bash child isolation with synthetic FD3, and preservation of configuration, credential store, installation identity, and service health. These guards require a still-trusted installed entrypoint and its `#!/bin/bash -p` interpreter: replacement before root launch or deliberate execution via an interpreter ignoring the shebang cannot be prevented by an internal guard. Older rollback installers are refused by the protected Stable updater unless they carry the verified installed privileged-lifecycle contract; direct execution of an old script remains outside the supported recovery route. The source-mode `AI_SERVER_AGENT_BINARY` override now uses the same root path, executable leaf and ancestor validation before packages, lifecycle locks or execution of the candidate for credential compatibility. Root CI stages its original build into a root-owned `/run` directory before passing the override; the disposable installed regression verifies a trusted full `--check` plus unsafe writable leaf/ancestor, symlink, hardlink, missing, non-executable and relative-path refusals without touching live services. A source binary's original authored code/content must still be trusted by the operator; filesystem ownership validation is not a cryptographic source-provenance guarantee. These source checks are not a published Stable security guarantee or a real installed-client proof.

**Installed systemd restart-time trust (Issue #188):** The installer generates the root-owned `ensure-lifecycle-lock.sh` startup helper with the already-reviewed pathname and selected-command predicates embedded. The privileged Executor continues to create the root-only lifecycle lock **only after** validating the active Agent executable leaf and its full ancestry. The non-root `aiagent` service invokes the same installed helper in a **read-only** `--verify-agent-binary` `ExecStartPre` mode under its existing `User=aiagent`, `NoNewPrivileges=true`, `ProtectSystem=strict` constraints; this mode never creates lock state or elevates privileges. The real root-installed disposable CI regression verifies the exact systemd units, unprivileged trust check, denied service launches after writable leaf/ancestor drift, security diagnostics, restoration of permissions and service health, and preservation of installed configuration/credentials. The guard requires a still-trusted installed helper and OS execution roots; it cannot stop a privileged attacker replacing its own inode before start or attest the original authored binary bytes. A successful guard does not change source/release compatibility or supersede a runtime-inode binding. Historical installers can restore older helpers without these checks, so the protected Stable updater must reject releases lacking the hardened installed lifecycle/startup trust contract.

CI selects work by the exact base-to-head change, rather than running all
acceptance suites after every edit:

| Change | Selected validation |
| --- | --- |
| Ordinary text edits in README, AGENTS, SECURITY, LICENSE, .gitignore, Markdown under docs | No product test, build, Security fixture or artifact. Only lightweight change classification to retain required check contexts. |
| Ordinary Go test | Owning package; opt-in hosted fixtures additionally select their real acceptance gate. |
| Go source | Affected package and consumers; binary/native checks when the Agent binary is affected. |
| SQL, LSP, Terminal, transfer or Browser code | Relevant real worker, gopls, tmux, Landlock or Chromium proof; shared runtime changes select affected paths together. |
| Ordinary Go comment-only edits (same regular file, identical native token stream, formatted source) | No product tests or builds. The preinstalled Go lexical scanner proves the change; directives, block comments, raw-source-dependent files and unproved changes retain normal scope. |
| Literal existing manager menu labels only (number, intent, file mode and all other lines unchanged) | Shell syntax and focused terminal presentation; no binary build or installed/security suites. |
| Installer, manager, updater, release builder | Relevant platform, installed lifecycle, credential, operator, transaction or Stable trust proofs. |
| Automation implementation | Classifier/reuse/Go planner validation and affected CI contracts. Workflow or routing changes receive the conservative full plan. |
| Unknown executable/data input | Conservative validation; a new file is not exempt merely because it is under docs. |

The protected `test` job requires success from every selected core, Go and
Browser acceptance job. Classification failure overrides any evidence-reuse output, even if the failure occurs after that output was written. Irrelevant protected jobs, including the three
literal Debian check names, skip before a runner is allocated. Each classifier, exact-tree reuse and Go-package planner test runs only when its automation changes, not on ordinary commits. Manual fixture syntax and optional resource metadata checks follow the selection described above; actual provisioned adapter acceptance remains host-specific.

The dedicated release marker is `scripts/release-candidate-version.txt`.
A release-preparation change builds version-matched candidate artifacts.
Ordinary code and prose do not request publication artifacts; the release
marker and selected packaging inputs request them. To prepare or regenerate
an artifact, dispatch **CI** on `main` with the default
`full_validation=false`. The classifier verifies the latest successful
exact-SHA main-push CI and Security runs first, then selects only the existing
release artifact contract (no unrelated platform, Go regression, installed
lifecycle or Browser suites). If those push proofs are missing, pending or
failed, resolve them before preparing an artifact. Use `full_validation=true`
only for deliberate full runtime regression. A dispatch does not replace
main-push evidence: publication still requires both successful exact-SHA
main-push runs, an intact matching artifact and the separate operator
authorization/Release workflow.

Installed profile, runtime, console and Go-environment acceptance are selected separately. They share an exact-candidate disposable installation when jointly selected; hermetic operator fixtures also run independently. Credential compatibility and real migration/rollback share one historical source/binary fixture, with independent scenario checks. Browser E2E runs actual pinned-runtime and root/mapped-UID proofs; ordinary broker/MCP assertions belong to scoped Go tests, not a second E2E run.

The installed runtime fixture reads the effective systemd start interval and burst, reserves an extra start for rollback and waits only when its conservative budget is exhausted. Unknown/unusable policy retains the previously validated pause. No service limit is changed or counter reset. Profile and console tests retain their independently required timing. The complete selected Go/race and Browser/ARM64 acceptance can run in parallel with this lifecycle.

This is validation selection, not risk classification: a task that is HIGH/HIGH_ASSURANCE still follows its accepted review/evidence contract even when one unrelated suite is provably irrelevant. Existing job/check names stay stable; a skipped irrelevant job is not evidence for a required high-risk surface.

### Avoid repeated tests after an identical PR merge

Pull requests remain the **normal evidence owner**: required Go/race, security, host/architecture and lifecycle tests run as selected by the existing fail-closed path classifier. Those check names and branch protection still gate merging. `push` to `main` remains enabled because an explicitly dispatched immutable stable release requires successful **main-SHA** CI and High Assurance Security workflow runs and an exact-main-SHA release candidate artifact from that CI run.

For a PR synchronization, both workflows may first prove successful CI and Security for the exact previous head of the same open same-repository PR, against the same integration base. They require a descending head transition, coherent complete run evidence and a genuinely smaller incremental plan (no added gates or Go targets). GitHub may project the current PR head into a historical Actions run link; reuse requires the immutable prior run SHA, the exact event-derived run title and a coherent same-PR/base link. The new head then receives the classifier's previous-head-to-current-head validation; already validated unchanged inputs are not repeated. A docs-only follow-up to a code PR therefore needs only classification/provenance. Missing, failed, pending, ambiguous or stale evidence, a changed base, a widened scope or a non-descending update retains normal base-to-head validation. A scope/workflow change that requires the full plan is never reduced merely by having an earlier successful run. Exact-main artifact and independent-review requirements are unchanged.

On a main push, both workflows first execute the small, read-only `scripts/ci-reuse-pr-validation.sh` proof. To safely reuse the PR result, the script requires all of the following:

- A single normal non-force/non-creation main push whose new commit is either a squash commit or a two-parent merge commit based on the exact previous main. For a two-parent merge, the second parent must exactly match the validated PR head. The uniquely associated merged same-repository PR must record that previous main as its pre-merge base. GitHub's commit-to-PR association endpoint is paginated: the selector explicitly fetches page 1 (at most 100 items) and probes page 2. It accepts page 1 only when its array has fewer than 100 items **and** page 2 is explicitly empty; a full page, nonempty page 2 (including unrelated PRs), missing/malformed response, or API error forces full main validation. This bounded two-page proof deliberately sacrifices optimization for unusually large association sets rather than assuming uniqueness from incomplete API data;
- The merged commit's **Git tree** exactly equals the tested PR head's Git tree, and that PR head contains the parent, so the PR synthetic merge could not introduce untested base changes;
- For each workflow, all pre-merge runs on the same source head SHA/ref, workflow and repository are examined BEFORE the latest result is selected. Each run is classified as exact merged PR, provably foreign PR, or unresolved. A provably foreign run cannot mask a failed/missing exact run, while even one unresolved pre-merge candidate forces full validation rather than allowing an older exact green run to survive. The latest exact run/attempt must be unique, successful and completed before merge.
- GitHub's Actions API sometimes clears `workflow_run.pull_requests` after PR merge. New CI and Security PR runs therefore persist GitHub-event-derived (not PR-title-derived) PR number, base ref and exact base/head SHAs in their persistent GitHub-generated `run-name`. The proof uses the unambiguous `pull_requests` association when present; if that array is **exactly empty**, it may fall back only to an exact canonical event-generated run title. Missing/malformed, contradictory, multiple or foreign linkage always forces full main tests. Older PR runs without this new durable identity may legitimately take the full-validation path once during rollout;
- GitHub API results must be complete (explicit second-page emptiness for commit-to-PR links, and complete run-list counts for workflow evidence) and coherent for event, SHA, repository and workflow, including timestamps and attempt numbers. Tied latest exact runs or multiple associated PRs claiming the same merge are ambiguous. Missing, failed, stale, contradictory or unavailable evidence always returns the false reuse decision, triggering the original full validation.

With complete proof, the already-validated jobs do not repeat on the
identical main tree. Required names remain unchanged. If release packaging
is selected, `main-release-artifact` builds and checks the exact main-SHA
artifact (the embedded revision differs from the PR head); otherwise no
artifact is built. A direct push or incomplete proof receives the applicable
change-scoped validation instead.

This distinction does **not** waive a security-sensitive change's author-separated HIGH_ASSURANCE review, a new candidate's exact-head CI, the Release workflow's publication controls, or tests whose actual assumptions changed.

### Native lifecycle integration

The main CI workflow performs a real privileged lifecycle on an Ubuntu 22.04 amd64 GitHub runner, and the dedicated arm64 job performs native build/install/systemd/root-boundary validation on an Ubuntu 24.04 arm64 GitHub runner. The deep amd64 lifecycle covers:

1. install a locally built Agent binary;
2. verify both systemd services are active;
3. verify the installed management/update paths;
4. execute root trust-boundary tests;
5. prove uninstall cannot acquire the exclusive lifecycle lock while a persistent-job-style shared holder exists;
6. create a real transient `ai-job-*.service` guard fixture and prove safe uninstall refuses while it is active without stopping that work;
7. stop the fixture, then safe-uninstall and verify preserved Agent data/users/workspace;
8. reinstall;
9. purge and verify Agent-owned config/state/log/runtime and `aiagent` are removed;
10. verify `aiworker` and `/srv/ai-workspace` remain.

A separate first-run test proves that choosing "Configure later" is a successful core installation, not an installer failure.

## 3. High Assurance Security workflow

`.github/workflows/security.yml` is the stronger validation path for the high-risk surfaces.

### Managed OpenAI Tunnel

`tests/openai_tunnel.sh` uses root-owned temporary files, production manager functions and a synthetic systemctl/health fixture, with no host mutation. Run on a disposable CI runner as root or in a root-mapped unprivileged user namespace. It checks file modes, foreign-unit refusal, credential preservation/reuse, unit wiring, failed activation rollback, switching, revocation, exact prior lifecycle restoration, ordered Cloudflare recovery, interrupted journal cleanup and downgrade preparation. It does not prove installed systemd operation.

`python3 tests/openai_tunnel_native.py /path/to/verified/tunnel-client-runtime` exercises the exact pinned native Runtime against a synthetic loopback control plane and MCP server. It verifies successful polling, authenticated forwarding, request-header override rejection, Unix health, no owned TCP listener and no fixture secrets in argv/environment/logs. Verify upstream archive/SBOM/digests and Sigstore provenance before supplying the binary. This is not live OpenAI account acceptance. The native installed acceptance fixture `tests/openai_tunnel_installed.py` runs in disposable AMD64/ARM64 systemd CI after exact-candidate installation. It substitutes only a synthetic loopback control-plane URL, checks real service credential handoff, unauthorized rejection, protected files and no TCP listener, enabled Tunnel recovery after core stop/start and unexpected exit, interrupted initial response recovery by the same operation ID with exactly-once effects and complete job output, key-rejection rollback, same-listener switch without core restart, changed-listener activation, disabled Tunnel behavior, reinstall, safe uninstall/reinstall, and purge. AMD64 also injects a late failure after actual historical executable/helper replacement, verifies restoration of the exact prior installation, and tests the successful compatible pre-Tunnel Stable rollback and explicit reactivation. The dedicated tunnel_lifecycle_changed CI gate selects this proof for actual lifecycle dependencies, not unrelated menu/prose changes. It verifies systemd 249 compatibility using the standard CREDENTIALS_DIRECTORY file path interface (available since systemd 247). Actual ChatGPT connection and authorization remain separate account-specific evidence.

### Cloudflare transaction behavior

`tests/cloudflare_transaction.sh` exercises production shell functions with a mocked Cloudflare provider. It covers, among other things:

- manager-side fresh-install bearer handoff via one-use fd without the deleted `mcp.authorization` legacy file, acceptance of both newline-terminated and EOF-only bearer framing, empty/wrong credential fail-closed behavior, and authenticated PUBLIC MCP initialize verification;
- rollback of transaction-created resources;
- preserved recovery state after incomplete rollback;
- current-representation fingerprints before destructive cleanup;
- response-lost DNS/rule create recovery with durable nonce + semantic fingerprint;
- response-lost Origin CA discovery by generated CSR plus complete create-semantic fingerprint and exact-certificate-ID re-read before revoke;
- fail-closed handling of DNS/rule/certificate representation drift, exact-ID read failure, and competing lookalikes;
- recorded Rule-ID ownership checks independent of mutable `ref`, with drift blocking replacement creation;
- marker-based response-lost Rule recovery independent of `ref`, followed by full durable fingerprint verification before deletion;
- exact-rule cleanup rather than deleting a shared Ruleset container;
- management-lock exclusion behavior.

`tests/fresh_cloudflare_handoff.sh` runs on the disposable High Assurance Security runner after a clean fixture teardown. It uses the actual production `install.sh` with noninteractive Cloudflare selection and the locally built Agent binary; the newly issued active MCP credential crosses the real installed manager process boundary on FD3, is verified against the live loopback Agent, and never touches the obsolete plaintext Authorization file. The test deliberately withholds the Cloudflare API token file, asserts a successful *pre-provider* credential check and an expected stop at token acquisition, and verifies that no Cloudflare journal/TLS resource was staged and that local Agent and Executor remain healthy. The fixture is purged on exit. This is a production installer/manager behavioral acceptance, **not** a live external Cloudflare API or native ChatGPT client acceptance. The required success marker is emitted only after successful authenticated local MCP verification, so a missing/corrupt FD3 or the original stale-file path fails the test.

`tests/cloudflare_rulesets_pagination.sh` is retained as the historical test filename, but the production contract it now exercises is phase-entrypoint discovery rather than broad Rulesets pagination. It verifies direct zone phase-entrypoint reads for `http_request_origin` and `http_config_settings`, authoritative 404-as-absence handling, provider-error propagation, entrypoint/rule schema validation, malformed successful exact-Ruleset responses, duplicate Rule IDs, and valid exact/empty Ruleset lookups. A malformed or ambiguous provider representation must never become proof of absence.

The Cloudflare provider is mocked. This is behavioral testing of production transaction/recovery code, not a live-zone integration test.

### Crash recovery

`tests/cloudflare_crash_recovery.sh` performs real process `SIGKILL` after mocked remote creates have committed but before the POST response returns. The durable pre-POST journal and local rollback snapshot must survive, and a fresh process must recover through the production discovery + exact-representation re-read/delete path.

The crash suite covers both:

- DNS response-lost create using the Agent nonce/marker and exact semantic fingerprint;
- Origin CA response-lost create using the generated CSR for discovery, a complete `csr`/hostname-set/`request_type`/`requested_validity` fingerprint, exact certificate-ID GET, and representation-checked revoke.

`tests/cloudflare_phase_recovery.sh` performs real `SIGKILL` + fresh-process recovery at durable local/commit boundaries, including:

- local mutation while phase is `applying`;
- persisted `rolling_back` recovery;
- `committing` with matching trusted managed state;
- `committed` finalization;
- malformed/contradictory journal rejection;
- pending kind/phase/identity relationships;
- required Origin CA pending semantic fingerprint evidence;
- terminal-state consistency.

### Root trust boundary

`tests/root_trust_boundary.sh` and `tests/root_trust_migration.sh` exercise hostile legacy layouts, symlink/replacement attempts, root-only control state, root-controlled state containers and the global lifecycle lock.

The lifecycle overlap tests use the installed management wrapper and the real `/run/lock/ai-server-agent/management.lock` namespace to verify that configure/update/install/purge cannot overlap before mutation. Privileged lifecycle CI also clears that volatile namespace to model reboot, verifies executor startup recreates the root-only directory/file, proves symlinked unsafe state fails closed, and then repeats the shared-vs-exclusive exclusion checks.

The deterministic Stable bootstrap fixture runs once in High Assurance Stable provenance, not as part of every installed root-trust fixture.

### Privileged shell isolation

Go tests exercise root command environment isolation and the persistent-job command construction. The current persistent-job isolation test uses a fake `systemd-run` command to inspect/execute the generated invocation.

Selected installed-runtime CI exercises actual authenticated MCP persistent-job launch, root/worker identity, retained stdout/stderr, restart recovery and managed rollback through the production runner (`tests/installed_runtime_settings.sh`). The native lifecycle check also probes a real transient job after volatile runtime recovery. The opt-in `tests/integrated_data_path.py` fixture below adds broader concurrent resource/data-path evidence on a dedicated Linux/systemd host; it is not part of every ordinary CI run.

Plan contract tests: `go test ./internal/executor -run '^TestJobPlan'`. For independent native PID1, authenticated multi-principal MCP, plan recovery, stop, late output, rollback preflight and a repeated native Python workflow comparison, run `sudo python3 -B tests/integrated_data_path.py /absolute/task/path/candidate --plan-only` on the isolated task-owned host. It reuses the private fixture, candidate digest, exact unit cleanup and independent credentials; it never replaces the installed control plane. Its wire-client result is not native connected ChatGPT qualification. Compare the fixture's observed calls/response bytes/wall and allocated data only; no generalized timing/token/cost claim. Installed runtime CI separately verifies candidate plan schema and stage output through the real installed service.

### Integrated resource-governance acceptance

Completed Issue #42 preserves the accepted resource/data-path contract and exact-run evidence for these opt-in fixtures. Native client typed-artifact work is conditional under #99, not an unresolved #42 or closed #59 test-program gate. These opt-in fixtures prove boundaries that ordinary unit tests cannot exercise together. Build the supplied candidate and test binaries as the ordinary development user after inspecting the source; execute only the identified fixtures as root on a dedicated test host with the existing `aiworker` account:

```bash
CGO_ENABLED=0 go build -trimpath -o /absolute/task/path/candidate ./cmd/ai-server-agent
go test -c -race -o /absolute/task/path/executor.test ./internal/executor
go test -c -race -o /absolute/task/path/browser.test ./internal/browser

sudo env GOMAXPROCS=1 /absolute/task/path/executor.test -test.run '^TestIntegratedExecutorCapacityAndDataPaths$' -test.v -test.timeout 60s
sudo env GOMAXPROCS=4 /absolute/task/path/executor.test -test.run '^TestIntegratedExecutorCapacityAndDataPaths$' -test.v -test.timeout 60s
sudo python3 tests/integrated_data_path.py /absolute/task/path/candidate
sudo env AI_SERVER_AGENT_BROWSER_ACCEPTANCE_RUNTIME=/absolute/task/path/verified-runtime AI_SERVER_AGENT_BROWSER_ACCEPTANCE_WORKER=aiworker /absolute/task/path/browser.test -test.run '^TestBrowserPinnedRuntimeAcceptance$' -test.v -test.timeout 90s
```

The race builds need a C compiler; Python 3 is only a dependency of this optional test fixture. Neither is added to the Agent's core host footprint. Without the opt-in environment/privilege prerequisites, the Go fixtures skip; a skip is not live acceptance evidence.

- The executor fixture saturates separate worker/root budgets with noisy commands, concurrently reads regular-file ranges and a growing retained job log through the real Unix-socket handler/client, then verifies capacity recovery. The one/four `GOMAXPROCS` cases exercise different admitted capacities, rather than duplicate the same proof.
- The MCP/systemd fixture launches its own loopback MCP server and root executor with temporary credentials/state. It measures complete small output and bounded head/tail wire responses, binary/ranged-file behavior, real job replay/conflict/capacity, logical log retention and job survival across restart of those fixture processes. It preserves unrelated active jobs and stops only its own transient units. It never installs, updates or restarts the connected Agent services. If cleanup cannot be verified, it retains the fixture for recovery.
- The browser fixture uses a verified task-owned copy of the pinned runtime with its own socket/profile/state. It verifies shared cookies/storage, default TLS and a scoped exception, timeout/busy/recovery, bounded output and disposable-artifact refusal. Its reconstructed manifest proves runtime execution compatibility, not `browser_setup` provenance or convergence; existing setup behavioral tests cover those separately. Verify copied runtime versions, locked dependency identities and browser content-tree hashes against the release manifest before running it.

A successful direct wire fixture is not proof that every supported AI client can see `structuredContent`. Issue #42's direct-client/resource acceptance is complete; model-visible preview, fallback, binary/artifact and client-budget gaps belong to #99 only when real clients expose a material unmet need. Wire-size tests and small text-fallback unit tests are useful but cannot replace current-client evidence; do not increase the global frame cap to compensate.

### Bounded privileged file path

Metadata-first workspace_stat tests require size/version-only results without payload bytes for empty, binary and multi-GiB sparse files, bounded windowed reads with exact version, plus rejection of stale versions, symlinks, FIFO and traversal. This uses the same worker-only Landlock/openat2 authorization boundary; real model-visible native typed-artifact capability remains conditional under #99. Go tests exercise the root file-tool data contract without broad host mutation: ranged reads, raw offsets/continuation metadata, binary base64 encoding, file-version consistency conflicts, the 1 MiB read/write bounds, atomic replacement, mode preservation, `must_not_exist`, missing-parent refusal, symlinked protected-path approval, final-symlink rejection and FIFO/special-file rejection.

The staged worker binary-transfer suite covers 110-byte, 32 KiB, over-5 MiB and 33 MiB fixtures, per-chunk and whole-object SHA-256, idempotent begin/chunk/commit, durable offset+SHA-256 preparation checkpoints, stale destination and integrity refusal, mismatched replay, disk/session quotas, terminal retained-data accounting, expired/aborted state, symlinks, traversal and principal/workspace/destination mismatch. Disposable child processes use real `os.Exit` fault injection after `begin` mkdir/data/manifest, after prepared temp creation, before and after a prepared window checkpoint, after commit intent, after rename but before durable receipt, and after aborted/committed receipt but before disk cleanup; later calls prove exact byte identity and forward progress without re-copying checkpointed windows or double-publishing. Crash/GC tests additionally prove `begin_after_mkdir` and `begin_after_data` material reservations survive independent GC and reject a different-material same-key request, then expire and release the key. Controlled >2-second stalls at begin and chunk checkpoints verify fresh TTL assignment. An `O_TMPFILE` crash before the durable inode journal exposes no named file; after the journal, both before-link and after-link crashes recover. Substituting an unrelated worker-owned regular file at the deterministic name after the pre-journal crash proves `commit`, `abort`, and GC all fail closed without deletion. For existing-file atomic replacement, real killed child tests inject a concurrent rename just before exchange, kill immediately after RENAME_EXCHANGE and after verified rollback, and prove status recovery restores the competing inode and journals terminal `conflicted`; another test requires durable `exchange_verified` before deleting the displaced original, and missing displaced proof refuses committed success. A dedicated no-client-traffic GC test proves expired staging and target temp cleanup, including expired interrupted existing-file replacement rollback. `TestWorkspaceTransferActualWorkerHelperLandlock` compiles the current Agent and exercises real aiworker self-exec/Landlock including multi-window commit and startup periodic expiry; in ordinary unsupported environments it skips, but the exact-candidate CI proof sets `ASA_REQUIRE_TRANSFER_LANDLOCK=1`, fails if the platform lacks Landlock ABI v2 and explicitly rejects a skipped acceptance. Source-side success is not proof of installed Stable, native ChatGPT attachment handling or typed model content. Fixture dimensions are not product-wide file ceilings.

The optimistic existing-target path also has deterministic commit-boundary race hooks used only by executor tests. Regression coverage replaces the destination after the final precondition lookup but before commit and proves exchange/identity verification restores the concurrent object and returns `file_changed`; replaces the pathname after the Agent commit but before final verification and proves the result is `unknown_completion`, never `written`; verifies unchanged versioned replacement still succeeds; and verifies a new destination appearing at commit time is preserved by `RENAME_NOREPLACE`.

The implementation resolves parent directories and read targets through stable file descriptors, so the tests assert behavior through the same production helpers rather than a separate mock path. Repository CI/race runs own the broader exact-head evidence; #99 still requires direct AI-client presentation and typed-artifact acceptance.

### Terminal bounded output wait

The optional Terminal read-wait work is tested with `TestTerminalReadWaitInputAndDefaultBehavior`, `TestTerminalReadWaitWakesWithoutBlockingWrites`, `TestTerminalReadWaitObservesLifecycleAndProtocolFaults`, `TestTerminalReadWaitAfterRecoveredAttachment`, and `TestTerminalReadWaitLegacyExecutorCompatibility`: these cover unchanged immediate reads, rejected negative/oversized waits at both the public Agent and Executor boundaries (including when the Agent talks to a pre-feature Executor that ignores unknown fields), supported boundary waits 1/2000, bounded concurrent waiter admission, immediate reads during a wait, output wake, empty expiry, retention gaps, changed epoch, protocol failure and disconnect, plus authenticated MCP/Executor version-skew refusal. `ASA_TEST_TMUX_BIN=/usr/bin/tmux go test ./internal/executor -run '^TestWorkerTmuxReadWaitReceivesLaterInput$' -count=1` uses disposable real worker tmux to verify a delayed writer can wake a sleeping read without process-wide blocking; it is source/test-host evidence, not installed root/connected-client acceptance.

### Bounded browser path

Go tests cover the browser slice without mutating a live external site or installing host packages. They verify the 128 KiB script bound, 90-second default/five-minute maximum timeout contract, fail-fast browser mutex semantics, setup approval boundary, secure TLS default plus explicit request-scoped exception, temporary-file script handoff, per-run working-directory confinement for ordinary relative artifacts, the 256 MiB disposable-data cap plus state-filesystem reserve, lifecycle-lock exclusion for both full setup and already-current cleanup, disposable cache cleanup contract, exact embedded Playwright lock/integrity pins, architecture-specific browser content-tree digests, and the pinned runtime convergence command, single-backup crash recovery, and fail-closed ambiguous-backup handling.

A synthetic runtime fixture verifies that `browser_status` requires the desired manifest, actual Node version, exact Playwright package version, Playwright Chromium/FFmpeg metadata, expected installation markers, and the architecture-appropriate Chromium/headless-shell/FFmpeg executables as non-symlink regular executable files before reporting ready. MCP discovery tests verify `browser_status`, `timeout_ms`, `ignore_https_errors`, shared-profile disclosure, TLS-default disclosure and typed structured browser output. Exact-head CI owns the race-enabled Go test pass and supported-platform lifecycle matrix. The opt-in pinned Chromium test in internal/browser/session_capture_test.go uses only a loopback fixture to prove that an actual trace ZIP exceeding the former 512 KiB cap is retained as one session-named inode, fully reconstructed through all SHA-256 checked 8 KiB windows past the old 128-command limit, rejected and reclaimed on in-place mutation, and deleted on standalone session close. The same real pinned Chromium fixture also proves that an image over 256 KiB at the requested JPEG quality is refused by default and that opt-in `fit_quality` can recover a bounded, decodable image of the same viewport crop while reporting the actual lower quality; previously oversized 32 KiB screenshots now succeed without rescaling or silently lowering quality. A fixture-only 8.5-second delayed screenshot with the real pinned Chromium asserts exactly one default attempt with its original 10000ms Playwright timeout; the fitting path remains independently bounded. `TestBrowserSessionCaptureLegacyRunnerOneShotCompatibility` exercises BASE runner ready/capture_meta (no fit support/quality) through the HEAD Executor, with a known unsupported fitting refusal that does not strand the session; malformed new-runner metadata and off-ladder quality are rejected. `TestBrowserSessionCaptureLegacyExecutorCompatibility` exercises the HEAD Agent through the BASE Executor strict JSON input and legacy output (no capture_quality), including explicit optional quality and unsupported fitting. `TestBrowserSessionCaptureMCP` additionally verifies the old response never displays fabricated quality=0 in the real MCP SDK typed-image path. The revised text-only delivery contract uses official MCP SDK tests: an explicit JPEG between 32 and 64 KiB returns complete SHA-labeled Base64 text even with the unrelated 32 KiB generic diagnostic fallback, a larger JPEG is refused without partial text, and typed image content remains default without duplicate image bytes in structured metadata. New DAP wire frames support 256 KiB while real replies and code-inspection semantic results are actual-sized up to 128 KiB; oversized bodies return explicit errors. The focused capacity suite additionally verifies a full 64 KiB managed Browser script in real pinned Chromium, a >32 KiB SHA-256-verified inline JPEG through the enlarged 256 KiB broker contract, a real gopls complete 512 KiB Go file, independently framed 256 KiB LSP responses, 128 KiB DAP frames, and truthful old-runner capacity diagnostics while retaining the 64 KiB default Terminal/DAP event ring. The same pinned Chromium fixture now verifies selected viewport-region capture in the **existing** managed Browser runner: visually distinct left/right tiles, explicit offset/width/height metadata, fixed 256 KiB output and an actionable outside-viewport refusal without session poisoning. Executor tests prove exact region/decoded-image bounds and reject legacy-runner unsupported selection, forged coordinates, and unsolicited region metadata; the Agent/BASE-Executor strict decoder test proves an opt-in cannot be silently interpreted as a top-left capture. The direct authenticated MCP SDK image test verifies forwarded crop inputs and typed response metadata without leaking Base64 into the structured result. No additional runtime or installed-host acceptance is inferred from these source fixtures. The separate managed-finalizer acceptance asserts that an Executor-owned isolated trace is retained after normal Node exit until root reconciliation. `TestApprovedRootBrowserPrivateTraceNormalCloseAndWorkerDenial` is opt-in on authorized hDE01, with real isolated Node/Chromium plus a test-only detached child for deterministic normal-close root cgroup proof. It must establish owner A ZIP read success, foreign B API and worker-shell denial including process FDs, retention until the kernel stop barrier, exact scratch cleanup and admission release. Ordinary CI does not activate this root fixture or establish its result. The direct MCP test uses a fake Executor to exercise real go-sdk/MCP and Agent offset/continuation behavior, including an opt-in near-16-MiB case with ASA_BROWSER_TRACE_NEAR_MAX_ACCEPTANCE=1; it does not prove a real privileged Executor-to-Node integrated path. Corresponding executor tests verify the public maximum-sized window and resource guard without copying the ZIP into a response. Set AI_SERVER_AGENT_BROWSER_FLOW_RUNTIME to an existing verified pinned runtime to execute this real test; ordinary CI tests do not install a Browser engine or imply client-rendered ZIP downloads. Live browser setup remains an explicit host-package mutation and is not performed merely to satisfy unit review evidence. Accepted first-class Browser/E2E behavior is documented in closed #63, conditional client-native artifact presentation under active #99, and historical bounded workflow evidence in closed #59; #42's resource foundation is already accepted. Do not reopen closed #59 as a general client-sizing test program.

**Staged high-detail JPEG continuation (#197; published starting with Stable v0.1.22):** `TestManagedBrowserLargeImageContinuationPinnedChromium` with `AI_SERVER_AGENT_BROWSER_FLOW_RUNTIME=/opt/ai-server-agent/browser` drives a deterministic noisy local 1024×720 page through real pinned Chromium, verifies one JPEG larger than the historical 32 KiB inline cap yet within the 1 MiB staged-image bound, fully reconstructs its Base64 <=8 KiB image windows, including a 2048-byte small-client window, checks each window SHA-256 and the complete decodable JPEG digest/dimensions, then verifies truthful exact EOF, invalid offset, replacement-version refusal, explicit discard, and no remaining session scratch. Executor fixtures test exact principal/workspace isolation, typed old-runner and oversized refusals, strict parameter rejection, attested crop metadata and irreversible session uncertainty on a forged image region or bad chunk digest. The authenticated Streamable HTTP MCP test verifies that capture exposes metadata but no raw image, an oversized 8192-raw-byte Base64 read produces an encoding-aware `limit<=2048` retry hint within the minimum 4096-byte text-only envelope (not an ineffective 4096-raw-byte recommendation), retrying the exact starting offset exposes complete pinned Base64 and next_offset, final-window EOF is truthful, and discard does not leak bytes. The disposable GitHub-hosted `tests/browser_flow_ci.sh` pinned-runtime gate must explicitly RUN and PASS `TestManagedBrowserLargeImageContinuationPinnedChromium` without SKIP for the exact candidate HEAD; a green ordinary Go unit suite alone does not establish real Chromium evidence. These source tests prove protocol correctness but **not** installed Executor/Agent behavior, actual model reconstruction, or native ChatGPT file rendering. Independent review, source integration and v0.1.22 publication are complete; they do **not** prove the real installed-client image path. When this consumer workflow is needed and separately authorized, verify actual managed-client stage/read/discard of a larger screenshot and exact owner/cgroup cleanup without restarting occupied services solely to test it.

### Client-visible visual workflow acceptance

This is a bounded consumer test of existing Browser capabilities, not a requirement to build a visual subsystem or repeat a platform/client matrix for every release. Use the [visual development workflow](TOOL-REFERENCE.md#visual-development-workflow) and an already-ready, authorized Dev/Test runtime. Real-site observation can be read-only; corrections belong to a separately authorized development target or disposable fixture. Do not install major toolchains, restart occupied services, relax host policy or modify a production page merely to obtain a PASS.

The dated [ChatGPT Work receipt](https://github.com/ach1992/ai-server-agent/issues/216#issuecomment-6358679453) and [ordinary ChatGPT WordPress receipt](https://github.com/ach1992/ai-server-agent/issues/216#issuecomment-6359121108) identify different tested consumer paths. Both used Code Mode: Work received native image blocks and forwarded them to the model; the ordinary-chat wrapper exposed only flat capture metadata, while existing staged image reads plus image forwarding made actual pixels visible and passed a blind perception check. These receipts do not establish an independent direct-MCP invocation, universal client compatibility, native downloadable attachments or independently inspected end-user UI rendering/persistence. The ordinary-chat receipt additionally covers read-only real WordPress observation; the Work fixture alone does not prove that. Keep current per-path outcomes and exact experiment details in the [Issue #216 client table](https://github.com/ach1992/ai-server-agent/issues/216), without duplicating a changing status matrix here.

#### Smallest repeatable check

1. Record the actual client surface and invocation path (direct MCP versus a Code Mode/other adapter), exact host/runtime identity, target/page and authorized effects. Inspect readiness before creating a task-owned private workspace, loopback-only fixture server and isolated Browser session.
2. On a generic HTML/JS fixture, draw a randomly chosen short code and ordered colored shapes into a Canvas. Generate choices on the host and retain the expected/observed answers outside the HTTP served root or prove they are not routable; verify a private path cannot be fetched by URL. Keep the chosen values out of tool output, DOM/accessibility text and source inspection until after perception. Capture through the client path under test; record the model's visual answer before reading the expected answer, then compare. This is one independent perception check, not a statistical accuracy benchmark.
3. Exercise a simple labeled textbox/button/assertion and inspect deliberate console/network errors. For a WordPress consumer, also observe a real authorized WordPress page and collect its screenshot/DOM/errors; a Gutenberg-like HTML fixture alone does not prove an actual WordPress editor or theme.
4. Establish before/after evidence for a known fixture-only defect, such as fixed-width overflow and low-contrast text. Locate the relevant source/style, make a focused reversible correction and re-render. Inspect neighboring content and verify behavior at representative 1280×720, 768×1024 and 390×844 viewports plus applicable RTL. Choose further cases only when the defect warrants them. Verify the final correction at the affected views; identify which checks preceded a later correction rather than claiming an unrun full rerun.
5. Prefer native ImageContent. If it is missing or invisible, identify the exact failing layer before trying a supported bounded fallback. Verify offsets/EOF/whole-image hash for reconstructed images and separately verify actual presentation. Bytes, Base64, a valid MIME label or an empty metadata output do not prove the model saw an image.
6. Close/discard the exact Browser resources, stop and verify only the test-owned server/job, and remove only its verified disposable files. Record cleanup/refused or uncertain operations truthfully. Do not fabricate a command exit code for a verified stopped job.

Use each outcome's evidence independently:

| Outcome | Required observation |
|---|---|
| Screenshot generation | Actual capture metadata and image identity/dimensions |
| Typed image transport | ImageContent preserved at the observed tool/client boundary |
| Model-visible image | Supported image presentation, not metadata/Base64 text alone |
| Visual perception | Recorded answer before revealing the independently generated expected result |
| Conversation presentation | Distinguish model/tool image output from independently observed end-user application UI rendering/persistence |
| Downloadable attachment | Separately verified native download behavior, if needed; otherwise UNVERIFIED |
| Diagnosis/correction | Image + technical/source attribution + actual authorized before/after recheck |
| Cleanup | Exact stop/close evidence and capacity/resource release |

#### One concise receipt per client path

Keep current results and pending consumer work in the owning Issue, with exact experiment receipts as supporting evidence. The Work path and an ordinary ChatGPT WordPress conversation are separate entries even when they use the same Agent. Dispatch or an Owner-reported test request is PENDING, not proof the receiving chat ran. Use PASS/FAIL/CONDITIONAL for evaluated outcomes and UNVERIFIED for untested ones.

A receipt needs:

- Date; client/surface and direct/mediated invocation path; Agent host, source/installed identity and Browser versions.
- Real page versus synthetic fixture; authority and actual state-changing actions.
- Native/fallback presentation; screenshot MIME/dimensions/crop/bytes/version; observed/expected perception result and when the expected answer was revealed.
- Supported defects and source attribution, viewport/RTL and interaction results, which rechecks ran after the final change, and explicit unverified claims.
- Measured calls/duration/resources where useful, with sampling limitations; no inferred model token bill, universal accuracy or unsupported performance claim.
- Exact cleanup outcome, blocker/resume condition if any, and evidence links without credentials/session material.

When a later consumer result arrives, reconcile its identity and evidence, update only the affected current row/conclusion and link its receipt. Preserve materially different or failed invocation paths; do not accumulate duplicate timelines or replace them with a blanket compatibility claim. A concrete image/artifact residual remains with [#99](https://github.com/ach1992/ai-server-agent/issues/99); [#216](https://github.com/ach1992/ai-server-agent/issues/216) owns this workflow decision/consumer comparison.

## 4. Stable installer and updater trust

### Stable bootstrap

Initial Stable installation separates the **mutable, reviewed `main` bootstrap source** from the immutable release installer it authenticates. Both documented one-line commands fetch `scripts/install-stable.sh` from the same permanent `main` URL with no commit or version in the URL. The default resolves GitHub's latest published immutable Stable; `bash -s -- vX.Y.Z` selects a specific published immutable tag. The mutable bootstrap does **not** have the independent provenance of an immutable pin, so branch protection/review is a separate supply-chain control. The release installer must still be authenticated before privileged execution, with fail-closed staging and SHA-256 verification retained. Since `main` is immediately public, a bootstrap change must work with the latest **already published** Stable before it merges, not only with a future unshipped release.

`tests/stable_bootstrap.sh` uses deterministic mocked GitHub HTTP and `sudo`/APT boundaries (no real package changes) to verify that the bootstrap:

- accepts a valid latest immutable release and an explicit valid stable tag **on a fresh host**, both with `jq` already installed and after its simulated absence/prerequisite provisioning on supported Debian and Ubuntu hosts;
- rejects existing/partial Agent installations before release lookups or optional APT operations and again at the privileged handoff if an installation appears during the bootstrap;
- requires exactly the expected tag-scoped `install.sh` asset representation;
- rejects a mutable release before downloading or executing the release installer;
- rejects an unexpected asset URL before installer download/execution;
- rejects an installer digest mismatch after download but before the privileged handoff;
- copies the candidate through the privileged boundary into a root-controlled staging directory and re-verifies the same expected release-asset digest there before execution;
- fails closed when the invoking-user-writable installer pathname is adversarially replaced after the first verification but before privileged staging;
- proves that neither the original nor substituted installer executes when privileged re-verification fails.

This test is behavioral for bootstrap control flow, privilege ordering, and the local verified-path replacement threat. GitHub Release HTTP and the `sudo` command are mocked; the root-trust High Assurance job executes the same bootstrap control flow under the privileged supported-runner context. When that job already has an Agent installation, only fixed Agent-presence paths in the test's bootstrap copy are redirected to private fixtures; actual installed-path refusal is verified separately below. The test does not prove future GitHub repository settings or external network behavior.

On the separate disposable installed-systemd CI runner,
`tests/credential_installed_rollback.sh` additionally proves that the
**actual public bootstrap entrypoint** refuses occupied installs containing an
enabled retired Gateway record or active/revoked secondary credentials without
changing the installed binary, config, store or services. After explicitly
confirmed credential cleanup, the **protected updater** must still reject the
actual published immutable `v0.1.14` release installer because that version
predates the new privileged helper and systemd startup trust contract, while
preserving the active binary, config, credential/identity state and services.
The disposable runner downloads the actual immutable release metadata and
installer once using its read-only Actions token and verifies the asset digest.
Both installed rollback scenarios replay those exact verified bytes through a
fixture-local transport seam, with the real updater's trust and state checks
unchanged. This avoids unauthenticated API quota failures and does not claim
that the live production download path was tested by the replay.
The historical source-built `v0.1.14` binary remains a separate fixture for
credential and configuration compatibility testing; it is neither a published
release artifact nor proof that a legacy Stable downgrade is supported.
Published immutable Stable `v0.1.19` and `v0.1.20` contain the
`INSTALLED_PRIVILEGED_LIFECYCLE_TRUST_V1` contract; earlier unguarded targets,
including `v0.1.14` and `v0.1.18`, remain ineligible for the protected updater.
The marker is **necessary but not sufficient** for rollback eligibility: the
installed protected updater must authenticate the exact published immutable
target installer and digest, require its privileged lifecycle/startup trust
contract, and validate compatibility with the actual installed credentials,
configuration, persistent state and supported updater/target contract. The
historical `v0.1.14` negative test proves refusal of one unguarded target; it
is **not** positive rollback acceptance for every marker-bearing release or
occupied installation. Check each selected target and installed host separately
before any Owner-authorized rollback; do not bypass trust guards or infer
legacy migrations from this CI fixture.

### Release-scoped installer

The security workflow builds the candidate release assets and verifies:

- `install.sh` is generated with the expected version/ref at the release-scoped header;
- stable binary override is rejected;
- corrupted archive bytes are rejected by `SHA256SUMS` verification;
- the release builder emits and checksum-verifies every architecture declared in `scripts/release-arches.txt`, currently amd64 and arm64.

The release-scoped installer is not its own trust root; the stable bootstrap or already-installed trusted updater authenticates its bytes before execution.

### Stable updater

Updater tests use a mocked GitHub HTTP surface so they can exercise trust decisions deterministically without depending on an unpublished release.

They verify that the updater:

- refuses a mutable/non-immutable stable release before installer execution;
- accepts a valid immutable Stable installer only when its exact release-asset SHA-256 digest matches **and** the installer advertises the reviewed installed privileged lifecycle/startup trust contract;
- refuses even an otherwise genuine immutable historical release without that contract, before executing the old installer or changing the active Agent;
- falls back from a failed release download URL to the verified GitHub asset API endpoint without weakening the published digest, the trust marker or the installer-execution boundary;
- rejects digest mismatch **before** considering the compatibility marker or executing any downloaded installer;
- never turns the Stable path into an implicit `main` source update or offers a legacy bypass.

These tests validate updater behavior. They do not prove the future repository settings used at release time.

## 5. Release-provenance validation

The release workflow is structurally checked in High Assurance Security. The checks verify that it is manual-dispatch, exact-SHA based, requires successful `main` CI/Security provenance, promotes the CI artifact, performs create-only exact tag creation, uses `--verify-tag`, and verifies immutable release/attestation state after publication.

### Operator-only repository properties

Some release properties cannot be authoritatively proven by the workflow's `GITHUB_TOKEN`.

In particular, GitHub may omit Rulesets `bypass_actors` unless the caller has sufficient ruleset access. Therefore CI must **not** interpret an omitted field as an empty bypass list.

Immediately before release dispatch, the operator must verify the actual repository settings and provide the workflow's explicit confirmations for:

- release immutability enabled;
- active release-tag protection covering the intended release tag pattern, blocking update/delete and having no bypass actor that can move/delete the release tag.

Those are human/operator gates, not green-CI claims.

## 6. Static contract checks

CI contains grep/static assertions for security-sensitive implementation shape, including examples such as:

- root shell startup flags/environment;
- expected management/menu/install identity paths;
- Cloudflare hostname-scoped rule constructs;
- no whole-zone SSL mutation fallback;
- native TLS/bearer configuration;
- release workflow ordering and required controls.

These checks are useful regression tripwires. They are **not** independent proof that the production behavior is secure or correct. High-risk invariants should have behavioral tests where practical, and a static contract should be removed or revised when it no longer represents a real invariant.

## 7. What CI does not prove

A green CI/High Assurance result does not by itself prove:

- live Cloudflare API permissions or behavior on a real user zone;
- real public DNS/TLS propagation;
- ChatGPT Business tool discovery and end-to-end MCP use (this proves the current ChatGPT integration only, not universal AI-client compatibility);
- the actual upgraded occupied host's retained-job, resource and connected-client behavior (selected disposable installed-runtime CI already proves real direct MCP and systemd job execution, including restart/rollback scenarios);
- current repository Rulesets bypass configuration;
- future release immutability settings before publication;
- production VPS behavior outside the supported validated target.

Do not replace these gaps with grep tests that merely search for reassuring strings.

## 8. Developer checks

On a compatible development host, after coherent local commits, prefer the shared planner:

```bash
bash scripts/dev-check.sh --base origin/main --head HEAD
# or inspect selection without running local checks:
bash scripts/dev-check.sh --base origin/main --head HEAD --plan
```

Use the actual integration base for stacked/alternate-target work. The helper runs safe local checks from the shared classifier and reports remaining CI obligations. Execution targets the checked-out HEAD; a dirty worktree includes its actual tracked and untracked changes using conservative path scope and is not exact-commit evidence. Use `--plan` for arbitrary committed ranges. When the host has no C compiler, it runs ordinary Go tests locally and leaves race detection explicitly to CI rather than forcing a host-wide compiler install for the fast path. During active editing, keep using the narrowest discriminating test first. For a deliberately full local sweep, use:

```bash
test -z "$(gofmt -l .)"
go vet ./...
go test -race -vet=off -count=1 ./...
while IFS= read -r -d '' source; do bash -n "$source" || exit; done < <(git ls-files -z '*.sh')
```

Run the Stable bootstrap fixture on a disposable root-capable environment.

For privileged/cloudflare/root-boundary changes, run the applicable security tests on a disposable supported environment matching the affected platform when practical. Ubuntu 22.04 amd64 remains the reference High Assurance environment; architecture-specific behavior also receives native arm64 lifecycle coverage. Never point test fixtures at the live Cloudflare zone or a production VPS.

## 9. Candidate review and release validation

Independent HIGH_ASSURANCE review is an integration/release gate for a frozen candidate, not an iterative lint service for a moving implementation. During active development, use self-review, targeted behavioral tests and current CI to converge. When the accepted feature scope is complete, freeze an exact base/HEAD and obtain independent review if the risk/profile requires it. If a BLOCKER/REQUIRED finding changes the candidate, that review identity is obsolete; fix the root cause, revalidate and refreeze before another independent gate review.

Waiting for an independent review is not a reason to idle unrelated development. Safe independent work may continue from the appropriate current base in a separate worktree while a candidate is frozen. Do not modify the frozen candidate, merge work ahead of it, or move an exact reviewed integration target when that would invalidate the review envelope; serialize only the affected final integration/review path.

GitHub Copilot pull-request review is not part of this project's review model. Do not request, enable, or use Copilot review for iterative review, project review evidence, or an independent HIGH_ASSURANCE gate. Historical Copilot review results may be retained as past finding context, but they do not satisfy a current review requirement.

When review independent from the Master is required, the Master must prepare a ready-to-paste `INDEPENDENT REVIEW CHAT` prompt using the `github-project-orchestrator` independent-review handoff. The user relays that prompt to a separate fresh reviewer context, person, or review tool. The returned review must identify the exact candidate SHA it reviewed, state `APPROVE` or `CHANGES_REQUIRED`, and list evidence-backed findings; the Master then reconciles the result and refreshes candidate/base identity before relying on it.

Before a stable release is published:

1. the intended change must be reviewed against the current base-to-head diff;
2. PR-head CI and High Assurance Security must be green for the exact frozen candidate;
3. required independent review must pass the exact frozen candidate;
4. after integration, **main-push** CI and High Assurance Security must be green for the exact release SHA;
5. the release workflow must promote the exact CI-produced artifact for that SHA;
6. the operator repository-setting gates must be verified immediately before release dispatch;
7. post-publication checks must verify immutable release state, exact tag SHA and release/asset attestations.

For real VPS validation, use a dedicated/replacement supported server. Human-operated privileged validation should proceed one safe operation at a time, with the expected result and rollback understood before the next state mutation.

## 10. Preservation acceptance

Any lifecycle validation involving uninstall/purge must continue to prove:

- `/srv/ai-workspace` is preserved;
- `aiworker` and its group are preserved;
- safe uninstall preserves Agent configuration/state needed for reinstall/repair;
- purge removes Agent-owned config/state/log/runtime and `aiagent` without silently deleting Cloudflare resources.

## 11. Developer Runtime target validation

The detailed target capability architecture is `docs/DEVELOPER-RUNTIME.md`.

> This section validates the accepted Developer Runtime target architecture.
> Its principal feature surfaces are present in `main`, but source/CI results
> alone do **not** establish published Stable, installed-host readiness,
> optional adapter availability or real connected-client acceptance.
> Record new evidence in its active owning Issue (for example,
> [#99](https://github.com/ach1992/ai-server-agent/issues/99) for conditional
> client media work), or a focused Issue for a newly demonstrated defect.
> Closed issues are historical acceptance evidence, not pending test programs.
> The exhaustive program in [#59](https://github.com/ach1992/ai-server-agent/issues/59)
> was discontinued by the Owner.

Developer Runtime validation should prove the common high-value development loop rather than synthetic parity with a complete human IDE.

Representative integrated path:

```text
recover exact repository/worktree
-> text / structural / semantic inspection
-> safe edit/refactor
-> build/test/job
-> interactive PTY when needed
-> DAP debug when runtime state matters
-> Playwright browser/E2E validation when user-facing behavior matters
-> diff / commit / push
-> recover again from GitHub evidence
```

### Structural search

`internal/executor/workspace_search_test.go` keeps the first-class `workspace_search` surface bounded and read-only. Tests cover explicit workspace/path containment including symlink escape rejection, structured zero-based file/range/capture output, no-match exit semantics, result-limit and timeout partial-state reporting, malformed/out-of-workspace engine output rejection, engine/version validation, repository-config isolation through `--config /dev/null`, and process cancellation when enough results have been collected. MCP discovery tests preserve the text -> structural -> semantic responsibility ladder and prevent rewrite/apply inputs from entering the public schema.

A gated real-engine acceptance (`AST_GREP_ACCEPTANCE_BIN`) runs the same production wrapper against an explicitly supplied ast-grep binary. The #62 candidate evidence exercised both the minimum-supported 0.40.5 contract and 0.45.3 with release-asset SHA-256 verification before execution. A separate rewrite-plan evaluation proves ast-grep can calculate a replacement while the source checksum remains unchanged; the first-class tool exposes no automatic apply path. Managed installation is intentionally not performed merely to satisfy a read-only search call.

### Direct MCP / real gopls semantic acceptance

The opt-in `TestDirectMCPGoSemanticClientAcceptance` verifies the actual **public** bearer-authenticated MCP Streamable HTTP path, its private Unix Executor transport, worker-only Landlock file inspection, root-owned trusted gopls binary and response presentation. The source-built Agent/Executor and workspace are disposable test fixtures; **no installed Agent or Executor service is upgraded or restarted**. A local accepted-host command is:

```bash
ASA_MCP_GOPLS_ACCEPTANCE=1 go test -count=1 -timeout=5m -v ./internal/mcp -run '^TestDirectMCPGoSemanticClientAcceptance$'
```

This requires non-root Linux, working Landlock, a Go toolchain on the worker's standard safe PATH and an operator-provided trusted `/usr/local/bin/gopls` or `/usr/bin/gopls`. Standard unit tests intentionally skip the optional real-language-server test. The `lsp_changed` CI job provisions **version-pinned gopls v0.23.0** in the disposable GitHub-hosted runner's root-owned `/usr/bin/gopls` production-like path; CI rejects any higher-priority `/usr/local/bin/gopls`, proves the selected executable is byte-identical (SHA-256) to the version-pinned build and trusted by the unchanged production lookup, and explicitly **fails if the public-client proof is skipped**. It preserves the existing private executor real-gopls proof too.

The complete consumer scenario covers a real 53,153-byte Go document; `code_definition`, `code_references`, `code_symbols` and `code_diagnostics`; SDK-visible typed structured responses and bounded complete small text fallbacks; reconnecting a fresh MCP session; worker-derived cross-file target versions before and after a separate version-pinned workspace edit; stale source rejection; changed-source diagnostics; and refusal of out-of-workspace source paths. It logs a sample elapsed duration and source SHA-256, **not** installed-server CPU/RSS/wire-size metrics. This is a direct Go MCP SDK *source-build* acceptance, not proof of native ChatGPT UI model visibility, installed-current-main readiness, arbitrary-size LSP, root-to-worker privilege separation or Stable publication. Historical LSP/direct-client evidence is preserved in closed #56 and #59; neither is an active catch-all delivery gate. New installed/release evidence belongs to the current owning work item and [GitHub Releases](https://github.com/ach1992/ai-server-agent/releases), not completed release-program Issue #52; language/adapter acceptance remains with [#149](https://github.com/ach1992/ai-server-agent/issues/149). Record newly evidenced reliability defects under an appropriate open work item or a focused new Issue; diagnostic-fidelity Issues #238 and #240 are completed.

### Repository environment/toolchain discovery

`internal/executor/environment_test.go` validates the lightweight #64 discovery/reuse boundary against real temporary Git repositories. Coverage includes fresh-repository recovery from tracked manifests, compatible/incompatible worker-cache toolchain reuse, native language and package-manager declarations, package scripts without execution, mise/devenv/Dev Container/Dagger detection without automatic provisioning, explicit multi-mechanism/package-manager selection state, conflicting exact pins, untracked declaration durability warnings, workspace path-escape/symlink rejection, and bounded tool-version output. `internal/mcp/server_test.go` also keeps the public tool read-only, idempotent, local-only and bound to an explicit repository path with a typed output schema.

The shared declaration-durability regression exercises real temporary Git
repositories with configured clean/process filters (including a driver named
`unspecified`), changed Cargo declarations/build.rs, ordinary explicit Git
filter behavior, conversion-dependent unknown state, autocrlf including
valueless boolean config, staged changes, executable-bit policy, large raw
lockfile hashing and native SHA-1/SHA-256 repositories. Rust declaration tests
cover incorrect field types, mixed arrays, explicit empty arrays, valid
scalar/array Cargo build targets, conflicting or unavailable higher-priority
Rustup files, and invocation-vs-resolved proxy identity across worker and
unverified system candidates. The passive path does not execute the fixture
filters, fetch missing objects, or change ordinary Git behavior.

These tests deliberately do not install environment managers or run repository tasks. Managed provisioning for a concrete mechanism requires its own scope/evidence; this slice proves discovery/reuse and clear failure/unknown states only. Repository-owned dependencies/toolchains remain distinct from Agent-managed capability tooling.
### Repository/worktree lifecycle

`internal/executor/repository_test.go` exercises the first repository/worktree Layer-1 slice against real temporary Git repositories. Coverage includes clean and staged/unstaged/untracked state, detached HEAD, upstream ahead/behind divergence, merge-conflict/in-progress state, remote-identity discovery independent of directory names, linked-worktree deduplication, branch-already-in-use rejection, exact-start-SHA staleness, fresh-clone recovery from a durable remote branch, explicit remote-verification failure, main-worktree protection, and removal only after clean exact-HEAD plus remote-durability proof or an explicit disposable decision. Regression tests also prove structured Git does not execute repository hooks/external fsmonitor configuration, refuses checkout-filter execution, keeps working-tree and Git/common metadata inside the configured workspace, and rejects optimistic removal when HEAD changes before the final mutation.

The structured surface intentionally does not wrap ordinary Git verbs. Push/commit/fetch/diff/log remain CLI operations; remote reconciliation uses `repository_inspect` when exact remote-HEAD proof is required. CI remains the authoritative Go-version/race/platform validation when the local development host cannot faithfully provide the repository-declared environment.

### Value evidence

For each Layer-1 surface, prove the reason it was promoted above direct CLI use:

- repository/worktree identity prevents wrong-checkout ambiguity;
- safe editing detects stale/concurrent mutation and reports partial outcomes honestly;
- structural search proves at least one real AST-pattern query that regex/text search cannot express robustly and LSP does not naturally own;
- LSP proves semantic diagnostics/navigation/reference value;
- PTY proves persistent interactive prompt/TUI/control-key behavior;
- DAP proves breakpoint/stack/scope/variable debugging through the Go + Delve reference path;
- Browser proves compact Playwright-backed UI/E2E inspection and keeps one browser runtime/profile ownership model.

Do not add a test matrix or managed dependency for a deferred capability merely to claim completeness.

### Bash Shell DAP source acceptance (#149)

The worker-only Bash structured DAP uses the existing authenticated MCP `debug_*` operations and source-version-bounded worker cgroup session broker. Test `TestShellDAPWorker*` against an **actual** `/usr/bin/bash` with disposable test-local DAP pipes: stopOnEntry, qualified original-script breakpoints, provisional (not falsely verified) source-line status, bounded scalar-variable scopes, function stepIn/next/stepOut, strict Bash exit semantics, pre-activation no-user-script parsing (even malformed syntax), original Bash PID preserved across gated exec, bad launch/symlink/unknown-command refusal and graceful termination. The Executor (not the worker unit) owns the original source `file_version`/principal decision. The adapter's one bounded, descriptor-anchored worker read rechecks the same version before/after obtaining the bytes and seals the script in a nonwritable memfd; tests must prove **pathname replacement, symlink redirection and in-place writes after snapshot** never change executed bytes, verify sealed kernel flags, fail closed for stale/oversized files, and retain DAP source-line mapping. Existing `file_version` is metadata-based and can collide on very rapid same-size edits on coarse-timestamp filesystems; the immutable snapshot guarantees no further pathname reopening but is not a new cryptographic version scheme. Additional race tests require exact ascending outbound seq values in wire order under concurrent stopped/output/response events, verified original request/response identities, and post-spawn READY timeout/early-exit or START write failure irreversibly restricting the same session to status/stop. **Privileged IPC acceptance:** The production helper refuses startup without the original root broker's four exact root-owned 0600 pipe FDs. The original broker requires Yama `ptrace_scope >= 1` (same-UID `pidfd_getfd` uses `PTRACE_MODE_ATTACH_REALCREDS`) and fails closed where Yama is absent or zero; it does not change sysctl. The installed Root Executor uses `Group=aiagent` while retaining euid=0: all inherited protected pipe inodes must be explicitly set root:root 0600 by that original root broker (or fail closed), rather than inheriting the service's effective `aiagent` group. The disposable installed-service CI also repeats the real root IPC rejection/activation test as root with egid=aiagent; a root:root-only invocation cannot prove this group-boundary invariant. The shared root-broker private DAP cgroup creator likewise normalizes and verifies root:root 0700 before child admission, because cgroupfs directories created by root in the `Group=aiagent` unit may otherwise inherit GID=aiagent. The installed CI test requires the original private cgroup to be root:root 0700 and observes actual Bash membership and broker cleanup; it must not weaken that provenance check. The disposable root-only test `TestShellDAPRootOwnedIPCRejectsSameUIDPeerAndPreservesActivation` starts an actual worker-UID adapter and Bash using root-created pipe capabilities, verifies both worker-peer `/proc/PID/fd` reopen and `pidfd_getfd` denial for adapter and Bash, then confirms exact original Bash PID, stopped-event and authenticated activation still work. GitHub CI must execute this test **non-skipped** with `ASA_REQUIRE_ROOT_SHELL_IPC=1` on a fresh runner; ordinary worker unit tests alone cannot satisfy this IPC trust gate. Worker-side close is not root-cgroup cleanup proof. The separate opt-in `TestShellDAPInstalledPrivateCgroupLifecycleCI`, run non-skipped **only** in the disposable Ubuntu 22.04 GitHub CI runner after the source-installed Agent/Executor services have started, uses the production authenticated Unix Executor and one test-owned aiworker script to verify Root-created original private cgroup, actual worker Bash member, entry/breakpoint/stack/variables, denied unrelated principal, and broker-verified `debug_stop` cgroup removal. It never changes Yama or executes against occupied hosts; failure to obtain a real private-cgroup proof is a test failure, not a silent fallback. A prior disposable Ubuntu 22.04 CI runner had root-owned but world-writable `/usr/local/bin` (mode `0777`); the production `systemexec.Trusted` correctly denied the Agent executable there. CI first verifies that exact directory is a genuine root-owned, non-symlink directory and tightens it to `0755` **on the fresh GitHub runner only**, preserving the original production trust check. This CI-only preparation is not permission to change arbitrary real-host directory ownership or modes. This confirms a disposable source-installed Root Executor path, **not** published Stable, externally provisioned optional adapters, native arm64 installed Shell behavior or a connected ChatGPT client. `TestPublicDebugMCPPrincipalAndBoundedTypedArguments` verifies direct authenticated MCP input mapping for `language=shell, mode=bash` without granting root execution. Root-owned Agent/binary inode, native child Bash pidfd, atomic private cgroup membership before script activation, cross-principal/workspace rejection and verified descendant stop require disposable root-Executor/installed-client evidence; **unprivileged unit tests cannot prove these facts**. Do not bypass audit or attach an occupied Agent to obtain a synthetic green result. Extension-host JS/TS DAP remains deliberately unsupported. The Shell v1 hook is a debugging aid for cooperative Bash scripts, not a security sandbox or full POSIX-shell evaluator. Post-merge source, published Stable, installed server and actual connected-client acceptance are separate gates.

### Passive Shell DAP readiness diagnostics (#149)

`TestShellDAPReadinessFailureClassification` verifies stable, actionable but bounded `unavailable_reason` and `operator_hint` codes for missing trusted runtime, Yama `ptrace_scope=0`, non-root test process, wrapped errors and unreadable IPC policy. It must not disclose arbitrary host paths, start sessions, modify `ptrace_scope`, bypass the existing `shellDAPIPCPrerequisite` launch gate or present mere preflight success as runtime containment. `TestShellDAPStatusReportsTruthfulPassiveReason` verifies the actual status response is coherent and creates no DAP session; existing Shell DAP IPC tests remain the security enforcement proof. Installed-client acceptance belongs to the exact installed release and separately authorized Yama policy (#149). No CI test should set host-wide ptrace policy merely to turn an expected `unavailable` into PASS.

### Isolated managed Chromium sandbox proof (#203)

Pure tests verify mode rejection, explicit sandbox source forwarding, typed launch and readiness failures, proc status/namespace predicate correctness and session cleanup/admission after a failed request. A worker-UID standalone Playwright probe is **compatibility evidence only**: it must never count as true managed `aibrowser`/root-cgroup assurance. On an authorized disposable root Executor fixture, execute the production-generated managed Node source under the installed dedicated `aibrowser` numeric UID/GID, verify the exact private root cgroup, no `--no-sandbox`, a renderer with `Seccomp=2` and `NoNewPrivs=1`, distinct user/PID namespaces from Node, clean real FlowStep and retained Trace ZIP read/SHA/EOF, A-vs-B API/worker-shell denial and proven whole-cgroup stop-before-reclamation. Reject opt-in on disabled userns/AppArmor policy with a typed error and no surviving child or prematurely released capacity. Do not treat `SKIP`, unrelated root/worker fixture success, missing kernel policy, or synthetic script attestation as completion. Preserve separate supported-host coverage for Debian 11+ and Ubuntu 22.04+ on amd64/arm64, citing exactly tested kernel and versions; actual source, transient CI execution, published Stable and occupied installed Agent are different claims. AppArmor/namespace mismatches should remain documented compatibility boundaries, not prompt a global host policy weakening. No occupied Agent restart, test-host privilege change, release or deployment without the applicable Owner authority.

### Failure and recovery

Exercise as applicable:

- wrong/stale workspace identity;
- concurrent file change during structured edit;
- structural/LSP result bounding;
- LSP/DAP crash and restart;
- DAP adapter/debuggee abnormal exit with actual worker/Delve when supported: public breakpoint/stack baseline, single-use target identity, crash/exception evidence, `debug_status` `adapter_exited`/`cleanup_verified`/`adapter_exit_code`, fail-closed post-exit actions, verified `debug_stop` session retirement, new worker session capacity, and unverified cleanup remaining addressable; protocol `terminated` differs from an unexpected adapter crash. Deterministic `TestDAPStatusPoll*` coverage verifies event+EOF **before** broker completion does not poison terminal evidence. `TestDAPBrokerFirst*` uses a buffered Unix socket (not synchronous `net.Pipe`) to verify the inverse ordering: adapter writes complete terminal event/partial malformed suffix and closes -> broker has already exited and verified cleanup -> first status consumes buffered frames, preserves valid terminal events, marks malformed tails `uncertain`, never transmits on the dead DAP stream, and never reports a final protocol classification before exhausting the bounded input. The 12-frame read budget is explicitly tested across two polls with retained event ordering and no replay. Additional tests preserve sticky unknown sent `evaluate` and prevent concurrent stop/status double retirement; generic race checks alone do not prove these logical interleavings. `TestDAP*Recovery*` and `TestDAP*Termination*` run without optional Delve; the opt-in `TestRealGoDelveCrashKillsDebuggee` follows real Delve and worker process identities. On Linux kernels lacking group-scoped pidfd signalling (for example a 6.8 test host), the non-root real fixture fails closed; do not disable process containment to make it pass or infer production failure from this fixture alone. Production DAP uses root-owned cgroup v2 containment, requiring separately authorized installed-client acceptance; a green generic CI is not equivalent to this installed proof.
- PHP HTTP Service Job DAP (#149) has two **distinct** evidence layers. Unprivileged `TestPHPHTTP*`/`TestPHPDBGp*` protect Service Job claim/principal/workspace identity, bounded root-manager unit property parsing, deterministic 32-hex per-service socket/trigger, original PHP argv/127.0.0.1 listener-inode verification, same-UID spoof refusal, one-shot request admission under race, *kernel socket-inode and TCP 4-tuple request-specific proof with competing accepted localhost connections, including half-closed `CLOSE_WAIT` sockets*, nonblocking terminal-proxy failure health, typed before-send refusal even at either asynchronous post-Dial gate, atomic-before-write refusal and inspectable diagnostics, cancelled HTTP client-only detach, and preservation of socket replacement files. The **real** `TestApprovedRootPHPHTTPServiceOwnedDAP` is opt-in and **skips unless** a separately approved root test is executed on its pinned nonproduction fixture host with `ASA_ROOT_PHP_HTTP_DAP_APPROVED_HOST` set to that host; it never runs in ordinary CI. It creates **only its own transient systemd Service Jobs** (original PHP and a separate disposable fallback-stop fixture) and scratch files (never changes installed Agent services), through the real `start_job` claim writer and original `job-runner` handoff in the test-owned Go executable (rather than fabricating a protected claim), and preserves scratch on uncertain unit cleanup; requires a pinned original PHP 8.4/Xdebug/Node adapter chain, proves a genuine PHP HTTP request hits an exact file-version breakpoint through a kernel-verified Unix DBGp peer, obtains the actual PHP source stack, then `debug_stop` cleans its own adapter/socket while the **original unit, pinned PHP process and subsequent untriggered HTTP response survive**; it additionally verifies the separate adapter cgroup, wrong principal/claim/port/trigger/source refusal, one-shot HTTP dispatch, rejected forged DBGp peer, adapter SIGKILL containment and original Service survival, drift refusal after stopping the original Service, and an explicit test-owned `job_stop` with durable `verified_stopped` proof. Fallback cleanup verifies the captured original InvocationID, cgroup, MainPID and pinned runner against live systemd, **signals only that original runner through its pidfd**, waits for original exit and systemd inactivity, and **never calls name-targeted systemctl stop**; a replaced unit remains untouched and ambiguous resources are retained. Deterministic replacement-after-final-check and genuine original-PIDFD-termination tests cover that boundary. The opt-in real-root fixture also has a deterministic competing triggered localhost HTTP test after Agent request admission but before Dial, plus a terminal-invalid-peer-before-request test, both asynchronous post-Dial provenance-failure branches with a PHP execution witness, and actual fallback PIDFD-only cleanup of a separate test-owned systemd Service; those opt-in cases require a separately observed non-skipped PASS, never inferred from default CI. Test-gated source checks or an earlier standalone protocol probe do **not** satisfy this integration proof; a skipped fixture must not be reported as passing. New public MCP schemas additionally require a currently connected client to refresh tool discovery, and release-installed capability remains separate.
- stateful-session stale ID/principal mismatch;
- PTY output flood, reconnect, resize and long-lived soak;
- browser hang/output/artifact bounds;
- Agent/executor restart;
- full development-server loss with GitHub-only recovery.

### Performance/complexity guard

Measure representative workflow latency, remote/tool-call count, idle/active process footprint and recovery friction where useful. Do not introduce caches, daemons, alternate backends or infrastructure solely from theoretical performance concerns; escalate only from measured or repeatedly observed need.

Optional code-server, managed Incus, Ctags, alternate terminal backends and generic provider/tool-manager frameworks are not Core-v1 acceptance requirements unless their contracts are explicitly reactivated from new evidence.

### Shared-host first-install recovery regression guidance (closed Issue #137)

[Issue #137](https://github.com/ach1992/ai-server-agent/issues/137) records
the completed fresh-install baseline. Select relevant regression cases for
material changes: worker CWD and HOME/XDG isolation across worktrees,
same-principal discovery and reconnect, task/service capacity, idempotency,
protected lifecycle and Browser storage/recovery. Use a disposable clean
host for actual installation evidence. Do not repeat the discontinued
exhaustive program in #59 or introduce migrations for unsupported
pre-baseline generations. Supported Stable upgrade/rollback and credential
preservation contracts still apply.

## Managed Incus, service credentials and protected Browser — acceptance (closed #65)

**Current accepted behavior:** Issue #65 Rev 3 established native Incus and a root-private target-service Credential Store. Rev 4 **removed the old blanket prohibition** against screenshots, snapshots, trace, console/network and Playwright JavaScript after a verified protected Browser login. In the authenticated **same managed session**, these supported capabilities must remain available under the original principal, workspace, guest/credential identity and resource-cleanup boundaries. Registered service passwords, keys and tokens must not be returned through MCP or embedded in tool arguments. The exact available tools depend on the installed Agent/Executor and refreshed client discovery.

**Source and CI validation:** native Incus missing/unready behavior must preserve ordinary Agent operation. Fake-native tests cover guest project/name/UUID identity, stable creation `operation_id`, capacity, concurrent create, interruption, durable recovery, snapshot/restore and cleanup uncertainty. Root-private service tests cover the 30-day default, custom/never-expiring records, atomic enrollment, duplicate registration, private file ownership/modes and symlink refusal, renew/revoke/delete/expiry, strict origin and native guest binding, and no plaintext credentials in normal metadata or audit. Authenticated MCP `tools/list` must advertise the actual supported `managed_environment`, `service_access`, `service_use`, and protected Browser methods with truthful optional-runtime limitations. Pinned real Chromium CI must explicitly run `TestManagedCredentialLoginPinnedChromium`; `TestCredentialLoginInputBoundToOrigin`, `TestCredentialDerivedBrowserRevocationGate` and **`TestCredentialDerivedBrowserEvidenceAndScriptAvailable`** cover the protected login and current post-login behavior. Historical Rev 3 test `TestCredentialDerivedBrowserEvidenceGate`, which denied authenticated visual evidence, is **superseded and must not be restored as a requirement**.

**Installed/client evidence boundary:** Closed [Issue #65](https://github.com/ach1992/ai-server-agent/issues/65) contains the exact accepted real Incus/KVM, WordPress/aaPanel protected Browser same-session script, reversible admin action, cross-origin refusal and cleanup evidence ([Browser receipt](https://github.com/ach1992/ai-server-agent/issues/65#issuecomment-6722630622)), plus a separate real private-credential root SSH test ([SSH receipt](https://github.com/ach1992/ai-server-agent/issues/65#issuecomment-6722724347)). The [closed release receipt #52](https://github.com/ach1992/ai-server-agent/issues/52) owns the v0.1.23 SHA, installed binary and immutable publication proof. Neither previous acceptance nor publication implies that another host, optional runtime, connected client or Production deployment was tested.

For a new disposable installation or a change affecting identity/recovery, verify native guest discovery, fresh-chat recovery, actual guest snapshot/restore against independently checked contents, correct failure classification for unavailable Incus/KVM/guest-agent/target services and MFA, and preservation of root-private credential records across supported update/repair/uninstall (not purge). Re-run the smallest affected source/installed/client acceptance when code, installed identity, client compatibility or a real defect changes the assumptions. Do not require rebuilding a disposable VM, mutating an occupied host, or repeating the historic high-assurance fault matrix merely because another release is published. Native background-operation outcomes require their exact journal and guest identity; a native API success by itself does not prove restored guest file contents. Current operator procedures and typed failure/recovery rules are in [OPERATIONS](OPERATIONS.md#managed-test-guests-and-service-credentials-accepted-in-stable-v0123-closed-65) and the [TOOL-REFERENCE](TOOL-REFERENCE.md).

### Operator-local protected-login smoke client (existing Agent instance)

For an **authorized disposable Test host** when the normal MCP connector cannot target another installed localhost Agent, use `tests/installed_browser_auth_smoke.py`. Browser execution requires a verified systemd Executor unit cgroup. The normal installed name remains `ai-server-agent-executor.service`. A separate root-managed validation Agent may optionally specify `"executor_service_unit": "asa65-issue65-executor.service"` in its own root-protected Agent config; the Executor must actually run in `/system.slice/asa65-issue65-executor.service`. Non-canonical names are not accepted as an MCP request or cgroup path, and are refused if the running service cgroup does not exactly match. The same private child-cgroup, atomic process placement, `cgroup.kill` and empty-proof requirements remain. Without this explicit scoped config, a sidecar can report `browser_status.ready=true` but fail `browser_session_open` with `browser_containment_unavailable`; Browser engine readiness alone is not verified containment. Do not retag occupied primary services, move process PIDs across cgroups, or treat unavailable containment as evidence that target credentials are wrong. This opt-in **test client** uses only existing MCP methods: `browser_status`, `service_access.inspect`, `browser_session_open(profile_mode=isolated)`, `browser_session_flow`, `browser_session_credential_login`, and `browser_session_close`. It is **not** a new authentication endpoint, privileged Executor mode or alternative credential retrieval API. It reads the local bearer privately from the selected root-owned Agent config, speaks HTTP only to `127.0.0.1:<port>` without proxies or redirects, and passes only opaque service refs and nonsecret locators to the MCP tool. Actual target-service credentials remain exclusively in the existing protected Executor/Browser workflow.

The runner enforces root-owned, nonwritable config/bearer/helper path ancestry, verifies that the registered credential belongs to the expected Agent instance and is ready, refuses malformed endpoint URLs, uses explicit opt-in for private HTTPS certificate exceptions, verifies a real authenticated admin UI with bounded text assertions, and closes the Browser session even after failed login. If closure is uncertain, it fails instead of reporting success. It never sends credentials in CLI args, shell environment, terminal output, generic logs, screenshots or traces. No automatic login retries.

**Operator procedure:** inspect and verify exact source/commit and running Test binary/instance; copy the reviewed Python file from its clean checkout to a separately owned, private **root-only** directory and verify the copy's SHA256; invoke that root-owned copy using Python 3 with:

```bash
sudo python3 /root/verified/installed_browser_auth_smoke.py \
  --config /etc/<isolated-agent>/config.json \
  --port <isolated-loopback-MCP-port> \
  --workspace /srv/ai-workspace/<existing-worktree> \
  --expected-instance asa_<instance-id> \
  --ref svc_<registered-ref> \
  --profile wordpress
# For aaPanel, use --profile aapanel and add --ignore-https-errors
# only when the registered private endpoint uses its known test certificate.
```

The runner reports only `status=authenticated`, number of completed admin assertions, elapsed time, verified close and stable nonsecret `reason_code` on errors. The test references are not automatically revoked; clean up **only** task-owned temporary refs by the existing `service_access` operations after checking their ownership. Do not copy stores, expose bearer values, change Agent primary credentials, alter another Agent's live service, or infer an installed auth PASS from source/CI tests. Unit-test this client without secrets via `python3 -B -m unittest discover -s tests -p 'test_installed_browser_auth_smoke.py' -v`. External AI-client safety refusals can still occur independently of Agent correctness; this narrow supported test route avoids generating ad-hoc sensitive root commands but cannot disable client-side policy.


### Current regression groups

- **Browser/client/credentials:** `TestCredentialDerivedBrowserEvidenceAndScriptAvailable` (post-login evidence/script allowed), `TestCredentialLoginInputBoundToOrigin`, `TestCredentialDerivedBrowserRevocationGate`, `TestGenericCredentialRefCannotBeSubmittedToBrowser` and the pinned `TestManagedCredentialLoginPinnedChromium`. Confirm positive authenticated same-session capability as well as origin/guest/expiry/revocation, observed bad-password/MFA/transport diagnostics, output hygiene and verified Browser cleanup. Do not reinstate the rejected Rev 3 post-login evidence ban.
- **Native identity and recovery:** `TestDurableUncertainCreateReconnectAndNameCollision`, `TestMutationsRejectIdentityReplacementAtFinalCheck`, `TestNativeInvalidUUIDRefusesCreate`, `TestNativePoolCapacityAndEffectiveDisk`, `TestApprovedAbandonRequiresProvenNativeAbsenceAndRetainsTombstone`, `TestConfirmedCreateUUIDSurvivesReconnectAndRejectsTagClonedReplacement`, `TestAbandonRejectsIncompleteSuccessfulNativeAllProjectInventory`, `TestJournalBoundNativeIdentityRefusesReplacedGuestWithChangedTags`, `TestFreshConfirmedNameReuseAfterVerifiedDeletion`, `TestMutationDetectsNativeTagChangeAfterCLI` and `TestNativeIdentityConflictHasTypedManagedError` cover the originally reviewed failure clusters. Exact UUID, all-project inventory completeness, tombstones and native-operation lifecycle remain enforced; success is not inferred from a timeout, tag or process exit.
- **Native asynchronous operations:** `managed_environment(operation="operation_list"|"operation_status")` must recover exact native operation identity across interrupted calls and Executor restarts. Snapshot/restore must report `outcome_uncertain` rather than success without authoritative evidence; approved `resolve_uncertain` closes such records **unverified**, not as a successful restore. Verify restored application content independently when required.
- **Evidence boundaries:** source/fake Incus and pinned Chromium CI are required for affected candidates but do not by themselves prove an installed host, a fresh ChatGPT client catalog, real aaPanel/WordPress, native KVM or universal ARM64 behavior. The historical independent review findings, tests and exact acceptance receipts remain in [Issue #65](https://github.com/ach1992/ai-server-agent/issues/65) and [Issue #221](https://github.com/ach1992/ai-server-agent/issues/221), not in a duplicated dated reviewer log here.

### Native Rust performance baseline

With an installed worker Rust toolchain supporting the fixture's declared editions, Python 3, C compiler and archiver, run from a disposable development worktree:

```bash
python3 tests/rust_native_baseline.py --toolchain <installed-toolchain> --output-parent <existing-evidence-directory> --repetitions 3
```

Use the selected worker PATH (or explicitly expose the existing native Rustup directory on older Agents). The script creates a unique local multi-crate fixture with no network dependencies, mixed editions, procedural macro, generated Rust, native C build/link, feature selection and deliberate compiler error/recovery. It records native streams, Cargo.lock, compiler identity, wall/CPU time, child maximum RSS from wait4 (not aggregate process-tree peak memory), logical target-tree bytes and compiler-message/artifact evidence. Cold means a fresh target directory, not flushed OS caches; warm means a repeated operation with that target directory. Retain only task-owned evidence; the temporary workspace and targets are removed. Compare equivalent toolchains, workloads, configuration and host conditions; this baseline alone proves neither end-to-end Agent acceleration nor cross-worktree cache safety. The isolated integrated data-path acceptance separately exercises Rustup-style worker executable aliases through the actual candidate command, argv, job and terminal paths and checks privileged PATH separation without installing Rust.

For an actual authenticated Rust development workflow on the isolated candidate,
use an existing installed worker toolchain (the example path is a selection,
not an installation requirement):

```bash
sudo python3 -B tests/integrated_data_path.py /absolute/task/path/candidate \
  --terminal-only --rust-native-toolchain /absolute/worker/toolchain/directory
```

To exercise native Cargo timeout/recovery independently, use the same isolated root candidate fixture and toolchain with the additional `--rust-native-cancel-only` flag. It configures only its disposable Agent with the supported 10-second command timeout, waits in a real build script after 700 native compiler warnings, checks the exact child generation stopped, retrieves the complete captured JSONL by existing job output offsets, rejects fabricated successful completion and reruns Cargo on the same target after an explicit versioned release input. This is not a host-wide timeout change, a persistent-job restart test or proof of arbitrary detached subprocess cleanup.


The optional proof copies the existing native Rustup proxy as the worker and
uses native Rustup's local toolchain link in the disposable worker HOME.
It does not modify or download the selected installed toolchain. It creates
the multi-crate fixture through versioned workspace operations, compares passive
declarations with actual Cargo metadata and compiler identity, exercises bare
Cargo commands, native project semantic queries with cross-crate source versions,
and a real build-script UID marker proving worker execution. A native cross-crate
rename produces exact-version edits, applies through workspace_apply_edits,
compiles via authenticated run_program, and restores the original fixture using
fresh versions. Cold/warm Cargo
checks use a separate fresh target from the analyzer. The proof also exercises
warm artifact freshness, an E0308 failure and versioned recovery,
alternate features, successful compiler warnings, an intentional failing test,
then repaired native tests and doctests. Where jq is available, it
demonstrates compact native compiler-message selection without losing
structured spans, suggestions or severity; exact stdout/stderr remain in the
fixture until cleanup. This is an optional source/candidate acceptance check,
not installed Agent, full-graph consistency, multiple-version, persistent-job or
cross-worktree performance proof.

For contained native Rust debugging, provision a compatible trusted LLDB/DAP
adapter through the existing optional-adapter contract (see OPERATIONS.md).
On the disposable systemd test host, as the worker, build the fixture with an
installed compatible compiler into a new, exact absolute worker-owned directory:

```bash
project=$(mktemp -d /absolute/worker/workspaces/rust-dap.XXXXXX)
PYTHONPATH=tests python3 -B -c 'from rust_native_acceptance import RUST_DAP_SOURCE; print(RUST_DAP_SOURCE, end="")' > "$project/probe.rs"
rustc --edition=2024 -g -C opt-level=0 "$project/probe.rs" -o "$project/probe"
"$project/probe"
```

Then, in the dedicated root test environment, run:

```bash
sudo python3 -B tests/integrated_data_path.py /absolute/task/path/candidate \
  --terminal-only --rust-dap-workspace "$project"
```

The executable's DWARF source path must match the selected workspace. When
transferring a fixture to an isolated guest, compile with the appropriate
explicit source path remapping. The test uses its own transient systemd
Executor unit, shared DAP operations, real native breakpoints, stack and locals,
step-over (10 to 20), exact source/ELF versions, cross-principal denials and
verified private cgroup cleanup. It does not change occupied Agent services.
Run with the legacy trusted adapter or a verified selected profile as appropriate;
profile activation/rollback is a separate explicit operator action. A PASS is
candidate-level evidence, not installed Stable or end-client acceptance.

The optional real native project LSP tests use existing worker-owned Rustup and
toolchain binaries (including rust-analyzer). On an unprivileged Linux worker
with the standard runtime prerequisites:

```bash
AGENT_RUST_PROJECT_PROOF_RUSTUP=/absolute/worker/rustup \
AGENT_RUST_PROJECT_PROOF_TOOLCHAIN=/absolute/worker/toolchain/directory \
go test ./internal/executor ./internal/mcp -run 'TestCodeInspectRealRustProjectBatch|TestDirectMCPRustProjectAcceptance' -count=1 -v
```

The isolated authenticated native Rust fixture also exercises a real Cargo
failure with 1,800 warnings and a compiler error above the inline output
budget. It checks the native exit/build-finished truth and reconstructs every
original JSONL diagnostic via the existing byte-offset output reader, rather
than trusting a truncated preview. The fixture-owned affected-validation
example derives reverse dependencies from actual selected Cargo metadata and
Git changes, checks a CLI-only test, native C input consumer closure, and
whole-workspace escalation for unclassified manifest, toolchain, build-script
and untracked Cargo config changes. It also widens when the selected native
context or external inputs are not proven, and executes the fixture-wide
all-targets/all-features check and doctest. These are fixture-specific proofs,
not a universal Rust change classifier, arbitrary external-input detector or
complete target/feature matrix. Each consumer must prove its own context and
inputs or widen validation.

The project fixture covers cross-crate navigation, selected feature types,
trait implementation, generated source, proc macros, native diagnostics,
multi-source switch/reopen with monotonic document generations, stale secondary
source and target version conflicts, versioned cross-crate rename planning,
rejection of stale plans before writes, preservation of external edits, native
compilation, cancellation, session cleanup and actual
authenticated MCP transport. The real native project test also compares all eight semantic results for on-demand versus explicitly eager native priming on the same source versions, with REAL_RUST_PRIMING_EQUIVALENCE_PASS. REAL_RUST_EXTERNAL_BUILD_INPUT_PASS additionally verifies that a real build script's external input changes a generated constant's hover type from u32 to u64 across fresh native batches without changing the selected source or manifest version. This is positive freshness evidence for that input, not a complete external-input identity or safe retained cross-call graph cache. Cancellation regressions verify an expired context cannot dispatch another request or consume a buffered native frame. The recovery regression exercises original principal/class/workspace, passive-session exclusion, observation without idle renewal, startup and close audit failure, native exit diagnostics and close after the source directory disappears. The actual bearer MCP test reconnects a second client to list, inspect and close an intentionally stalled worker analyzer, verifies the original request fails and the live broker record disappears. This is recovery of the same running Executor, not durable reattachment to an analyzer across Executor restart. Require the named PASS results, not SKIP;
this is not proof of installed Stable behavior. The existing real passive
Rust test independently verifies source-only Edition 2024, declaration
version invalidation, and that project build scripts and wrapper configuration
do not execute implicitly. Static declaration tests cover Cargo's omitted
edition default, member overrides, inheritance, future declarations and honest
fallback for unresolved/invalid/out-of-scope manifests.

For cross-worktree cache evaluation, add `--worktree-cache-only` to the native
baseline command. It creates two disposable Git worktrees, compares independent
and shared target directories with an identical checkout and a changed native C
dependency, rechecks the first worktree's executable value after the second
build, and verifies concurrent builds in separate target directories. Raw
compiler-artifact freshness, elapsed/CPU/RSS, logical target size and actual
program output are measured. A wrong result from a shared target is reported
as a negative optimization result, never treated as a speedup. Shared
`target/debug` paths do not provide independent output ownership even when
Cargo's latest fingerprint happens to be correct. This experiment does not
change Cargo defaults, impose a project policy, or clean existing caches.
