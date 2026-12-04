"""Optional real Rust consumer of the existing isolated authenticated MCP fixture.

No privileged native Rust execution, installed-service changes, network fetches,
or writes to the existing toolchain. Register a local native toolchain link in
the disposable worker HOME using native Rustup; all project operations use MCP.
"""
import base64
import json
from pathlib import Path
import shlex

from rust_native_baseline import FILES


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def exercise(call, workspace, worker_home, installed_rustup, toolchain_dir, worker_uid, *, cancellation_only=False):
    def invoke(name, arguments, success=True):
        result, wire, text = call(name, arguments)
        require(result.get("ok") is success,
                f"{name}: expected success={success}, observed "
                f"{result.get('error_code')}/{result.get('exit_code')}: "
                f"{str(result.get('error', ''))[:300]} "
                f"stdout_tail={str(result.get('output', ''))[-1200:]} "
                f"stderr_tail={str((result.get('stderr') or {}).get('output', ''))[-2000:]}")
        return result, wire, text

    project = workspace / "rust-project"
    evidence_dir = workspace / "rust-evidence"
    native_target = project / "native-check-target"
    cargo_bin = worker_home / ".cargo" / "bin"
    alias = "asa-native-fixture"

    def program(executable, args=(), *, cwd=None, parse_json=False, success=True):
        arguments = {"program": {"executable": executable, "args": list(args)},
                     "parse_json": parse_json}
        if cwd is not None:
            arguments["workspace"] = str(cwd)
        return invoke("run_program", arguments, success)

    # The original Rustup proxy and installed compiler remain worker-owned
    # resources. Copy the proxy under worker credentials; native linking changes
    # only this fixture's HOME. No root process executes either resource.
    program("cp", [str(installed_rustup), str(cargo_bin / "rustup")])
    for name in ("cargo", "rustc", "rustdoc", "rustfmt", "cargo-clippy", "rust-analyzer"):
        program("ln", ["-s", "rustup", str(cargo_bin / name)])
    program("rustup", ["toolchain", "link", alias, str(toolchain_dir)])
    if cancellation_only:
        return exercise_cancellation(invoke, program, project)
    program("mkdir", ["-p", str(evidence_dir), str(project),
                     *(str(project / Path(name).parent) for name in FILES)])
    sources = dict(FILES)
    # Ignore only known generated outputs of this disposable fixture, not
    # arbitrary untracked files that could be project/build inputs.
    sources[".gitignore"] = "/target/\n/native-check-target/\n/core/MCP-RUST-PROJECT-UID\n"
    # Native build-script execution is authorized only by this explicit
    # project fixture. Prove it actually runs with the selected worker UID.
    sources["core/build.rs"] = sources["core/build.rs"].replace(
        "fn main() {", """fn main() {
    let uid = std::process::Command::new("id").arg("-u").output().unwrap();
    std::fs::write("MCP-RUST-PROJECT-UID", uid.stdout).unwrap();""", 1)
    sources["rust-toolchain.toml"] = '[toolchain]\nchannel = "' + alias + '"\n'
    result, _, _ = invoke("workspace_apply_edits", {
        "workspace": str(project),
        "edits": [{"path": name, "must_not_exist": True, "content": content}
                  for name, content in sources.items()]})
    require(json.loads(result["output"])["complete"], "source fixture creation incomplete")
    program("git", ["init", "-q"], cwd=project)
    program("git", ["add", "--", "."], cwd=project)
    program("git", ["-c", "user.name=Rust fixture", "-c",
                    "user.email=fixture@example.invalid", "commit", "-qm", "fixture"],
            cwd=project)

    environment, _, _ = call("repository_environment", {"path": str(project)})
    rust = environment.get("rust") or {}
    require(rust.get("resolution_status") == "native_probe_required",
            "passive environment discovery claimed native selection or lacks Rust data")
    require(rust["manifest"]["workspace"]["members"] == ["core", "derive", "cli"],
            "workspace members lost")
    require(rust["manifest"]["workspace"]["package_edition"] == "2024",
            "workspace edition lost")
    require(rust["toolchains"][0]["channel"] == alias,
            "native Rustup toolchain declaration lost")
    require(rust.get("worker_path_candidates", {}).get("cargo") == str(cargo_bin / "cargo"),
            "worker Cargo candidate not discovered")

    compiler, _, _ = program("rustc", ["-vV"], cwd=project)
    cargo, _, _ = program("cargo", ["-V"], cwd=project)
    selection, _, _ = program("rustup", ["show", "active-toolchain"], cwd=project)
    require(selection["output"].startswith(alias + " "),
            "Rustup did not select the fixture's repository-owned toolchain")
    native_compiler, _, _ = program(str(Path(toolchain_dir) / "bin" / "rustc"), ["-vV"])
    require(native_compiler["output"] == compiler["output"],
            "native proxy selected an unexpected compiler")
    rustdoc, _, _ = program("rustdoc", ["--version"], cwd=project)
    program("cargo", ["generate-lockfile", "--offline"], cwd=project)
    program("git", ["add", "--", "Cargo.lock"], cwd=project)
    program("git", ["-c", "user.name=Rust fixture", "-c",
                    "user.email=fixture@example.invalid", "commit", "-qm", "native lockfile"],
            cwd=project)
    metadata, _, _ = program("cargo", ["metadata", "--format-version", "1", "--locked",
                                      "--offline"], cwd=project, parse_json=True)
    require(metadata.get("json_status") == "valid", "native metadata not parsed")
    graph = metadata["json_output"]
    require(len(graph["workspace_members"]) == 3 and
            {p["edition"] for p in graph["packages"]} == {"2021", "2024"},
            "native metadata lost workspace members/editions")

    source_path = "cli/src/main.rs"
    stat, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": source_path})
    target_stat, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": "core/src/lib.rs"})
    column = sources[source_path].index("calculate") + 1
    marker_stat, _, _ = call("workspace_stat", {
        "workspace": str(project), "path": "core/MCP-RUST-PROJECT-UID"})
    require(not marker_stat.get("ok"), "build script ran before explicit project inspection")
    semantic, semantic_wire, _ = invoke("code_project_inspect", {
        "workspace": str(project), "path": source_path, "file_version": stat["file_version"],
        "queries": [{"method": "definition", "character": column},
                    {"method": "hover", "character": column},
                    {"method": "symbols", "path": "core/src/lib.rs",
                     "file_version": target_stat["file_version"]},
                    {"method": "signature_help", "character": column + len("calculate")},
                    {"method": "rename", "character": column, "new_name": "renamed_calculate"}]})
    semantic_report = json.loads(semantic["output"])
    require(semantic_report["complete"] and semantic_report["graph_status"] == "native_ready",
            "real project-aware graph not ready")
    require(any(location.get("uri") == "core/src/lib.rs" and
                location.get("file_version") == target_stat["file_version"]
                for location in semantic_report["results"][0]["result"]),
            "cross-crate definition did not preserve exact target version")
    require("u32" in json.dumps(semantic_report["results"][1]["result"]),
            "actual project hover type missing")
    require(semantic_report["source_versions"]["core/src/lib.rs"] == target_stat["file_version"] and
            semantic_report["source_versions"][source_path] == stat["file_version"] and
            "calculate" in json.dumps(semantic_report["results"][2]["result"]),
            "multi-source native symbol query lost source version or result")
    uid_marker, _, _ = invoke("workspace_read", {
        "workspace": str(project), "path": "core/MCP-RUST-PROJECT-UID"})
    require(uid_marker["output"].strip() == str(worker_uid),
            "native project execution did not retain worker UID")

    rename = semantic_report["results"][4]["result"]
    expected_versions = {source_path: stat["file_version"],
                         "core/src/lib.rs": target_stat["file_version"]}
    require(rename["status"] == "versioned_plan" and
            {e["path"]: e["file_version"] for e in rename["edits"]} == expected_versions,
            "cross-crate rename did not produce exact source/target versions")
    for item in rename["edits"]:
        require("renamed_calculate" in item["content"], "native rename content missing")
    applied, _, _ = invoke("workspace_apply_edits", {
        "workspace": str(project), "edits": rename["edits"]})
    require(json.loads(applied["output"])["complete"], "native rename plan failed to apply")
    renamed_build, _, _ = program("cargo", ["check", "--workspace", "--locked", "--offline"],
                                  cwd=project)
    # Restore with fresh exact versions, not the obsolete plan. Do not claim
    # that rename has updated every configuration or prose/doctest reference.
    restore = []
    for name in expected_versions:
        current, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": name})
        restore.append({"path": name, "file_version": current["file_version"],
                        "content": sources[name]})
    restored, _, _ = invoke("workspace_apply_edits", {"workspace": str(project), "edits": restore})
    require(json.loads(restored["output"])["complete"], "rename fixture restore failed")
    program("git", ["diff", "--exit-code", "HEAD", "--"], cwd=project)

    # The semantic session may already have populated Cargo default target/.
    # Keep the native cold/warm measurements on a fresh independent target.
    def cargo_check(success=True):
        result, wire, text = program(
            "cargo", ["check", "--workspace", "--locked", "--offline", "--message-format=json",
                      "--target-dir", str(native_target)],
            cwd=project, success=success)
        require(result.get("output_encoding") == "utf-8" and not result.get("truncated"),
                "fixture stdout incomplete")
        records = [json.loads(line) for line in result["output"].splitlines()]
        require(records and records[-1] == {"reason": "build-finished", "success": success},
                "Cargo build-finished disagrees with process result")
        return result, records, wire, text

    cold, cold_records, cold_wire, _ = cargo_check()
    require(any(r.get("reason") == "compiler-artifact" and r.get("fresh") is False
                for r in cold_records), "cold Cargo target was not fresh")
    warm, warm_records, warm_wire, _ = cargo_check()
    artifacts = [r for r in warm_records if r.get("reason") == "compiler-artifact"]
    require(artifacts and all(r.get("fresh") is True for r in artifacts),
            "unchanged warm Cargo check rebuilt an artifact")

    path = "cli/src/main.rs"
    original = sources[path]

    def edit(content):
        version, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": path})
        edited, _, _ = invoke("workspace_apply_edits", {"workspace": str(project), "edits": [{
            "path": path, "file_version": version["file_version"], "content": content}]})
        require(json.loads(edited["output"])["complete"], "versioned edit incomplete")

    edit(original + 'fn broken() -> u32 { "wrong" }\n')
    failed, records, raw_wire, _ = cargo_check(False)
    require(failed["exit_code"] == 101 and not failed.get("timed_out"),
            "compiler failure lost native process outcome")
    errors = [r for r in records if r.get("reason") == "compiler-message" and
              (r["message"].get("code") or {}).get("code") == "E0308"]
    require(len(errors) == 1 and any(
        span.get("is_primary") and span["file_name"] == path and span["line_start"] == 4
        for span in errors[0]["message"]["spans"]), "native error location lost")

    # Demonstrate selection using existing execution, not a Cargo-specific MCP
    # tool. Keep original stdout/stderr in worker-owned sibling evidence files,
    # report native failure before selecting records, and verify selected data
    # against the raw records. jq is optional and used only when installed.
    out = evidence_dir / "compiler.stdout"
    err = evidence_dir / "compiler.stderr"
    command = ("cargo check --workspace --locked --offline --message-format=json --target-dir "
               + shlex.quote(str(native_target)) + " >"
               + shlex.quote(str(out)) + " 2>" + shlex.quote(str(err)))
    saved, _, _ = invoke("run_command", {"workspace": str(project), "command": command}, False)
    require(saved["exit_code"] == 101, "redirected Cargo failure lost exit status")
    raw, _, _ = invoke("workspace_read", {"workspace": str(evidence_dir),
                                         "path": out.name})
    require(raw.get("eof") and raw.get("output_encoding") == "utf-8",
            "retained native compiler stream incomplete")
    raw_records = [json.loads(line) for line in raw["output"].splitlines()]
    native_messages = [r for r in raw_records if r.get("reason") == "compiler-message"]
    require(native_messages and raw_records[-1].get("success") is False,
            "native compiler evidence missing")
    selector_status, _, _ = call("run_command", {"workspace": str(project),
                                                 "command": "command -v jq"})
    selection_evidence = {"available": bool(selector_status.get("ok")),
                          "raw_stdout_bytes": raw["bytes_seen"]}
    if selector_status.get("ok"):
        selected, selected_wire, _ = program(
            "jq", ["-c", 'select(.reason == "compiler-message") | .message | del(.rendered)',
                   str(out)], cwd=project)
        require(not selected.get("truncated"), "selected diagnostic stream incomplete")
        selected_records = [json.loads(line) for line in selected["output"].splitlines()]
        expected = [{key: value for key, value in r["message"].items() if key != "rendered"}
                    for r in native_messages]
        require(selected_records == expected,
                "selection lost structured severity/spans/suggestions/children")
        selection_evidence.update({"selected_stdout_bytes": selected["bytes_seen"],
                                   "selected_wire_bytes": selected_wire,
                                   "records": len(selected_records),
                                   "original_stream_version": raw["file_version"]})
    edit(original)
    repaired, _, _, _ = cargo_check()
    edit(original.replace('fn main() {', 'fn main() { let unused_fixture = 1;'))
    _, warning_records, _, _ = cargo_check()
    require(any(r.get("reason") == "compiler-message" and
                r["message"].get("level") == "warning" and
                (r["message"].get("code") or {}).get("code") == "unused_variables"
                for r in warning_records), "successful build warning was lost")
    # Real mixed compiler diagnostics larger than the inline preview. Recover
    # the complete original JSONL by native byte offsets, including any
    # UTF-8 sequences split at a window boundary. No new Cargo-specific API.
    warning_count = 1800
    noisy = "fn main() {\n" + "".join(
        f"    let unused_fixture_{i} = {i};\n" for i in range(warning_count)
    ) + '}\nfn broken() -> u32 { "wrong" }\n'
    edit(noisy)
    large, large_wire, _ = program(
        "cargo", ["check", "--workspace", "--locked", "--offline", "--message-format=json",
                  "--target-dir", str(native_target)], cwd=project, success=False)
    require(large["exit_code"] == 101 and not large.get("timed_out") and
            large.get("truncated") and large.get("job_id") and
            large["bytes_seen"] > large["bytes_returned"],
            "large native failure lacks explicit preview/recovery semantics")
    restored = bytearray()
    reads = 0
    while len(restored) < large["bytes_seen"]:
        offset = len(restored)
        part, _, _ = invoke("job_output", {"job_id": large["job_id"], "stream": "stdout",
                                           "offset": offset, "limit": 1048576})
        require(not part.get("retention_truncated") and part["next_offset"] > offset,
                "native compiler stream has a gap or no progress")
        data = (base64.b64decode(part["output"]) if part["output_encoding"] == "base64"
                else part["output"].encode("utf-8"))
        require(part["next_offset"] == offset + len(data) and
                part["current_end"] == large["bytes_seen"],
                "native diagnostic offset/count mismatch")
        restored.extend(data)
        reads += 1
        require(part["eof"] == (len(restored) == large["bytes_seen"]),
                "native diagnostic EOF disagrees with byte count")
    recovered = [json.loads(line) for line in restored.splitlines()]
    recovered_warnings = [r["message"] for r in recovered
                          if r.get("reason") == "compiler-message" and
                          (r["message"].get("code") or {}).get("code") == "unused_variables"]
    recovered_errors = [r["message"] for r in recovered
                        if r.get("reason") == "compiler-message" and
                        (r["message"].get("code") or {}).get("code") == "E0308"]
    require(len(recovered_warnings) == warning_count and
            all(w["level"] == "warning" for w in recovered_warnings) and
            {span["line_start"] for w in recovered_warnings for span in w["spans"]
             if span.get("is_primary") and span["file_name"] == path} ==
            set(range(2, warning_count + 2)),
            "native warning codes, levels or source spans lost during recovery")
    require(len(recovered_errors) == 1 and recovered_errors[0]["level"] == "error" and
            any(s.get("is_primary") and s["file_name"] == path
                for s in recovered_errors[0]["spans"]) and
            recovered[-1] == {"reason": "build-finished", "success": False},
            "large native failure truth lost during recovery")
    large_evidence = {"exit": large["exit_code"], "stdout_bytes": len(restored),
                      "preview_bytes": large["bytes_returned"], "wire_bytes": large_wire,
                      "recovery_windows": reads, "warning_count": len(recovered_warnings),
                      "error_code": "E0308", "result": "PASS"}
    edit(original + '#[test]\nfn intentional_failure() { assert_eq!(1, 2); }\n')
    bad_test, _, _ = program("cargo", ["test", "-p", "fixture_cli", "--locked", "--offline",
                                           "--target-dir", str(native_target)],
                             cwd=project, success=False)
    require(bad_test["exit_code"] == 101 and
            "intentional_failure ... FAILED" in bad_test["output"] and
            "test result: FAILED." in bad_test["output"],
            "native failing test was not distinguished from a successful build")
    edit(original)
    alt, _, _ = program("cargo", ["check", "-p", "fixture_cli", "--no-default-features",
                                 "--locked", "--offline", "--target-dir", str(native_target)], cwd=project)
    require(alt["exit_code"] == 0, "alternative feature selection failed")
    tested, _, _ = program("cargo", ["test", "--workspace", "--locked", "--offline",
                                     "--target-dir", str(native_target)],
                           cwd=project)
    require("test cli_works ... ok" in tested["output"] and
            "test expected ... ok" in tested["output"] and
            any("core/src/lib.rs - calculate" in line and line.endswith("... ok")
                for line in tested["output"].splitlines()) and "Doc-tests" in
            (tested.get("stderr") or {}).get("output", ""),
            "native test/doctest outcome not observed")
    # Demonstrate project-owned affected validation using the already
    # resolved native graph and actual Git changes. This fixture explicitly
    # owns every classified source/build input, selected feature/target
    # configuration, and generated-output ignore. It is not a universal Rust
    # policy or permission to narrow unknown consumer projects.
    nodes = graph["resolve"]["nodes"]
    members = set(graph["workspace_members"])
    package_by_id = {p["id"]: p for p in graph["packages"]}
    owner_by_path = {}
    for member in members:
        package_dir = Path(package_by_id[member]["manifest_path"]).parent
        for name in ("cli/src/main.rs", "core/src/lib.rs", "core/native.c",
                     "derive/src/lib.rs"):
            if (project / name).is_relative_to(package_dir):
                owner_by_path[name] = member

    def paths_from_git(args):
        result, _, _ = program("git", args, cwd=project)
        data = (base64.b64decode(result["output"]) if result["output_encoding"] == "base64"
                else result["output"].encode("utf-8"))
        return {name.decode("utf-8") for name in data.split(b"\0") if name}

    def affected(*, same_native_context=True, external_inputs_proven=True):
        # HEAD includes the exact lockfile used for metadata. Any change
        # outside the explicitly proven fixture inputs widens validation.
        changed = paths_from_git(["diff", "--name-only", "--no-renames", "-z", "HEAD", "--"])
        changed |= paths_from_git(["ls-files", "--others", "--exclude-standard", "-z"])
        if not same_native_context or not external_inputs_proven:
            return changed, members, "whole_workspace_unverified_context"
        if not changed.issubset(owner_by_path):
            return changed, members, "whole_workspace_unclassified_input"
        selected = {owner_by_path[name] for name in changed}
        while True:
            expanded = selected | {n["id"] for n in nodes
                                   if n["id"] in members and selected.intersection(n["dependencies"])}
            if expanded == selected:
                break
            selected = expanded
        return changed, selected, "fixture_selected_native_graph"

    def selected_names(selected):
        return sorted(package_by_id[member]["name"] for member in selected)

    edit(original + "// local CLI-only edit\n")
    changed, selected, policy = affected()
    require(changed == {path} and selected_names(selected) == ["fixture_cli"] and
            policy == "fixture_selected_native_graph", "CLI-only affected evidence incorrect")
    targeted, _, _ = program(
        "cargo", ["test", "-p", "fixture_cli", "--locked", "--offline",
                  "--target-dir", str(native_target)], cwd=project)
    require("test cli_works ... ok" in targeted["output"], "targeted native test failed")
    edit(original)
    native_source = "core/native.c"
    native_stat, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": native_source})

    def edit_fixture_file(name, version, content):
        result, _, _ = invoke("workspace_apply_edits", {"workspace": str(project),
                              "edits": [{"path": name, "file_version": version, "content": content}]})
        require(json.loads(result["output"])["complete"], "fixture input edit incomplete")

    edit_fixture_file(native_source, native_stat["file_version"], sources[native_source] + "// changed input\n")
    changed, selected, policy = affected()
    require(changed == {native_source} and selected_names(selected) == ["fixture_cli", "fixture_core"],
            "native C input consumer closure incorrect")
    native_stat, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": native_source})
    edit_fixture_file(native_source, native_stat["file_version"], sources[native_source])
    # Context/configuration/build inputs outside the classified source set
    # cannot inherit a narrowed plan, even when the selected graph is unchanged.
    conservative = {}
    for name in ("Cargo.toml", "rust-toolchain.toml", "core/build.rs"):
        before, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": name})
        suffix = "// context change\n" if name.endswith(".rs") else "# context change\n"
        edit_fixture_file(name, before["file_version"], sources[name] + suffix)
        changed, selected, policy = affected()
        require(changed == {name} and selected == members and
                policy == "whole_workspace_unclassified_input",
                "unknown build/graph context failed to widen: " + name)
        conservative[name] = policy
        after, _, _ = invoke("workspace_stat", {"workspace": str(project), "path": name})
        edit_fixture_file(name, after["file_version"], sources[name])
    # Include untracked local Cargo config in change evidence.
    program("mkdir", ["-p", ".cargo"], cwd=project)
    config_path = ".cargo/config.toml"
    invoke("workspace_apply_edits", {"workspace": str(project), "edits": [
        {"path": config_path, "must_not_exist": True, "content": "[build]\n"}]})
    changed, selected, policy = affected()
    require(changed == {config_path} and selected == members and
            policy == "whole_workspace_unclassified_input",
            "untracked Cargo config incorrectly narrowed validation")
    conservative[config_path] = policy
    program("rm", ["--", config_path], cwd=project)
    program("rmdir", [".cargo"], cwd=project)
    require(not affected()[0], "fixture Git source state not restored")
    # The fixture's selected graph is not evidence for other native contexts
    # or a project with unproven external build inputs. Widen explicitly.
    for context, options in (("different_native_context", {"same_native_context": False}),
                             ("unproven_external_inputs", {"external_inputs_proven": False})):
        changed, selected, policy = affected(**options)
        require(not changed and selected == members and
                policy == "whole_workspace_unverified_context",
                "unverified context accepted a narrowed/no-op plan")
        conservative[context] = policy
    # Exercise the wider native commands, including target kinds and doctests.
    # This fixture owns the expected feature matrix, not all Rust projects.
    all_targets, _, _ = program("cargo", ["check", "--workspace", "--all-targets",
                                         "--all-features", "--locked", "--offline",
                                         "--target-dir", str(native_target)], cwd=project)
    all_docs, _, _ = program("cargo", ["test", "--workspace", "--doc", "--all-features",
                                      "--locked", "--offline", "--target-dir", str(native_target)],
                             cwd=project)
    require("test result: ok" in all_docs["output"], "wide native doctest failed")
    affected_evidence = {"result": "PASS", "cli_edit": ["fixture_cli"],
                         "native_c_edit": ["fixture_cli", "fixture_core"],
                         "manifest_edit": "whole_workspace",
                         "conservative_contexts": conservative,
                         "all_targets_all_features_ms": all_targets["duration_ms"],
                         "all_features_doctest_ms": all_docs["duration_ms"],
                         "targeted_test_ms": targeted["duration_ms"],
                         "prior_full_workspace_test_ms": tested["duration_ms"],
                         "scope": "fixture-known inputs, selected native graph; not a universal planner"}

    return {"sample": "authenticated_native_rust_development", "result": "PASS",
            "toolchain_selection": selection["output"].strip(),
            "rustc": compiler["output"].splitlines()[0],
            "cargo": cargo["output"].strip(), "rustdoc": rustdoc["output"].strip(),
            "workspace_members": 3,
            "warm_artifacts_fresh": len(artifacts), "cold_check_ms": cold["duration_ms"],
            "warm_check_ms": warm["duration_ms"], "cold_wire_bytes": cold_wire,
            "warm_wire_bytes": warm_wire, "error_code": "E0308",
            "native_error_exit": failed["exit_code"], "native_error_wire_bytes": raw_wire,
            "repaired_check_ms": repaired["duration_ms"],
            "diagnostic_selection": selection_evidence,
            "large_native_diagnostics": large_evidence,
            "affected_validation": affected_evidence,
            "alternate_features": "PASS", "warning_severity": "PASS",
            "project_semantics": {"result": "PASS", "worker_uid": worker_uid,
                                  "versioned_rename_files": sorted(expected_versions),
                                  "renamed_cargo_check_ms": renamed_build["duration_ms"],
                                  "duration_ms": semantic["duration_ms"],
                                  "native_initialization_ms": semantic_report["initialization_ms"],
                                  "wire_bytes": semantic_wire,
                                  "server_info": semantic_report["server_info"]},
            "native_failed_test_exit": bad_test["exit_code"], "test_and_doctest": "PASS"}


