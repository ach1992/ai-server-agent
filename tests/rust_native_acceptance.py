"""Optional real Rust consumer of the existing isolated authenticated MCP fixture.

No privileged native Rust execution, installed-service changes, network fetches,
or writes to the existing toolchain. Register a local native toolchain link in
the disposable worker HOME using native Rustup; all project operations use MCP.
"""
import json
from pathlib import Path
import shlex

from rust_native_baseline import FILES


def require(condition, message):
    if not condition:
        raise AssertionError(message)


def exercise(call, workspace, worker_home, installed_rustup, toolchain_dir, worker_uid):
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
    program("mkdir", ["-p", str(evidence_dir), str(project),
                     *(str(project / Path(name).parent) for name in FILES)])
    sources = dict(FILES)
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
                    {"method": "signature_help", "character": column + len("calculate")}]})
    semantic_report = json.loads(semantic["output"])
    require(semantic_report["complete"] and semantic_report["graph_status"] == "native_ready",
            "real project-aware graph not ready")
    require(any(location.get("uri") == "core/src/lib.rs" and
                location.get("file_version") == target_stat["file_version"]
                for location in semantic_report["results"][0]["result"]),
            "cross-crate definition did not preserve exact target version")
    require("u32" in json.dumps(semantic_report["results"][1]["result"]),
            "actual project hover type missing")
    uid_marker, _, _ = invoke("workspace_read", {
        "workspace": str(project), "path": "core/MCP-RUST-PROJECT-UID"})
    require(uid_marker["output"].strip() == str(worker_uid),
            "native project execution did not retain worker UID")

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
            "alternate_features": "PASS", "warning_severity": "PASS",
            "project_semantics": {"result": "PASS", "worker_uid": worker_uid,
                                  "duration_ms": semantic["duration_ms"],
                                  "native_initialization_ms": semantic_report["initialization_ms"],
                                  "wire_bytes": semantic_wire,
                                  "server_info": semantic_report["server_info"]},
            "native_failed_test_exit": bad_test["exit_code"], "test_and_doctest": "PASS"}
