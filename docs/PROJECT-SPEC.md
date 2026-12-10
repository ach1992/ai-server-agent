# AI Server Agent — Project Specification

**Status:** Owner-approved durable product definition
**Authority:** This is the canonical product-level specification. See [Architecture](ARCHITECTURE.md) for technical boundaries and [Developer Runtime](DEVELOPER-RUNTIME.md) for capability design.

## 1. Product Definition

Persistent worker tasks support optional version-1 recoverable ordered engineering plans through the existing Job tools. Native execution, root/service operations and parallel recipes stay available. The Agent owns validated intent, supervised execution and bounded incremental evidence; the interactive client owns engineering decisions. See [the canonical plan contract](TOOL-REFERENCE.md#recoverable-engineering-plans-version-1) and [architecture](ARCHITECTURE.md#persistent-jobs).

AI Server Agent is a **lightweight, extensible, AI-client-neutral remote execution and development environment** for authorized Linux hosts.

It gives AI clients practical access to capabilities normally absent or restricted in chat environments, so they can perform real software development, system operations, testing, debugging, diagnostics, validation, and recoverable engineering workflows.

The Agent supplies **capabilities and execution infrastructure**. It does not replace AI reasoning, project governance, Git/GitHub, human authorization, or the project's own specifications.

## 2. Mission

Reduce environmental and tooling barriers that prevent AI systems from completing reliable engineering work. An authorized AI should be able to inspect, modify, execute, test, debug, diagnose, and validate real systems with capabilities comparable to an engineer operating that same authorized environment.

**Design objective:** maximize practical AI capability per unit of permanent complexity, preserving simplicity, performance, maintainability, and room for justified future extensions.

## 3. Users and Supported Environments

The intended users are developers, technical operators, AI-assisted engineering teams, and owners of authorized development, validation or production servers.

The current supported platform commitment is Ubuntu 22.04+ and Debian 11+, on amd64/x86_64 and arm64/aarch64, with systemd. The [architecture](ARCHITECTURE.md) and tested release/installer matrix own platform implementation details. Support for new platforms requires evidence and explicit acceptance, not an implicit promise.

Multiple projects may share an Agent/host. Their Git/worktree identities and recoverable runtime operations must remain distinguishable. Shared workspace labels and a common worker UID do **not** imply strong tenant isolation.

## 4. Required Outcomes

### 4.1 Host access and operations

Provide authorized normal and privileged command execution, file and process operations, service control, environment preparation, networking/system diagnostics, and access to relevant Linux tools. Preserve practical root-capable escape hatches when authorized; do not attempt to replace every shell use case with a separate narrow API. Support direct structured executable/argument/stdin execution in the same worker and authorized-root infrastructure, including recoverable persistent work, without replacing the shell.

### 4.2 Software development

Enable repository discovery and recovery, isolated worktree workflows, search, source editing, semantic code intelligence, debugging, builds, tests, terminal use, and ordinary Git/GitHub development flows. Where independently authorized tools and credentials are available, AI work should be able to progress from repository inspection and changes through version control, push, review/CI evidence, and a release-ready handoff without requiring the Agent to become a project manager or GitHub credential broker. Prefer standards and mature native tools. Add first-class structured Agent functionality where it materially improves correctness, semantic fidelity, state ownership, recoverability, or AI usability.

### 4.3 Real validation and diagnosis

Enable realistic application, service, browser, database, integration, fault-reproduction, performance, and recovery tests on authorized hosts. A Validation environment must retain sufficient tools to test AI Server Agent itself; its declared purpose must not make the host incapable of the job.

### 4.4 Recoverability and authoritative project truth

An AI/client must be able to identify server and capability state, determine the actual repository/worktree/HEAD and relevant recoverable operations, and continue after chat or transport loss within the guarantees of each execution mechanism.

Git/GitHub remain the sources of truth for code, project specifications, unresolved work, commits, PRs, reviews, CI, and releases. Agent-owned state is limited to protected operational state needed for reliable execution and recovery; it is not a second project-management database.

### 4.5 Recoverable test environments and protected service access

Provide optional first-class discovery and recoverable lifecycle of **native Incus system containers and Linux VMs** on authorized hosts where Incus is already installed. Identify and reconcile operations against the exact host/guest project/name/UUID, work and stable operation identities and actual native state—not chat handles or a second project database. Preserve independent guests, native guest execution and the existing authorized worker/root command and PTY paths. Incus and VM firmware are never mandatory core dependencies; no speculative provider registry or QEMU compatibility layer is required. [Operations](OPERATIONS.md#managed-test-guests-and-service-credentials-accepted-in-stable-v0123-closed-65) owns actionable identity, capacity and recovery procedures.

Provide a protected **target-service credential store independent of inbound MCP bearer authentication**, with a 30-day default lifetime, renewal/revocation and an explicit no-expiry option. Preserve distinct account/purpose and optional immutable guest identity even when authorized accounts share an endpoint; changes of credential destination origin require approval. Support authorized host/guest and typed HTTP(S), SSH and SQL consumers without placing secrets in MCP arguments/responses, normal audit/log data, command arguments or project files. Human enrollment and reversible-secret retrieval remain protected local-terminal operations. Use bounded, recoverable output with truthful retention limits. [Developer Runtime](DEVELOPER-RUNTIME.md#environment-and-secret-propagation), [Tool Reference](TOOL-REFERENCE.md) and [Operations](OPERATIONS.md) own implementation and operator contracts.

Protected Browser login must use a fresh, identity-bound isolated session, verify credential-entry origin and successful authentication (including explicitly allowed post-auth SSO redirects), and keep the authorized session's Browser inspection and scripting capabilities available afterward without exposing stored secrets. MFA/CAPTCHA and uncertain login outcomes require honest manual recovery. Recoverable work must not depend on previous-chat Browser handles or inferred target identity. Verify actual installed-host and client behavior separately from source tests or release publication; [Testing](TESTING.md) and the owning GitHub Issue retain acceptance evidence.

## 5. Client and Connection Independence

**Direct MCP client access is a first-class product requirement.** No dedicated upstream-connector implementation or acceptance is in the current Agent scope. An intermediary integration would require a separate explicit Owner decision and must not become a prerequisite for standalone operation.

MCP is the current common protocol, and the core remains AI-provider/client neutral. Any separately authorized client integration must reuse existing Agent capabilities and authorization semantics rather than introduce a duplicate execution stack. Compatibility claims require observed client-side evidence. Independently installed local MCP tools are optional consumers of the same Agent worker/session infrastructure: discover and invoke compatible tools dynamically, reuse their native installation and state ownership, and preserve standalone operation without a second required connector or package-manager framework. Downstream compatibility claims also require actual observed evidence.

AI-facing guidance must fit the capability and its actual use: explain selection, prerequisites, invocation, outcome interpretation and recovery where they matter. Keep simple guidance concise and complex guidance as detailed as useful, with deeper reference material on demand. Optimize for successful AI decisions and total task effort, not arbitrary byte, word or token ceilings on authored instructions, descriptions or hints. Measure metadata size for evidence, not as a standalone pass/fail criterion. Preserve real protocol, diagnostic delivery and resource boundaries.

## 6. Authority and Security Without Artificial Disability

Authorized capability must remain broad: legitimate user-directed engineering work should not be arbitrarily prohibited under a generic claim of security.

Security comes from real authentication, authorization, explicit scope, trusted execution boundaries, bounded resource use, secret protection, operation-sensitive approval, lifecycle safety, and honest audit/diagnostics—not from removing useful capabilities.

Risk warnings and documentation inform operators but do not replace controls required for correctness, credentials, or integrity. Untrusted workspace/repository content must not silently execute through actions described as passive inspection. Privileged shell and privileged file access remain genuinely root-capable and are never advertised as a sandbox.

## 7. Resource Economy and Performance

Keep the persistent control-plane footprint small in CPU, RAM, disk, services, ports, dependencies, background work, and global host configuration. Preserve host capacity and ports 80/443 for user/AI workloads by default.

Operational concurrency, timeouts, retention, and resource budgets should have suitable defaults and be operator-adjustable or resource-aware where justified. Avoid arbitrary, fixed product-level ceilings unrelated to technical constraints. Finite protocol, security, and system-integrity bounds may remain mandatory. Provide useful capacity errors rather than silent queuing, unbounded memory growth, or false success.

Optimize from representative evidence instead of speculative complexity.

## 8. Simplicity and Future Extensibility

Prefer a small number of reusable primitives for execution, state ownership, worker/root boundaries, terminal/jobs, file operations, audit, and protocol integration.

Use mature external CLIs, language servers, debuggers, and browser tools directly when suitable. Specialized runtimes should generally be optional and independently discoverable. Add a narrowly scoped extension point only when an actual capability needs it. Do not build a generic framework, daemon fleet, plugin marketplace, scheduler, or resource orchestrator in anticipation of unknown future work.

## 9. Installation, Update, and Diagnosis

Installation, configuration, ordinary maintenance, troubleshooting, safe update, and repair must be understandable and reproducible, with verifiable release identities.

**Installation and supported-update contract:** verify clean first installation on an authorized disposable host and, for each new supported Stable release, verify the existing protected updater/rollback trust and preservation requirements affected by that release. Migration from unsupported pre-baseline Agent generations is **not** promised; ordinary upgrades from eligible published Stable installations must preserve applicable credentials, configuration, workspace data, and operational contracts. A source-only test or an immutable release publication does not verify an occupied host was upgraded. Never alter an occupied host or discard unrelated state merely for acceptance, and do not invent a universal old-version migration framework.

Errors should identify the failed operation, likely cause, and actionable recovery or diagnostic path without exposing secrets. Agent operations must preserve unrelated services, files, listening ports, and network configuration except where the owner explicitly authorizes the change.

## 10. Environment Purpose Profiles

An instance may declare an operational **purpose**:

- **Development**: preferred host for Git/source editing, builds, debugging, and normal project development.
- **Validation**: preferred host for installing and testing candidates, realistic integration/E2E checks, issue reproduction, and gathering acceptance evidence.
- **Production**: live services and data; prefer passive inspection and ask for a new, operation-specific human confirmation before each state-changing action. Previous consent must not be treated as covering later actions.

A profile is **descriptive AI guidance, not an access-control tier, binary variant, or separate installation**. All profiles preserve the same core MCP/root/worker capabilities and may install the same optional tools. Production does **not** implement a per-operation consent verifier, enforce read-only mode, or override existing policies; clients can ignore instructions. GitHub credentials, optional tools, and server authorization are independent of profile choice.

The selected purpose and a non-secret optional server label should be discoverable through authenticated environment metadata and concise MCP instructions where clients support them. An operator can change a profile without reinstalling. A client may choose another use of a host when explicitly authorized; instructions alone do not enforce policy.

This is a **durable product requirement**, independent of whether a particular installation or client has already passed acceptance. GitHub Issues/PRs and Releases own the implementation, validation and delivery evidence; this specification does not maintain a running status ledger.

## 11. Non-Goals

AI Server Agent is not an IDE, general-purpose hosting panel, AI reasoning engine, project-management database, GitHub replacement, mandatory multi-server fleet controller, universal workflow scheduler, or broad AI framework.

It does not require every programming language, database, browser, container runtime, or toolchain to be installed with the core. It does not promise unlimited host capacity, absolute security from malicious authorized shell commands, or identical tool presentation by every AI client.

## 12. Success and Completion Criteria

The product meets its intended outcome when a supported AI client can reliably authenticate, identify the host and available capabilities, perform substantial authorized development or validation workflows, inspect actionable evidence, and recover relevant work without reliance on chat history.

Installation, updates, and failure recovery must be reproducible and diagnosable; host capability must not be unnecessarily obstructed by the Agent itself. Operational concurrency and retained state must be understandable and manageable for the supported host environment. On a Production-designated instance, the authenticated client must be able to discover the purpose and receive its fresh-consent guidance without any claim that the Agent verifies approval or enforces read-only access.

Representative success must be demonstrated through an authorized direct-client development workflow, a realistic Validation-host test and diagnosis workflow, and recovery of relevant in-progress work after a client/chat interruption, using exact repository/host identity. Specific workflow fixtures, negative cases and release gates belong to [Testing](TESTING.md) and their owning Issues, not to this product-level document.

A source implementation or green unit CI is not automatically an installed/client-verified release. Each shipped capability must satisfy the corresponding actual protocol, operating-system, security, integration, error, resource, recovery, and delivery acceptance required by its work item.

## 13. Specification Governance

This document alone is the **canonical product-level intent**. Changing its mission, boundaries, durable operating principles, supported-environment commitments, or completion definition requires explicit Owner approval.

[Architecture](ARCHITECTURE.md) owns technical design; [Developer Runtime](DEVELOPER-RUNTIME.md) owns detailed capability design; [Testing](TESTING.md) owns validation strategy; [AGENTS.md](../AGENTS.md) owns coding-agent conventions; [README.md](../README.md) owns user-facing introduction, installation, navigation, and usage.

Issues/PRs/checks/releases own active work, evidence, and delivery. Do **not** duplicate live status, chat handoffs, versions of optional adapters, secrets, or historical acceptance logs here.