def exercise_cancellation(invoke, program, project):
    """Actual Cargo cancellation with retained native compiler JSON.

    The fixture owns both crates and an intentionally waiting build script.
    Its 10-second operator timeout is selected only by the isolated runner,
    not an Agent policy/default change.
    """
    program("mkdir", ["-p", str(project / "src"), str(project / "warned/src")])
    count = 700
    warnings = "pub fn marker() -> u32 {\n" + "".join(
        f"    let unused_cancel_{i} = {i};\n" for i in range(count)
    ) + "    7\n}\n"
    files = {
        "Cargo.toml": '[package]\nname="fixture_cancel"\nversion="0.1.0"\nedition="2024"\n'
                      '[build-dependencies]\nwarned={path="warned"}\n',
        "warned/Cargo.toml": '[package]\nname="warned"\nversion="0.1.0"\nedition="2021"\n',
        "warned/src/lib.rs": warnings,
        "src/main.rs": 'fn main() { println!("native recovery"); }\n',
        "rust-toolchain.toml": '[toolchain]\nchannel="asa-native-fixture"\n',
        "build.rs": """use std::{fs,path::Path,thread,time::Duration};
fn main() {
    // Cargo owns this ordinary same-process-group child.
    assert_eq!(warned::marker(), 7);
    let stat = fs::read_to_string("/proc/self/stat").unwrap();
    fs::write("BLOCKED", stat).unwrap();
    println!("cargo:rerun-if-changed=RELEASE");
    while !Path::new("RELEASE").exists() {
        thread::sleep(Duration::from_millis(50));
    }
    fs::write("COMPLETED", "native build script finished").unwrap();
}
""",
    }
    created, _, _ = invoke("workspace_apply_edits", {
        "workspace": str(project), "edits": [
            {"path": name, "must_not_exist": True, "content": value}
            for name, value in files.items()]})
    require(json.loads(created["output"])["complete"], "cancel fixture creation incomplete")
    program("cargo", ["generate-lockfile", "--offline"], cwd=project)
    argv = ["check", "--locked", "--offline", "--message-format=json"]
    canceled, _, _ = program("cargo", argv, cwd=project, success=False)
    require(canceled.get("process_started") and canceled.get("timed_out") and
            canceled.get("error_code") == "timeout" and canceled["exit_code"] != 0,
            "native timed-out process was not reported as a verified timeout")
    require(canceled.get("truncated") and canceled.get("job_id") and
            canceled["bytes_seen"] > canceled["bytes_returned"],
            "canceled native compiler output lacks full recovery identity")
    require(canceled.get("stderr") and canceled["stderr"]["bytes_seen"] > 0,
            "native Cargo stderr lost during cancellation")
    raw = bytearray()
    windows = 0
    while len(raw) < canceled["bytes_seen"]:
        offset = len(raw)
        part, _, _ = invoke("job_output", {"job_id": canceled["job_id"],
                                           "stream": "stdout", "offset": offset,
                                           "limit": 1048576})
        require(not part.get("retention_truncated") and part["next_offset"] > offset,
                "canceled compiler stream has a retention gap")
        chunk = (base64.b64decode(part["output"]) if part["output_encoding"] == "base64"
                 else part["output"].encode("utf-8"))
        require(part["next_offset"] == offset + len(chunk) and
                part["current_end"] == canceled["bytes_seen"],
                "canceled compiler stream offset/count mismatch")
        raw.extend(chunk)
        windows += 1
        require(part["eof"] == (len(raw) == canceled["bytes_seen"]),
                "canceled compiler stream EOF mismatch")
    # A canceled native stream may end mid-JSON record. Preserve raw bytes,
    # distinguish complete records from a partial tail, and never synthesize
    # a successful build-finished record for a stopped command.
    lines = bytes(raw).splitlines(keepends=True)
    complete = [json.loads(line) for line in lines if line.endswith(b"\n")]
    partial = len(lines[-1]) if lines and not lines[-1].endswith(b"\n") else 0
    native_warnings = [r["message"] for r in complete
                       if r.get("reason") == "compiler-message" and
                       (r["message"].get("code") or {}).get("code") == "unused_variables"]
    require(len(native_warnings) == count and
            all(m["level"] == "warning" for m in native_warnings) and
            {span["line_start"] for m in native_warnings for span in m["spans"]
             if span["is_primary"] and span["file_name"].endswith("warned/src/lib.rs")} ==
            set(range(2, count + 2)),
            "original native diagnostic fields were lost on cancellation")
    require(not any(r.get("reason") == "build-finished" and r.get("success") is True
                    for r in complete), "canceled command reported successful Cargo completion")

    # The build script's actual Linux process generation is recorded before
    # waiting. Verify that exact process is no longer live, not merely that
    # Cargo's parent or the MCP call stopped.
    marker, _, _ = invoke("workspace_read", {"workspace": str(project), "path": "BLOCKED"})
    stat = marker["output"]
    pid = int(stat.split(" ", 1)[0])
    initial = stat[stat.rfind(")") + 2:].split()
    starttime = initial[19]
    def original_alive():
        try:
            data = Path(f"/proc/{pid}/stat").read_text()
        except FileNotFoundError:
            return False
        fields = data[data.rfind(")") + 2:].split()
        return fields[19] == starttime and fields[0] != "Z"
    require(not original_alive(), "canceled build script is still running")
    require(not (project / "COMPLETED").exists(), "canceled script completed unexpectedly")
    released, _, _ = invoke("workspace_apply_edits", {"workspace": str(project),
        "edits": [{"path": "RELEASE", "must_not_exist": True, "content": "continue\n"}]})
    require(json.loads(released["output"])["complete"], "recovery release input not applied")
    # Retain the existing target; a new explicit native check must recover
    # successfully without a manual cache purge or invented successful exit.
    recovered, _, _ = program("cargo", argv, cwd=project)
    if recovered.get("truncated"):
        # The same compiler warnings can be replayed from Cargo's cache.
        # The last native build-finished record must still be in the tail.
        require(recovered.get("tail_bytes", 0) > 0, "recovery preview has no tail")
    require(recovered["exit_code"] == 0 and
            '{"reason":"build-finished","success":true}' in recovered["output"] and
            (project / "COMPLETED").read_text() == "native build script finished",
            "Cargo failed to recover after verified cancellation")
    return {"sample": "authenticated_native_cargo_timeout_recovery", "result": "PASS",
            "timed_out": canceled["timed_out"], "error_code": canceled["error_code"],
            "exit_code": canceled["exit_code"], "signal": canceled.get("signal"),
            "duration_ms": canceled["duration_ms"], "stdout_bytes": len(raw),
            "warning_count": len(native_warnings), "partial_tail_bytes": partial,
            "recovery_windows": windows, "native_stderr_bytes": canceled["stderr"]["bytes_seen"],
            "same_process_group_child_stopped": True,
            "recovered_exit_code": recovered["exit_code"],
            "recovered_duration_ms": recovered["duration_ms"]}


