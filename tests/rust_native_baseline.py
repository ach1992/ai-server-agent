#!/usr/bin/env python3
"""Opt-in native Rust baseline; no Agent install or third-party downloads.

Use an explicitly selected toolchain in a disposable workspace. Preserve each
native stdout/stderr stream beside the summary in the requested output parent.
Python is only a benchmark driver, not an Agent runtime dependency.
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import platform
import shutil
import subprocess
import sys
import tempfile
import time

FILES = {
    "Cargo.toml": """[workspace]
members = ["core", "derive", "cli"]
resolver = "3"
[workspace.package]
version = "0.1.0"
edition = "2024"
rust-version = "1.85"
""",
    "derive/Cargo.toml": """[package]
name = "fixture_macro"
version.workspace = true
edition = "2021"
[lib]
proc-macro = true
""",
    "derive/src/lib.rs": """use proc_macro::TokenStream;
#[proc_macro]
pub fn generated(_: TokenStream) -> TokenStream {
    "5".parse().unwrap()
}
""",
    "core/Cargo.toml": """[package]
name = "fixture_core"
version.workspace = true
edition.workspace = true
rust-version.workspace = true
links = "fixture_native"
[features]
default = ["native"]
native = []
[dependencies]
fixture_macro = { path = "../derive" }
""",
    "core/build.rs": """use std::{env, fs, path::PathBuf, process::Command};
fn main() {
    let out = PathBuf::from(env::var_os("OUT_DIR").unwrap());
    fs::write(out.join("generated.rs"), "const GENERATED: u32 = 3;").unwrap();
    println!("cargo:rerun-if-changed=native.c");
    if env::var_os("CARGO_FEATURE_NATIVE").is_some() {
        let object = out.join("native.o");
        let archive = out.join("libfixture_native.a");
        assert!(Command::new("cc").args(["-c", "native.c", "-o"])
            .arg(&object).status().unwrap().success());
        assert!(Command::new("ar").arg("crs").arg(&archive)
            .arg(&object).status().unwrap().success());
        println!("cargo:rustc-link-search=native={}", out.display());
        println!("cargo:rustc-link-lib=static=fixture_native");
    }
}
""",
    "core/native.c": "unsigned int fixture_native(void) { return 7; }\n",
    "core/src/lib.rs": """include!(concat!(env!("OUT_DIR"), "/generated.rs"));
#[cfg(feature = "native")]
unsafe extern "C" { fn fixture_native() -> u32; }
pub const ADJUST: u32 = 1;
/// ```
/// assert!(fixture_core::calculate() >= 9);
/// ```
pub fn calculate() -> u32 {
    let native = {
        #[cfg(feature = "native")] { unsafe { fixture_native() } }
        #[cfg(not(feature = "native"))] { 0 }
    };
    native + GENERATED + fixture_macro::generated!() + ADJUST
}
pub async fn calculate_async() -> u32 { calculate() }
#[test]
fn expected() { assert!(calculate() >= 9); }
""",
    "cli/Cargo.toml": """[package]
name = "fixture_cli"
version.workspace = true
edition.workspace = true
rust-version.workspace = true
[features]
default = ["native"]
native = ["fixture_core/native"]
[dependencies]
fixture_core = { path = "../core", default-features = false }
""",
    "cli/src/main.rs": """fn main() { println!("{}", fixture_core::calculate()); }
