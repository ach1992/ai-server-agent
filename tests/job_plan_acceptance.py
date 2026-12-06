"""Native, authenticated plan qualification in the existing isolated fixture.

Invoked by integrated_data_path.py --plan-only. No installed credentials or
service restart; no generic benchmark claims.
"""
import base64
import json
import os
import shlex
from pathlib import Path
import subprocess
import time


def exercise(call, rpc, restart, workspace, state, worker, other_token, binary, config, tools):
    def require(condition, message):
        if not condition:
            raise AssertionError(message)

    def invoke(name, args, **kw):
        return call(name, args, **kw)[0]

    def status(job, **kw):
        return invoke("job_status", {"job_id": job, **kw})

    def wait_status(job, predicate, timeout=25):
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            r = status(job)
            if predicate(r):
                return r
            time.sleep(.07)
        raise AssertionError("job status did not converge: " + repr(r))

    def stage(job, name, stream="stdout", **kw):
        return invoke("job_output", {"job_id": job, "stage_id": name, "stream": stream, **kw})

    def plan(op, stages, **kw):
        return {"workspace": str(workspace), "operation_id": op, "plan": {"version": 1, "stages": stages}, **kw}

    def begin(args, **kw):
        r = invoke("start_job", args, **kw)
        require(r["ok"] and r.get("job_id"), "launch failed: " + repr(r))
        return r["job_id"]

    def rollback_ok():
        r = subprocess.run([str(binary), "-config", str(config), "validate-legacy-job-plan-storage"],
                           capture_output=True, text=True, timeout=15)
        return r.returncode == 0

    def file(name, data):
        p = workspace / name
        p.write_text(data)
        os.chown(p, worker.pw_uid, worker.pw_gid)
        return p

    start_schema = next(t["inputSchema"] for t in tools["tools"] if t["name"] == "start_job")
    require("plan" in start_schema["properties"], "live MCP schema lacks plan")
    active = subprocess.check_output(["systemctl", "list-units", "ai-job-*.service", "--state=active,activating,deactivating,reloading", "--no-legend"], text=True)
    require(not active.strip(), "independent PID1 fixture requires no unrelated active jobs")
    bad = plan("invalid-plan", [{"id": "first", "command": "touch invalid-effect"},
                                {"id": "later", "command": "true", "requires": ["missing"]}])
    r = invoke("start_job", bad)
    require(not r["ok"] and r["error_code"] == "invalid_job_plan" and not (workspace / "invalid-effect").exists(), "invalid plan dispatched")
    stages = [
        {"id": "prepare", "command": "printf '%s:%s' \"$(id -u)\" \"$PWD\"; printf x >> effects"},
        {"id": "hold", "command": "printf live; touch ready; while test ! -f release; do sleep .05; done; (sleep .2; printf late) & printf done"},
        {"id": "failure", "program": {"executable": "/bin/sh", "args": ["-c", "printf native-error >&2; exit 7"]}},
        {"id": "blocked", "command": "touch blocked-effect", "requires": ["failure"]},
        {"id": "cleanup", "command": "printf cleanup", "after": ["blocked"]},
        {"id": "binary", "program": {"executable": "/bin/cat", "stdin_base64": "AP+A"}},
    ]
    args = plan("native-plan-recover", stages)
    job = begin(args)
    r = wait_status(job, lambda r: r.get("job_plan", {}).get("counts", {}).get("running") == 1 and
                    (workspace / "ready").exists())
    require(r["status"] == "running", "live plan not running")
    require(r["job_plan"]["counts"]["succeeded"] == 1, "prior receipt lost")
    live = stage(job, "hold", limit=100)
    require(live["ok"] and live["output"] == "live" and not live["eof"], "live stage window inaccurate")
    require(not rollback_ok(), "active plan allowed incompatible rollback")
    # Independent authenticated principal: exact ID is shared by existing
    # contract, but inventory and operation claim identity remain scoped.
    rpc("initialize", {"protocolVersion": "2025-11-25", "capabilities": {},
                       "clientInfo": {"name": "secondary", "version": "1"}}, bearer_token=other_token)
    secondary = invoke("job_status", {"job_id": job, "stage_id": "prepare"}, bearer_token=other_token)
    require(secondary["ok"] and secondary["job_plan"]["stages"][0]["state"] == "succeeded", "exact-ID access contract changed")
    other_output = invoke("job_output", {"job_id": job, "stage_id": "prepare"}, bearer_token=other_token)
    require(other_output["ok"] and other_output["output"] == f"{worker.pw_uid}:{workspace}", "secondary exact output/identity")
    own = invoke("runtime_list", {"workspace": str(workspace)})
    require(own["ok"] and any(e["id"] == job for e in own.get("runtime_entries", [])), "own plan absent from inventory")
    inv = invoke("runtime_list", {"workspace": str(workspace)}, bearer_token=other_token)
    require(inv["ok"] and all(e["id"] != job for e in inv.get("runtime_entries", [])), "foreign job leaked into scoped inventory")
    # A separate ordinary native job can run while the plan is active.
    independent = begin({"workspace": str(workspace), "operation_id": "native-parallel", "command": "printf parallel"})
    wait_status(independent, lambda r: r.get("status") == "completed")
    require(invoke("job_output", {"job_id": independent})["output"] == "parallel", "ordinary job changed")
    restart()
    same = invoke("start_job", args)
    require(same["ok"] and same["job_id"] == job and same["idempotent_replay"], "restart lost plan claim")
    changed = json.loads(json.dumps(args))
    changed["plan"]["stages"][1]["command"] += "; printf changed"
    conflict = invoke("start_job", changed)
    require(not conflict["ok"] and conflict["error_code"] == "idempotency_conflict", "changed plan reused operation")
    file("release", "")
    done = wait_status(job, lambda r: r.get("status") == "completed")
    p = done["job_plan"]
    require(not p.get("stages") and p.get("next_after") == 0, "default status not compact")
    page = status(job, limit=2)["job_plan"]
    require([r["id"] for r in page["stages"]] == ["prepare", "hold"] and page["next_after"] == 2, "first receipt page")
    second = status(job, after=page["next_after"], limit=2)["job_plan"]
    require([r["id"] for r in second["stages"]] == ["failure", "blocked"], "second receipt page")
    require(done["ok"] and done["exit_code"] == 1 and p["aggregate"] == "failed", "aggregate false success")
    require(p["counts"].get("failed") == 1 and p["counts"].get("blocked") == 1 and p["counts"].get("succeeded") == 4, "wrong stage counts")
    require((workspace / "effects").read_text() == "x" and not (workspace / "blocked-effect").exists(), "duplicate or blocked effects")
    hold = stage(job, "hold")
    require(hold["ok"] and hold["output"] == "livedonelate" and hold["eof"], "late pipe misattributed")
    fail = stage(job, "failure", "stderr")
    require(fail["ok"] and fail["output"] == "native-error" and fail["job_stage"]["exit_code"] == 7, "native diagnostics lost")
    b = stage(job, "binary")
    require(base64.b64decode(b["output"]) == b"\x00\xff\x80" and b["output_encoding"] == "base64", "binary output changed")
    require(rollback_ok(), "completed plan cannot pass read-only rollback preflight")
    # Same key may belong to another authenticated principal; no accidental
    # cross-principal replay. Use safe distinct fixture intent.
    foreign = begin(plan("native-plan-recover", [{"id": "secondary", "command": "printf secondary"}]), bearer_token=other_token)
    require(foreign != job, "principal-bound replay widened")
    wait_status(foreign, lambda r: r.get("status") == "completed")

    stopped = begin(plan("native-plan-stop", [
        {"id": "hold", "command": "printf stop-prefix; touch stop-ready; sleep 300"},
        {"id": "never", "command": "touch stop-forbidden"}]))
    wait_status(stopped, lambda r: (workspace / "stop-ready").exists())
    r = invoke("job_stop", {"job_id": stopped}, bearer_token=other_token)
    require(r["ok"] and r["status"] == "stopped", "verified stop failed")
    p = wait_status(stopped, lambda r: r.get("status") == "stopped")["job_plan"]
    require(p["verified_stopped"] and p["counts"].get("stopped") == 1 and p["counts"].get("not_run") == 1, "stop fabricated stage completion")
    require(not (workspace / "stop-forbidden").exists() and rollback_ok(), "post-stop effects/rollback")
    out = stage(stopped, "hold")
    require(out["ok"] and out["output"] == "stop-prefix" and out["eof"] and out["job_stage"]["output_incomplete"], "stopped stage captured window inaccurate")
    evidence = [{"sample": "authenticated_native_plan", "job_id": job, "secondary_job_id": foreign,
                 "stopped_job_id": stopped, "restart_replay": "PASS", "late_pipe": "PASS",
                 "principal_contract": "PASS", "rollback_preflight": "PASS"}]

    # Loss of a launch acknowledgement: the client never consumes the
    # original response, then recovers by the same material operation.
    # All stages are finite even if the client cannot recover the handle.
    lost_args = plan("native-lost-response", [
        {"id": "build", "command": "printf x >> lost-response-effect; printf prefix"},
        {"id": "cleanup", "program": {"executable": "/bin/sh", "args": ["-c",
            "head -c 80000 /dev/zero | tr '\\000' x >&2; printf cleanup-native-error >&2; exit 9"]}, "after": ["build"]},
        {"id": "dependent", "command": "touch lost-response-forbidden", "requires": ["cleanup"]},
        {"id": "diagnostic", "command": "printf after-cleanup", "after": ["dependent"]},
    ])
    rpc("tools/call", {"name": "start_job", "arguments": lost_args}, discard_response=True)
    recovered = invoke("start_job", lost_args)
    require(recovered["ok"] and recovered["idempotent_replay"] and recovered["job_id"].startswith("0"), "lost launch acknowledgement was not recovered")
    lost_job = recovered["job_id"]
    terminal = wait_status(lost_job, lambda r: r.get("status") == "completed")
    require(terminal["ok"] and terminal["exit_code"] == 1 and terminal["job_plan"]["first_failure_id"] == "cleanup", "cleanup failure falsely passed")
    require((workspace / "lost-response-effect").read_text() == "x" and not (workspace / "lost-response-forbidden").exists(), "lost response duplicated or dispatched forbidden effect")

    # Consume only MCP text content, not structuredContent or its cursor.
    def text_call(name, args):
        result, _ = rpc("tools/call", {"name": name, "arguments": args})
        content = result.get("content", [])
        require(len(content) == 1 and content[0].get("type") == "text", "missing text-only delivery")
        return json.loads(content[0]["text"])
    summary = text_call("job_status", {"job_id": lost_job, "stage_id": "cleanup"})
    receipt = summary["job_plan"]["stages"][0]
    require(receipt["id"] == "cleanup" and receipt["state"] == "failed" and receipt["exit_code"] == 9, "text-only stage receipt lost native exit")
    offset, reads, collected = 0, 0, bytearray()
    while True:
        window = text_call("job_output", {"job_id": lost_job, "stage_id": "cleanup", "stream": "stderr", "offset": offset, "limit": 65536})
        require(window["ok"] and window["job_id"] == lost_job and window["job_stage"]["id"] == "cleanup" and window["job_stage"]["exit_code"] == 9, "text-only diagnostic identity lost")
        chunk = base64.b64decode(window["output"]) if window["output_encoding"] == "base64" else window["output"].encode()
        require(window["next_offset"] == offset + len(chunk) and len(chunk) > 0, "text-only consumed cursor inaccurate")
        collected.extend(chunk)
        offset = window["next_offset"]
        reads += 1
        require(reads <= 100, "text-only pagination did not converge")
        if window["eof"]:
            break
    require(collected == b"x"*80000 + b"cleanup-native-error" and reads > 1, "text-only diagnostics lost bytes")
    evidence.append({"sample": "lost_acknowledgement_and_text_only_plan", "job_id": lost_job,
                     "same_operation_recovered": "PASS", "cleanup_failure": "PASS",
                     "text_only_native_exit": "PASS", "text_only_output_bytes": len(collected), "text_only_reads": reads})

    # Same native Python checks and fixture, comparable strategies. A native
    # recipe emits its own boundaries and native status; not intentionally
    # weakened to favor the plan. Each strategy observes a deliberate test
    # failure, reads its diagnostic and checks the same dependency decision.
    file("fixture_module.py", "def add(a, b):\n    return a + b\n")
    file("test_fixture_module.py", "import unittest\nfrom fixture_module import add\nclass Checks(unittest.TestCase):\n    def test_pass(self):\n        self.assertEqual(add(1, 2), 3)\n    def test_defect(self):\n        self.assertEqual(add(1, 2), 4)\n")
    file("measure_stage.py", """import json, pathlib, resource, subprocess, sys, time
path, cmd = sys.argv[1:]
start = time.monotonic_ns()
proc = subprocess.run(["/bin/bash", "--noprofile", "--norc", "-c", cmd])
wall = (time.monotonic_ns() - start) / 1e6
ru = resource.getrusage(resource.RUSAGE_CHILDREN)
stats = {"wall_ms": wall, "cpu_ms": (ru.ru_utime + ru.ru_stime)*1000, "max_child_rss_kib": ru.ru_maxrss}
try:
    cg = next(x.split(":", 2)[2] for x in pathlib.Path("/proc/self/cgroup").read_text().splitlines() if x.startswith("0::"))
    root = pathlib.Path("/sys/fs/cgroup") / cg.lstrip("/")
    stats["cgroup_cpu_usec"] = int(dict(x.split() for x in (root / "cpu.stat").read_text().splitlines())["usage_usec"])
    stats["cgroup_memory_peak_bytes"] = int((root / "memory.peak").read_text())
except (OSError, ValueError, KeyError, StopIteration):
    pass
pathlib.Path(path).write_text(json.dumps(stats))
raise SystemExit(proc.returncode)
""")
    commands = [
        ("compile", "python3 -m py_compile fixture_module.py"),
        ("test", "python3 -m unittest -v test_fixture_module"),
        ("diagnostic", "python3 -c 'print(\"fixture-source-ready\")'"),
    ]
    def sample(strategy, iteration):
        calls, wire, text_bytes, ids = 0, 0, 0, []
        submitted = []
        measured_commands = [(name, shlex.join(["python3", "measure_stage.py", f"measure-{strategy}-{iteration}-{name}.json", cmd])) for name, cmd in commands]
        def measured(name, args):
            nonlocal calls, wire, text_bytes
            r, wb, tb = call(name, args)
            calls += 1; wire += wb; text_bytes += tb
            return r
        def launched(body):
            r = measured("start_job", body)
            require(r["ok"] and r.get("job_id"), "benchmark launch failed")
            ids.append(r["job_id"])
            submitted.append((body, r["job_id"]))
            return r["job_id"]
        def terminal(job_id):
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline:
                r = measured("job_status", {"job_id": job_id})
                if r.get("status") == "completed":
                    require(r["ok"], "benchmark terminal evidence unavailable")
                    return r
                time.sleep(.07)
            raise AssertionError("benchmark job did not finish")
        def raw(job_id, **kw):
            return measured("job_output", {"job_id": job_id, "limit": 32768, **kw})
        began = time.monotonic()
        base = {"workspace": str(workspace), "operation_id": f"bench-{strategy}-{iteration}"}
        if strategy == "plan":
            r = launched(plan(base["operation_id"], [
                {"id": name, "command": cmd, **({"requires": ["compile"]} if name == "test" else {})}
                for name, cmd in measured_commands]))
            terminal_r = terminal(r)
            require(terminal_r["exit_code"] == 1 and terminal_r["job_plan"]["first_failure_id"] == "test", "plan comparison lost failure")
            diagnostic = raw(r, stage_id="test")
            time_to_diagnostic = (time.monotonic() - began) * 1000
        elif strategy == "recipe":
            # Native recipe records status for each step and conditionally
            # executes the test. Its output is a sufficient alternative here.
            compile_cmd, test_cmd, diagnostic_cmd = [cmd for _, cmd in measured_commands]
            recipe = compile_cmd + "; a=$?; printf '\ncompile=%s\n' \"$a\"; if test \"$a\" = 0; then " + test_cmd + "; b=$?; else b=1; fi; printf '\ntest=%s\n' \"$b\"; " + diagnostic_cmd + "; c=$?; printf '\ndiagnostic=%s\n' \"$c\"; test \"$a$b$c\" = 000"
            r = launched({**base, "command": recipe})
            require(terminal(r)["exit_code"] == 1, "recipe comparison lost failure")
            diagnostic = raw(r)
            time_to_diagnostic = (time.monotonic() - began) * 1000
            require("compile=0" in diagnostic["output"] and "test=1" in diagnostic["output"] and "diagnostic=0" in diagnostic["output"], "recipe status report missing")
        else:
            diagnostic = None
            for name, cmd in measured_commands:
                r = launched({**base, "operation_id": base["operation_id"] + "-" + name, "command": cmd})
                t = terminal(r)
                require(t["exit_code"] == (1 if name == "test" else 0), "separate job lost status")
                if name == "test":
                    diagnostic = raw(r)
                    time_to_diagnostic = (time.monotonic() - began) * 1000
        wall = round((time.monotonic() - began) * 1000, 2)
        require(diagnostic["ok"] and "AssertionError: 3 != 4" in diagnostic["output"], "comparison diagnostic fidelity")
        disk, logical = 0, 0
        for job_id in ids:
            for f in (state / "jobs").glob(job_id + ".*"):
                disk += f.stat().st_blocks * 512
                logical += f.stat().st_size
        metrics = [json.loads((workspace / f"measure-{strategy}-{iteration}-{name}.json").read_text()) for name, _ in commands]
        cgroups = metrics if strategy == "separate" else metrics[-1:]
        # Recover the equivalent completed work using original material
        # operation requests rather than remembered handles. Count the
        # recovery calls/bytes separately from the initial workflow.
        recovery_calls, recovery_wire = 0, 0
        recovery_started = time.monotonic()
        replayed = []
        for body, expected_id in submitted:
            replay, wb, _ = call("start_job", body)
            recovery_calls += 1
            recovery_wire += wb
            require(replay["ok"] and replay["job_id"] == expected_id and replay["idempotent_replay"], "comparison recovery lost original identity")
            replayed.append(replay)
        if strategy == "separate":
            require([r["exit_code"] for r in replayed] == [0, 1, 0], "separate recovery lost native status")
            recovered_args = {"job_id": replayed[1]["job_id"], "limit": 32768}
        else:
            require(replayed[0]["exit_code"] == 1, "bundled recovery lost native status")
            recovered_args = {"job_id": replayed[0]["job_id"], "limit": 32768}
            if strategy == "plan":
                require(replayed[0]["job_plan"]["first_failure_id"] == "test", "plan recovery lost failed stage")
                recovered_args["stage_id"] = "test"
        recovered_diagnostic, wb, _ = call("job_output", recovered_args)
        recovery_calls += 1
        recovery_wire += wb
        require(recovered_diagnostic["ok"] and recovered_diagnostic["output"] == diagnostic["output"], "comparison recovery changed diagnostics")
        recovery_wall = round((time.monotonic() - recovery_started) * 1000, 2)
        return {"strategy": strategy, "iteration": iteration, "tool_calls": calls, "wall_ms": wall,
                "wire_bytes": wire, "text_bytes": text_bytes, "diagnostic_bytes": diagnostic["bytes_returned"],
                "allocated_artifact_bytes": disk, "logical_artifact_bytes": logical,
                "time_to_diagnostic_ms": round(time_to_diagnostic, 2),
                "recovery_tool_calls": recovery_calls, "recovery_wire_bytes": recovery_wire,
                "recovery_wall_ms": recovery_wall,
                "native_critical_path_ms": round(sum(m["wall_ms"] for m in metrics), 2),
                "native_child_cpu_ms": round(sum(m["cpu_ms"] for m in metrics), 2),
                "max_native_child_rss_kib": max(m["max_child_rss_kib"] for m in metrics),
                "cgroup_cpu_usec_at_last_stage": sum(m["cgroup_cpu_usec"] for m in cgroups) if all("cgroup_cpu_usec" in m for m in cgroups) else None,
                "cgroup_memory_peak_bytes": max(m["cgroup_memory_peak_bytes"] for m in cgroups) if all("cgroup_memory_peak_bytes" in m for m in cgroups) else None}
    for i, order in enumerate((("recipe", "separate", "plan"), ("plan", "recipe", "separate"), ("separate", "plan", "recipe"))):
        for strategy in order:
            evidence.append({"sample": "native_python_comparison", **sample(strategy, i + 1)})
    # Unexpected termination of this exact fixture unit, not a shared service.
    interrupted_args = plan("native-plan-interruption", [
        {"id": "first", "command": "printf x >> interrupted-effects"},
        {"id": "hold", "command": "printf partial; touch interrupt-ready; sleep 300"},
        {"id": "never", "command": "touch interrupt-forbidden"}])
    interrupted = begin(interrupted_args)
    wait_status(interrupted, lambda r: (workspace / "interrupt-ready").exists())
    subprocess.run(["systemctl", "kill", "--kill-who=all", "--signal=SIGKILL", f"ai-job-{interrupted}.service"], check=True)
    lost = wait_status(interrupted, lambda r: r.get("status") == "unknown")
    require(not lost["ok"] and lost["job_plan"]["first_unknown_id"] == "hold", "interruption certified completion")
    receipt = status(interrupted, stage_id="first")["job_plan"]["stages"][0]
    require(receipt["state"] == "succeeded", "lost prior receipt on interruption")
    replay = invoke("start_job", interrupted_args)
    require(replay["job_id"] == interrupted and not replay["ok"], "interrupted plan replayed or claimed success")
    require((workspace / "interrupted-effects").read_text() == "x" and not (workspace / "interrupt-forbidden").exists(), "interrupted effects duplicated")
    require(not rollback_ok(), "unreconciled interrupted plan permitted rollback")
    reconciled = invoke("job_stop", {"job_id": interrupted})
    require(reconciled["ok"] and reconciled["status"] == "stopped", "collected unit cannot reconcile stop")
    recovered = status(interrupted)["job_plan"]
    require(recovered["verified_stopped"] and recovered["counts"]["succeeded"] == 1 and recovered["counts"]["stopped"] == 1 and recovered["counts"]["not_run"] == 1, "collected-unit stop lost prior evidence")
    require(rollback_ok(), "verified inactive plan cannot pass rollback preflight")
    evidence.append({"sample": "interrupted_native_plan", "collected_unit_stop_reconciliation": "PASS", "prior_receipt": "PASS", "same_operation_no_replay": "PASS", "unknown_rollback_preflight": "PASS"})
    # Exercise the real filesystem admission path without filling any disk.
    # Only the disposable fixture configuration changes. The requested
    # capture capacity exceeds observed free space before allocation.
    capacity = os.statvfs(state)
    free = capacity.f_bavail * capacity.f_frsize
    cfg = json.loads(config.read_text())
    cfg.setdefault("runtime", {})["job_capture_mib"] = free // (1 << 20) + 1024
    config.write_text(json.dumps(cfg))
    restart()
    claim_dir = state / "jobs" / "claims"
    before = set(claim_dir.glob("*.json"))
    pressure = invoke("start_job", plan("native-pressure", [
        {"id": "must-not-run", "command": "touch pressure-forbidden"}]))
    require(not pressure["ok"] and pressure["error_code"] == "resource_limit" and pressure["status"] == "disk_pressure", "plan storage pressure not rejected at admission")
    require(not (workspace / "pressure-forbidden").exists() and set(claim_dir.glob("*.json")) == before, "pressure rejection allocated a claim or effect")
    evidence.append({"sample": "native_plan_storage_pressure", "observed_free_bytes": free,
                     "requested_capture_mib_per_stream": cfg["runtime"]["job_capture_mib"],
                     "resource_limit": "PASS", "no_claim_or_effect": "PASS"})
    return evidence