# Keep the exact breakpoint/step fixture with its acceptance consumer.
RUST_DAP_SOURCE = """#[inline(never)]
fn compute(input: i32) -> i32 {
    let mut total = input + 3;
    std::hint::black_box(total);
    total *= 2;
    std::hint::black_box(total);
    total
}
fn main() {
    let result = compute(7);
    println!("result={result}");
}
"""


def exercise_dap(call, workspace, executor_cgroup, other_token, worker_uid):
    """Authenticated optional native LLDB proof in a dedicated Executor cgroup."""
    import time
    def invoke(name, args, *, success=True, bearer_token=None):
        r, wire, _ = call(name, args, bearer_token=bearer_token)
        require(r.get("ok") is success,
                f"{name}: {r.get('error_code')} {r.get('error','')} {str(r.get('output',''))[-1800:]}")
        return r

    ws = {"workspace": str(workspace)}
    ready = invoke("debug_adapter_status", {"language": "rust"})
    adapter = json.loads(ready["output"])
    require(adapter["installed"] and adapter["adapter"] == "rust/lldb-dap",
            "trusted Rust LLDB adapter not available")
    binary = invoke("workspace_stat", dict(ws, path="probe"))
    source = invoke("workspace_stat", dict(ws, path="probe.rs"))
    launch = dict(ws, program="probe", file_version=binary["file_version"],
                  language="rust", mode="exec", stop_on_entry=False)
    stale = invoke("debug_launch", dict(launch, file_version="v1:stale"), success=False)
    require(stale["error_code"] == "debug_program_changed", "stale ELF accepted")
    before = set(executor_cgroup.glob("asa-dap-*"))
    require(not before, "fixture Executor already owns debugger resources")
    start = time.monotonic()
    response = invoke("debug_launch", launch)
    sid = response["session_id"]
    owner = dict(ws, session_id=sid)
    cleaned = False
    try:
        # Kernel ownership is independent of DAP status and wire process IDs.
        groups = set(executor_cgroup.glob("asa-dap-*"))
        require(len(groups) == 1, "expected exactly one private DAP cgroup")
        group = next(iter(groups))
        require((group / "cgroup.events").read_text().find("populated 1") >= 0,
                "private debugger group is not populated")
        require(group.stat().st_uid == 0 and group.stat().st_mode & 0o777 == 0o700,
                "private debugger cgroup ownership invalid")
        denied = invoke("debug_status", owner, success=False, bearer_token=other_token)
        require(denied["error_code"] == "debug_session_not_found", "other principal observed debuggee")
        denied = invoke("debug_stop", owner, success=False, bearer_token=other_token)
        require(denied["error_code"] == "debug_session_not_found", "other principal stopped debuggee")
        stale_source = invoke("debug_breakpoints", dict(owner, path="probe.rs",
                              file_version="v1:stale", lines=[5]), success=False)
        require(stale_source["error_code"] == "debug_source_changed", "stale source breakpoint accepted")
        bp = invoke("debug_breakpoints", dict(owner, path="probe.rs",
                    file_version=source["file_version"], lines=[5]))
        conf = invoke("debug_configure", owner)
        all_events = []
        def record(r):
            if r.get("output"):
                payload = json.loads(r["output"])
                all_events.extend(payload.get("events", []))
                return payload
            return {}
        record(bp); record(conf)
        def stopped(reason):
            deadline = time.monotonic()+10
            while time.monotonic() < deadline:
                for event in all_events:
                    if event.get("event") == "stopped" and event.get("body", {}).get("reason") == reason:
                        return event["body"]
                record(invoke("debug_status", owner))
                time.sleep(.05)
            raise AssertionError(f"native {reason} event missing: {all_events[-8:]}")
        hit = stopped("breakpoint")
        thread_id = hit["threadId"]
        threads = record(invoke("debug_threads", owner))["result"]["threads"]
        require(any(t["id"] == thread_id for t in threads), "stopped thread not observed")
        # Confirm actual worker adapter and debuggee in the same private group.
        processes = []
        for p in (group/"cgroup.procs").read_text().split():
            try:
                exe = Path(f"/proc/{p}/exe").resolve(strict=True)
                uid = Path(f"/proc/{p}").stat().st_uid
                processes.append((str(exe), uid))
            except FileNotFoundError:
                continue
        require(any(exe.endswith("/lldb-dap") and uid == worker_uid for exe,uid in processes),
                f"worker LLDB not in cgroup: {processes}")
        require(any(exe == str(workspace/"probe") and uid == worker_uid for exe,uid in processes),
                f"worker Rust ELF not in cgroup: {processes}")
        def frame():
            result = record(invoke("debug_stack", dict(owner, thread_id=thread_id)))["result"]
            frames = result["stackFrames"]
            require(len(frames) >= 2 and frames[0].get("source",{}).get("path") == "probe.rs",
                    f"native Rust stack/source unavailable: {frames}")
            return frames[0],frames
        def local_values(frame_id):
            scopes = record(invoke("debug_scopes",dict(owner,frame_id=frame_id)))["result"]["scopes"]
            values = {}
            for scope in scopes:
                if scope.get("name","").lower() in ("locals","arguments") and scope.get("variablesReference",0)>0:
                    vs = record(invoke("debug_variables",dict(owner,variables_reference=scope["variablesReference"])))["result"]["variables"]
                    values.update({v["name"]:v.get("value") for v in vs})
            return values
        first, frames = frame()
        require(first["line"] == 5 and "compute" in first["name"],
                f"unexpected native breakpoint frame: {first}")
        vals = local_values(first["id"])
        require(vals.get("input")=="7" and vals.get("total")=="10",
                f"actual Rust locals missing at breakpoint: {vals}")
        all_events.clear()
        record(invoke("debug_next",dict(owner,thread_id=thread_id)))
        stopped("step")
        next_frame,_ = frame()
        new_vals = local_values(next_frame["id"])
        require(next_frame["line"] > first["line"] and new_vals.get("total")=="20",
                f"native step/locals failed: frame={next_frame} values={new_vals}")
        stop_result=invoke("debug_stop",owner)
        require(stop_result["status"] in ("terminated","cleanup_confirmed_adapter_already_exited",
                                         "cleanup_confirmed_adapter_stream_closed"), "unverified stop")
        cleaned=True
        require(not group.exists(), "private DAP group not reclaimed")
        retired=invoke("debug_status",owner,success=False)
        require(retired["error_code"]=="debug_session_not_found","retired debug session accessible")
        return {"sample":"authenticated_native_rust_lldb_dap","result":"PASS",
                "adapter":adapter,"worker_uid":worker_uid,
                "source":"probe.rs","breakpoint_line":first["line"],
                "first_frame":first["name"],"stack_frame_count":len(frames),
                "locals_before":vals,"step_line":next_frame["line"],"locals_after":new_vals,
                "cross_principal_denials":2,"stale_binary_and_source_rejected":True,"private_cgroup_cleanup":True,
                "duration_ms":round((time.monotonic()-start)*1000)}
    finally:
        if not cleaned:
            r,_,_=call("debug_stop",owner)
            require(r.get("ok") and not set(executor_cgroup.glob("asa-dap-*")),
                    "failed Rust DAP session cleanup unverified")