#[test]
fn cli_works() { assert!(fixture_core::calculate() >= 9); }
""",
}


def tree_bytes(path):
    return sum(p.stat().st_size for p in path.rglob("*") if p.is_file())


def run(args, cwd, output, name, env, expect_success=True, target=None):
    stdout = output / (name + ".stdout")
    stderr = output / (name + ".stderr")
    start = time.monotonic_ns()
    with stdout.open("wb") as out, stderr.open("wb") as err:
        proc = subprocess.Popen(args, cwd=cwd, env=env, stdout=out, stderr=err)
        _, status, usage = os.wait4(proc.pid, 0)
        proc.returncode = os.waitstatus_to_exitcode(status)
    elapsed = (time.monotonic_ns() - start) / 1e6
    if (proc.returncode == 0) != expect_success:
        raise RuntimeError(f"{name}: unexpected exit {proc.returncode}; see {stderr}")
    artifacts = fresh = 0
    errors = []
    with stdout.open(encoding="utf-8", errors="replace") as stream:
        for line in stream:
            try:
                msg = json.loads(line)
            except json.JSONDecodeError:
                continue
            if not isinstance(msg, dict):
                continue
            if msg.get("reason") == "compiler-artifact":
                artifacts += 1
                fresh += bool(msg.get("fresh"))
            if msg.get("reason") == "compiler-message":
                m = msg["message"]
                if m["level"] == "error":
                    errors.append({
                        "code": (m.get("code") or {}).get("code"),
                        "spans": [
                            {k: span[k] for k in ("file_name", "line_start", "column_start")}
                            for span in m["spans"] if span["is_primary"]
                        ],
                    })
    result = {
        "name": name, "exit_code": proc.returncode, "wall_ms": round(elapsed, 2),
        "cpu_ms": round((usage.ru_utime + usage.ru_stime) * 1000, 2),
        "max_rss_kib": usage.ru_maxrss, "stdout_bytes": stdout.stat().st_size,
        "stderr_bytes": stderr.stat().st_size,
        "artifacts": artifacts, "fresh": fresh, "errors": errors,
    }
    if target:
        result["target_bytes"] = tree_bytes(target)
    return result


def worktree_cache(cargo, env, output, repetitions, toolchain):
    """Test native target reuse and artifact identity in disposable Git worktrees.

    This is an offline local fixture, not a proposal to share arbitrary project
    artifacts. In particular, a common target/debug executable is not owned by
    the caller's worktree merely because a previous Cargo command succeeded.
    """
    measurements = []
    with tempfile.TemporaryDirectory(prefix="rust-worktree-fixture-", dir=Path.cwd()) as tmp:
        root = Path(tmp)
        a, b = root / "a", root / "b"
        a.mkdir()
        for name, source in FILES.items():
            path = a / name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(source, encoding="utf-8")
        if toolchain:
            (a / "rust-toolchain.toml").write_text(
                "[toolchain]\nchannel = " + json.dumps(toolchain) + "\n",
                encoding="utf-8")
        subprocess.run([cargo, "generate-lockfile", "--offline"], cwd=a, env=env,
                       check=True, capture_output=True)

        def git(cwd, *args):
            subprocess.run(["git", "-c", "core.hooksPath=/dev/null",
                            "-c", "commit.gpgsign=false", *args],
                           cwd=cwd, env=env, check=True, capture_output=True)

        git(a, "init", "-q")
        git(a, "add", "--", ".")
        git(a, "-c", "user.name=Rust fixture", "-c",
            "user.email=fixture@example.invalid", "commit", "-qm", "fixture")
        git(a, "worktree", "add", "--detach", str(b), "HEAD")

        def build(name, cwd, target):
            result = run([cargo, "build", "--workspace", "--locked", "--offline",
                          "--message-format=json", "--target-dir", str(target)],
                         cwd, output, name, env, target=target)
            return result

        def executable_value(target):
            return subprocess.check_output([str(target / "debug/fixture_cli")],
                                           env=env, text=True).strip()

        for i in range(repetitions):
            common = root / f"shared-{i}"
            a_target = root / f"separate-a-{i}"
            b_target = root / f"separate-b-{i}"
            native = b / "core/native.c"
            original = FILES["core/native.c"]
            native.write_text(original, encoding="utf-8")
            # Alternate ordering to reduce a systematic warm OS cache bias.
            for mode in (("shared", "separate") if i % 2 == 0
                         else ("separate", "shared")):
                first, second = (common, common) if mode == "shared" else (a_target, b_target)
                ra = build(f"{mode}-a-cold-{i}", a, first)
                assert executable_value(first) == "16"
                rb = build(f"{mode}-b-identical-{i}", b, second)
                assert executable_value(second) == "16"
                # Same commit with a changed native dependency in another
                # worktree. Verify actual executable output, not just exit 0.
                native.write_text(original.replace("return 7", "return 9"), encoding="utf-8")
                rc = build(f"{mode}-b-dependency-edit-{i}", b, second)
                assert executable_value(second) == "18"
                a_before_rebuild = executable_value(first)
                assert a_before_rebuild == ("18" if mode == "shared" else "16")
                rd = build(f"{mode}-a-revisit-{i}", a, first)
                a_after_rebuild = executable_value(first)
                # Do not conceal a native shared-target false freshness
                # observation by forcing a clean/rebuild. It is a negative
                # performance-policy result, not a failure of this experiment.
                if mode == "separate":
                    assert a_after_rebuild == "16", "isolated worktree returned stale executable"
                native.write_text(original, encoding="utf-8")
                measurements.append({"mode": mode, "repeat": i, "a_cold": ra,
                                     "b_identical": rb, "b_dependency_edit": rc,
                                     "a_revisit": rd,
                                     "a_artifact_before_rebuild": a_before_rebuild,
                                     "a_artifact_after_rebuild": a_after_rebuild,
                                     "a_expected_artifact": "16",
                                     "a_revisit_correct": a_after_rebuild == "16",
                                     "distinct_artifact_identity": first != second,
                                     "target_bytes": (tree_bytes(first) +
                                         (tree_bytes(second) if first != second else 0))})
            # Actual overlapping worktree builds with different native
            # dependency content. Only distinct target trees can own both
            # outputs independently; verify both before removing fixtures.
            native.write_text(original.replace("return 7", "return 9"), encoding="utf-8")
            parallel_a, parallel_b = root / f"parallel-a-{i}", root / f"parallel-b-{i}"
            started = time.monotonic_ns()
            with ThreadPoolExecutor(max_workers=2) as pool:
                pa = pool.submit(build, f"parallel-a-{i}", a, parallel_a)
                pb = pool.submit(build, f"parallel-b-{i}", b, parallel_b)
                a_result, b_result = pa.result(), pb.result()
            elapsed = (time.monotonic_ns() - started) / 1e6
            assert executable_value(parallel_a) == "16" and executable_value(parallel_b) == "18"
            measurements.append({"mode": "parallel_separate", "repeat": i,
                                 "a": a_result, "b": b_result,
                                 "elapsed_ms": round(elapsed, 2),
                                 "distinct_artifact_identity": True,
                                 "outputs": ["16", "18"]})
            for target in (common, a_target, b_target, parallel_a, parallel_b):
                shutil.rmtree(target)
        versions = {
            "cargo": subprocess.check_output([cargo, "-V"], cwd=a, env=env, text=True).strip(),
            "rustc": subprocess.check_output(["rustc", "-vV"], cwd=a, env=env, text=True).strip(),
            "cpu_count": os.cpu_count(), "platform": platform.platform(),
            "toolchain_request": toolchain,
        }
        shutil.copyfile(a / "Cargo.lock", output / "Cargo.lock")
    shared = [m for m in measurements if m["mode"] == "shared"]
    return {"workload": "two native Git worktrees with identical and changed native dependency",
            "versions": versions, "measurements": measurements,
            "shared_target_observation": {
                "distinct_output_identity": False,
                "wrong_revisit_results": sum(not m["a_revisit_correct"] for m in shared),
                "repetitions": len(shared),
                "eligible_for_default_cross_worktree_sharing": False,
                "reason": "shared executable paths do not preserve independent worktree artifacts",
            }}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--output-parent", type=Path, required=True)
    parser.add_argument("--toolchain", help="Rustup toolchain name; no implicit installation")
    parser.add_argument("--repetitions", type=int, default=3)
    parser.add_argument("--worktree-cache-only", action="store_true",
                        help="measure native target reuse, dependency invalidation and parallel worktrees")
    args = parser.parse_args()
    if args.repetitions < 1:
        parser.error("repetitions must be positive")
    cargo = shutil.which("cargo")
    if not cargo:
        parser.error("cargo is not on PATH; select its actual native installation first")
    env = os.environ.copy()
    env["RUSTUP_AUTO_INSTALL"] = "0"
    # Isolate measured build output. Leave ordinary worker registry/toolchains
    # and any existing project cache untouched. The fixture has no network deps.
    env.pop("CARGO_TARGET_DIR", None)
    output = Path(tempfile.mkdtemp(prefix="rust-native-evidence-", dir=args.output_parent.resolve()))
    print(f"Rust native evidence: {output}", file=sys.stderr, flush=True)
    if args.worktree_cache_only:
        summary = worktree_cache(cargo, env, output, args.repetitions, args.toolchain)
        (output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
        print(json.dumps({"output": str(output), **summary}, indent=2))
        return
    measurements = []
    with tempfile.TemporaryDirectory(prefix="rust-native-fixture-", dir=Path.cwd()) as tmp:
        root = Path(tmp)
        for path, content in FILES.items():
            p = root / path
            p.parent.mkdir(parents=True, exist_ok=True)
            p.write_text(content, encoding="utf-8")
        if args.toolchain:
            (root / "rust-toolchain.toml").write_text(
                "[toolchain]\nchannel = " + json.dumps(args.toolchain) + "\n",
                encoding="utf-8",
            )
        def cargo_run(name, command, target=None, success=True, json_messages=False):
            argv = [cargo, *command, "--offline"]
            if target:
                argv += ["--target-dir", str(target)]
            if json_messages:
                argv += ["--message-format=json"]
            result = run(argv, root, output, name, env, success, target)
            measurements.append(result)
            return result
        versions = {
            "cargo": subprocess.check_output([cargo, "-V"], cwd=root, env=env, text=True).strip(),
            "rustc": subprocess.check_output(["rustc", "-vV"], cwd=root, env=env, text=True).strip(),
            "platform": platform.platform(), "cpu_count": os.cpu_count(),
            "cargo_path": cargo, "toolchain_request": args.toolchain,
        }
        cargo_run("lockfile", ["generate-lockfile"])
        cargo_run("metadata", ["metadata", "--format-version", "1", "--locked"])
        metadata = json.loads((output / "metadata.stdout").read_text())
        assert len(metadata["workspace_members"]) == 3
        assert {p["edition"] for p in metadata["packages"]} == {"2021", "2024"}
        shutil.copyfile(root / "Cargo.lock", output / "Cargo.lock")
        for i in range(args.repetitions):
            check = root / f"target-check-{i}"
            build = root / f"target-build-{i}"
            test = root / f"target-test-{i}"
            cargo_run(f"cold-check-{i}", ["check", "--workspace", "--locked"], check, json_messages=True)
            warm = cargo_run(f"warm-check-{i}", ["check", "--workspace", "--locked"], check, json_messages=True)
            assert warm["artifacts"] > 0 and warm["fresh"] == warm["artifacts"], warm
            source = root / "core/src/lib.rs"
            source.write_text(FILES["core/src/lib.rs"].replace("ADJUST: u32 = 1", "ADJUST: u32 = 2"))
            cargo_run(f"edit-check-{i}", ["check", "--workspace", "--locked"], check, json_messages=True)
            source.write_text(FILES["core/src/lib.rs"])
            cargo_run(f"cold-build-{i}", ["build", "--workspace", "--locked"], build, json_messages=True)
            cargo_run(f"warm-build-{i}", ["build", "--workspace", "--locked"], build, json_messages=True)
            cargo_run(f"cold-test-{i}", ["test", "--workspace", "--locked"], test)
            cargo_run(f"warm-test-{i}", ["test", "--workspace", "--locked"], test)
            # Only disposable, uniquely owned artifact directories in this fixture.
            for path in (check, build, test):
                shutil.rmtree(path)
        target = root / "target-diagnostics"
        cargo_run("diagnostic-before", ["check", "--workspace", "--locked"], target, json_messages=True)
        cli = root / "cli/src/main.rs"
        cli.write_text(FILES["cli/src/main.rs"] + 'fn broken() -> u32 { "wrong" }\n')
        bad = cargo_run("type-error", ["check", "--workspace", "--locked"], target, success=False, json_messages=True)
        assert any(e["code"] == "E0308" and any(s["file_name"].endswith("cli/src/main.rs") for s in e["spans"]) for e in bad["errors"]), bad
        cli.write_text(FILES["cli/src/main.rs"])
        cargo_run("diagnostic-recovery", ["check", "--workspace", "--locked"], target, json_messages=True)
        cargo_run("alternative-features", ["check", "-p", "fixture_cli", "--no-default-features", "--locked"], target, json_messages=True)
    summary = {"workload": "local multi-crate CLI/library, Edition 2021/2024, proc-macro, generated Rust and native C build/link", "versions": versions, "measurements": measurements}
    (output / "summary.json").write_text(json.dumps(summary, indent=2) + "\n")
    print(json.dumps({"output": str(output), **summary}, indent=2))


if __name__ == "__main__":
    main()
