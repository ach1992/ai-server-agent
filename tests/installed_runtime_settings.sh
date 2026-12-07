#!/usr/bin/env bash
# Real installed runtime acceptance. ONLY on disposable, isolated GitHub Actions.
set -Eeuo pipefail
fail(){ printf 'INSTALLED RUNTIME ACCEPTANCE FAIL: %s\n' "$*" >&2; exit 1; }
[ "$(id -u)" -ne 0 ] || fail 'Run as CI user, not root'
[ "$GITHUB_ACTIONS" = true ] && [ "$ASA_DISPOSABLE_RUNTIME_ACCEPTANCE" = 1 ] || fail 'Disposable CI opt-in required'
for x in curl jq sudo sha256sum systemctl go python3; do command -v "$x" >/dev/null || fail "Missing $x"; done
sudo cmp -s /tmp/ai-server-agent /usr/local/bin/ai-server-agent || fail 'Not an installed exact candidate'
sudo systemctl is-active --quiet ai-server-agent.service || fail 'Agent inactive'
sudo systemctl is-active --quiet ai-server-agent-executor.service || fail 'Executor inactive'
IFS= read -r bearer
[[ "$bearer" =~ ^[0-9a-f]{64}$ ]] || fail 'Invalid private CI bearer'
scratch="$(mktemp -d)"
chmod 0700 "$scratch"
fixture="$(sudo mktemp -d /srv/ai-workspace/ci-runtime-acceptance.XXXXXXXX)"
case "$fixture" in /srv/ai-workspace/ci-runtime-acceptance.[A-Za-z0-9]*) ;; *) fail 'Unsafe fixture';; esac
sudo chown aiworker:aiworker "$fixture"
sudo chmod 0700 "$fixture"
job_ids=()
local_session=""
transfer_ids=()
mcp_request(){
  local payload="$1" output="$2" code
  code="$(printf 'header = "Authorization: Bearer %s"\n' "$bearer" |
    curl -fsS --max-time 28 --config - -H 'Content-Type: application/json' \
      -H 'Accept: application/json, text/event-stream' -H 'MCP-Protocol-Version: 2025-11-25' \
      --data-binary "$payload" -o "$output" -w '%{http_code}' http://127.0.0.1:3210/mcp)" ||
    fail 'Authenticated MCP transport failed'
  [ "$code" = 200 ] || fail "Authenticated MCP HTTP $code"
  [ "$(stat -c '%s' "$output")" -le 1048576 ] || fail 'Unbounded MCP response'
  jq -e '.jsonrpc=="2.0" and (.error==null)' "$output" >/dev/null || fail 'MCP protocol error'
}
mcp_call(){
  local request
  request="$(jq -cn --arg name "$1" --argjson arguments "$2" \
    '{jsonrpc:"2.0",id:2,method:"tools/call",params:{name:$name,arguments:$arguments}}')"
  mcp_request "$request" "$scratch/response"
}
check_ok(){
  jq -e '.result.isError!=true and .result.structuredContent.ok==true' "$scratch/response" >/dev/null ||
    fail "MCP call failed: $1"
}
check_limit(){
  jq -e '.result.isError==true and .result.structuredContent.error_code=="resource_limit"' \
    "$scratch/response" >/dev/null || fail "Missing resource_limit denial: $1"
}
cleanup(){
  sudo touch "$fixture/go" "$fixture/go-admission" "$fixture/go-structured" "$fixture/go-rollback" 2>/dev/null || true
  for job_id in "${job_ids[@]}"; do
    if [[ "$job_id" =~ ^[0-9]+$ ]]; then
      body="$(jq -cn --arg job_id "$job_id" '{job_id:$job_id}')"
      mcp_call job_stop "$body" >/dev/null 2>&1 || true
    fi
  done
  for entry in "${transfer_ids[@]}"; do
    id="${entry%%:*}"
    path="${entry#*:}"
    if [[ "$id" =~ ^[A-Za-z0-9_-]+$ ]] && [[ "$path" =~ ^[a-z0-9_.-]+$ ]]; then
      body="$(jq -cn --arg workspace "$fixture" --arg path "$path" --arg transfer_id "$id" \
        '{workspace:$workspace,path:$path,operation:"abort",transfer_id:$transfer_id}')"
      mcp_call workspace_transfer "$body" >/dev/null 2>&1 || true
    fi
  done
  if [[ -n "$local_session" ]]; then
    mcp_call local_mcp "$(jq -cn --arg w "$fixture" --arg s "$local_session" '{workspace:$w,session_id:$s,operation:"close"}')" >/dev/null 2>&1 || true
  fi
  unset bearer
  rm -rf -- "$scratch"
  sudo rm -rf -- "$fixture"
}
trap cleanup EXIT
# The fixture owns the planned service restarts. Keep the actual effective
# systemd start limits; reserve one extra start for rollback. Only wait when
# the stricter of the two services' budgets is consumed.
restart_window_ms=0
restart_burst=0
restart_used=0
restart_last_ms=0
restart_pacing=false
monotonic_ms(){ awk '{printf "%.0f\n", $1*1000}' /proc/uptime; }
read_restart_policy(){
  local svc path type interval burst
  for svc in ai-server-agent.service ai-server-agent-executor.service; do
    path="$(busctl --system call org.freedesktop.systemd1 /org/freedesktop/systemd1 org.freedesktop.systemd1.Manager GetUnit s "$svc" | cut -d'"' -f2)" || return 1
    [[ "$path" = /org/freedesktop/systemd1/unit/* ]] || return 1
    read -r type interval < <(busctl --system get-property org.freedesktop.systemd1 "$path" org.freedesktop.systemd1.Unit StartLimitIntervalUSec) || return 1
    [[ "$type" = t && "$interval" =~ ^[0-9]+$ ]] || return 1
    [[ ${#interval} -lt 16 ]] || return 1
    read -r type burst < <(busctl --system get-property org.freedesktop.systemd1 "$path" org.freedesktop.systemd1.Unit StartLimitBurst) || return 1
    [[ "$type" = u && "$burst" =~ ^[0-9]+$ ]] || return 1
    if (( interval == 0 || burst == 0 )); then continue; fi
    if (( burst < 2 )); then return 1; fi
    # Round up and include the previous one-second safety margin.
    interval=$(( (interval+999)/1000 + 1000 ))
    if (( interval > restart_window_ms )); then restart_window_ms=$interval; fi
    if (( restart_burst == 0 || burst < restart_burst )); then restart_burst=$burst; fi
  done
  restart_pacing=true
  restart_last_ms="$(monotonic_ms)"
  # Do not assume the preceding installation/profile tests used no starts.
  restart_used=$restart_burst
  printf 'RESTART_PACING window_ms=%s burst=%s\n' "$restart_window_ms" "$restart_burst"
}
if ! read_restart_policy; then
  echo 'RESTART_PACING policy unavailable; retaining previous 11-second pacing'
fi
pace_restart(){
  if [ "$restart_pacing" != true ]; then sleep 11; return; fi
  if (( restart_burst == 0 )); then return; fi
  if (( restart_used + 2 > restart_burst )); then
    local now remaining
    now="$(monotonic_ms)"
    remaining=$(( restart_window_ms - (now - restart_last_ms) ))
    if (( remaining > 0 )); then
      printf 'RESTART_PACING wait_ms=%s used=%s\n' "$remaining" "$restart_used"
      sleep "$(awk -v ms="$remaining" 'BEGIN {printf "%.3f", ms/1000}')"
    fi
    restart_used=0
  fi
}
record_restart(){
  restart_used=$((restart_used+1))
  restart_last_ms="$(monotonic_ms)"
}
set_runtime(){
  pace_restart
  sudo ai-server-agent-manage runtime-set "$1" "$2" >"$scratch/manage" 2>&1 ||
    fail "runtime-set failed: $1"
  sudo jq -e --arg key "$1" --argjson n "$2" '.runtime[$key]==$n' \
    /etc/ai-server-agent/config.json >/dev/null || fail "Setting not persisted: $1"
  sudo systemctl is-active --quiet ai-server-agent.service || fail 'Agent unhealthy after set'
  sudo systemctl is-active --quiet ai-server-agent-executor.service || fail 'Executor unhealthy after set'
  record_restart
}
reset_runtime(){
  pace_restart
  sudo ai-server-agent-manage runtime-reset "$1" >"$scratch/manage" 2>&1 ||
    fail "runtime-reset failed: $1"
  sudo jq -e --arg key "$1" '.runtime[$key]==null' /etc/ai-server-agent/config.json >/dev/null ||
    fail "Reset not persisted: $1"
  sudo systemctl is-active --quiet ai-server-agent.service || fail 'Agent unhealthy after reset'
  sudo systemctl is-active --quiet ai-server-agent-executor.service || fail 'Executor unhealthy after reset'
  record_restart
}
capacity(){
  mcp_call runtime_list '{}'
  check_ok runtime_list
  jq -e --argjson limit "$1" --argjson tasks "$2" --argjson services "$3"     --argjson service_limit "${4:-2}" '
    .result.structuredContent.runtime_capacity |
    .state_reliable==true and .task_limit==$limit and .service_limit==$service_limit and
    .tasks_active==$tasks and .services_active==$services and .unclassified_active==0
  ' "$scratch/response" >/dev/null ||
    fail "Capacity wrong: task-limit=$1 active=$2 services=$3 service-limit=${4:-2}"
}
start_job(){
  local request
  request="$(jq -cn --arg workspace "$fixture" --arg kind "$1" \
    --arg job_label "ci118_$1" --arg operation_id "ci118-$1-$2-stable" \
    '{workspace:$workspace,kind:$kind,command:"sleep 180","label":$job_label,operation_id:$operation_id}')"
  mcp_call start_job "$request"
}
begin_transfer(){
  local request
  request="$(jq -cn --arg workspace "$fixture" --arg path "$2" --arg key "$1" \
    --argjson size "$3" '{workspace:$workspace,path:$path,operation:"begin",transfer_key:$key,expected_size:$size,sha256:("0"*64),must_not_exist:true}')"
  mcp_call workspace_transfer "$request"
}
abort_transfer(){
  local request
  request="$(jq -cn --arg workspace "$fixture" --arg path "$2" --arg transfer_id "$1" \
    '{workspace:$workspace,path:$path,operation:"abort",transfer_id:$transfer_id}')"
  mcp_call workspace_transfer "$request"
  check_ok 'transfer abort'
}

instance_before="$(sudo jq -er '.instance_id' /etc/ai-server-agent/config.json)"
credential_before="$(sudo sha256sum /etc/ai-server-agent/mcp-credentials.json | awk '{print $1}')"
sudo ai-server-agent-manage runtime-show >"$scratch/defaults"
grep -Fq 'command_timeout_seconds=300 seconds' "$scratch/defaults" || fail 'Default timeout not visible'
grep -Fq 'persistent_task_slots=6 tasks' "$scratch/defaults" || fail 'Default task capacity not visible'
grep -Fq 'persistent_service_slots=3 services' "$scratch/defaults" || fail 'Default service capacity not visible'
mcp_request '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"ci-runtime-acceptance","version":"1"}}}' "$scratch/initialize"
jq -e '.result.serverInfo.name=="ai-server-agent"' "$scratch/initialize" >/dev/null || fail 'Initialize failed'
capacity 6 0 0 3

# Test the installed public MCP -> Executor -> program boundary.
for root in false true; do
  uid="$(id -u aiworker)"
  if [[ "$root" == true ]]; then uid=0; fi
  mcp_call run_program "$(jq -cn --argjson root "$root" '{root:$root,program:{executable:"id",args:["-u"]}}')"
  check_ok 'Structured identity'
  jq -e --arg uid "$uid" '.result.structuredContent | .process_started==true and (.output|rtrimstr("\n"))==$uid' "$scratch/response" >/dev/null || fail 'Structured identity mismatch'
  mcp_call start_job "$(jq -cn --argjson root "$root" '{root:$root,program:{executable:"id",args:["-u"]},operation_id:("ci279-identity-"+($root|tostring))}')"
  check_ok 'Structured job start'
  identity_job="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
  [[ "$identity_job" =~ ^[0-9]+$ ]] || fail 'Invalid structured identity job'
  job_ids+=("$identity_job")
  for attempt in $(seq 1 50); do
    mcp_call job_status "$(jq -cn --arg id "$identity_job" '{job_id:$id}')"
    check_ok 'Structured job status'
    if jq -e '.result.structuredContent.status=="completed"' "$scratch/response" >/dev/null; then break; fi
    sleep 0.1
  done
  jq -e '.result.structuredContent | .status=="completed" and .process_started==true and .exit_code==0' "$scratch/response" >/dev/null || fail 'Structured job completion not proven'
  mcp_call job_output "$(jq -cn --arg id "$identity_job" '{job_id:$id,stream:"stdout"}')"
  check_ok 'Structured job stdout'
  jq -e --arg uid "$uid" '.result.structuredContent.output|rtrimstr("\n")==$uid' "$scratch/response" >/dev/null || fail 'Structured job identity mismatch'
  mcp_call job_output "$(jq -cn --arg id "$identity_job" '{job_id:$id,stream:"stderr"}')"
  check_ok 'Structured job stderr'
  jq -e '.result.structuredContent | .job_stream=="stderr" and .output==""' "$scratch/response" >/dev/null || fail 'Structured job stderr contract'
done
job_ids=()
# Preserve the integer across the client JSON boundary (do not parse it with jq).
mcp_request '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"run_program","arguments":{"program":{"executable":"cat","stdin_json":{"id":9007199254740993,"items":[null,true]}},"parse_json":true}}}' "$scratch/response"
check_ok 'Structured JSON'
python3 - "$scratch/response" <<'PYJSON'
import json,sys
r=json.load(open(sys.argv[1]))["result"]["structuredContent"]
assert r["json_status"]=="valid" and r["json_output"]=={"id":9007199254740993,"items":[None,True]}
assert json.loads(r["output"])==r["json_output"]
PYJSON
mcp_call run_program '{"program":{"executable":"printf","args":["%s","literal space; $(not executed) *"]}}'
check_ok 'Literal argv'
jq -e '.result.structuredContent.output=="literal space; $(not executed) *"' "$scratch/response" >/dev/null || fail 'Literal argv changed'

# Use the existing native SDK fixture, with the actual installed Agent
# owning its worker process and public authenticated Local MCP connection.
go test -c -o "$scratch/local-mcp.test" ./internal/executor
sudo install -m 0755 "$scratch/local-mcp.test" "$fixture/local-mcp.test"
mcp_call local_mcp "$(jq -cn --arg w "$fixture" '{operation:"open",workspace:$w,target:{executable:($w+"/local-mcp.test"),args:["local-mcp-fixture"]}}')"
check_ok 'Installed Local MCP open'
local_session="$(jq -er '.result.structuredContent.session_id' "$scratch/response")"
jq -e '.result.structuredContent.local_mcp_identity=={transport:"stdio",server_name:"local-test-fixture"}' "$scratch/response" >/dev/null || fail 'Installed Local MCP open identity missing'
local_call(){
  mcp_call local_mcp "$(jq -cn --arg w "$fixture" --arg s "$local_session" --arg op "$1" --arg tool "$2" '{workspace:$w,session_id:$s,operation:$op} + (if $tool=="" then {} else {tool:$tool,arguments:{}} end)')"
}
local_call status ""
check_ok 'Installed Local MCP status'
jq -e '.result.structuredContent.local_mcp_identity=={transport:"stdio",server_name:"local-test-fixture"}' "$scratch/response" >/dev/null || fail 'Installed Local MCP status identity missing'
mcp_call local_mcp "$(jq -cn --arg w "$fixture" '{operation:"sessions",workspace:$w}')"
check_ok 'Installed Local MCP inventory'
jq -e --arg s "$local_session" '.result.structuredContent.runtime_entries | any(.id==$s and .local_mcp_identity=={transport:"stdio",server_name:"local-test-fixture"})' "$scratch/response" >/dev/null || fail 'Installed Local MCP inventory identity missing'
echo 'INSTALLED_LOCAL_MCP_SESSION_IDENTITY_PASS'
local_call list_tools ""
check_ok 'Installed Local MCP discovery'
jq -e '.result.structuredContent.json_output.tools | any(.name=="identity")' "$scratch/response" >/dev/null || fail 'Live catalog missing identity'
local_call call identity
check_ok 'Installed Local MCP identity'
jq -e --argjson uid "$(id -u aiworker)" '.result.structuredContent.json_output.structuredContent.uid==$uid' "$scratch/response" >/dev/null || fail 'Downstream identity mismatch'
local_call call add_tool
check_ok 'Installed Local MCP catalog update'
local_call list_tools ""
check_ok 'Installed Local MCP refresh'
jq -e '.result.structuredContent.json_output.tools | any(.name=="new_tool")' "$scratch/response" >/dev/null || fail 'Dynamic tool missing'
local_call call new_tool
check_ok 'Installed Local MCP new tool call'
local_call call application_error
jq -e '.result.isError==true and .result.structuredContent.status=="tool_error" and .result.structuredContent.json_output.isError==true' "$scratch/response" >/dev/null || fail 'Downstream failure lost'
local_call close ""
check_ok 'Installed Local MCP close'
mcp_call local_mcp "$(jq -cn --arg w "$fixture" '{operation:"sessions",workspace:$w}')"
check_ok 'Installed Local MCP cleanup'
jq -e '(.result.structuredContent.runtime_entries // []) | length==0' "$scratch/response" >/dev/null || fail 'Session not reclaimed'
local_session=""

# Reuse the next required runtime restart instead of another restart cycle.
structured_req="$(jq -cn --arg w "$fixture" '{workspace:$w,operation_id:"ci279-structured-restart",program:{executable:"/bin/bash",args:["-c","cat; while test ! -e go-structured && test \"$SECONDS\" -lt 60; do sleep 0.1; done; test -e go-structured || exit 9; printf diagnostic >&2; exit 7"],stdin:"payload"}}')"
mcp_call start_job "$structured_req"
check_ok 'Start structured recovery job'
structured_id="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
[[ "$structured_id" =~ ^[0-9]+$ ]] || fail 'Invalid structured recovery identity'
job_ids+=("$structured_id")

# Compare fail-fast and bounded waiting on real mixed worker commands, using
# the same two-slot profile and authenticated MCP clients. The controlled gate
# is fixture-local; it is not a production scheduler or host tuning.
set_runtime worker_command_slots 2
mcp_call start_job "$structured_req"
check_ok 'Recover structured job after restart'
jq -e --arg id "$structured_id" '.result.structuredContent.job_id==$id' "$scratch/response" >/dev/null || fail 'Structured job replay changed identity'
sudo touch "$fixture/go-structured"
for attempt in $(seq 1 50); do
  mcp_call job_status "$(jq -cn --arg id "$structured_id" '{job_id:$id}')"
  check_ok 'Recovered structured job status'
  if jq -e '.result.structuredContent.status=="completed"' "$scratch/response" >/dev/null; then break; fi
  sleep 0.1
done
jq -e '.result.structuredContent | .status=="completed" and .process_started==true and .exit_code==7' "$scratch/response" >/dev/null || fail 'Recovered structured outcome lost'
mcp_call job_output "$(jq -cn --arg id "$structured_id" '{job_id:$id,stream:"stdout"}')"
check_ok 'Recovered stdout'
jq -e '.result.structuredContent.output=="payload"' "$scratch/response" >/dev/null || fail 'Recovered stdout changed'
mcp_call job_output "$(jq -cn --arg id "$structured_id" '{job_id:$id,stream:"stderr"}')"
check_ok 'Recovered stderr'
jq -e '.result.structuredContent | .job_stream=="stderr" and .output=="diagnostic"' "$scratch/response" >/dev/null || fail 'Recovered stderr changed'
job_ids=()
echo 'INSTALLED_STRUCTURED_EXECUTION_LOCAL_MCP_ACCEPTANCE_PASS'
for wait_seconds in 0 5; do
  set_runtime worker_admission_wait_seconds "$wait_seconds"
  sudo rm -f -- "$fixture/go-admission" "$fixture/hold-cpu" "$fixture/hold-io"
  holders=()
  for kind in cpu io; do
    if [ "$kind" = cpu ]; then
      command='touch hold-cpu; while test ! -e go-admission && test "$SECONDS" -lt 20; do :; done; test -e go-admission'
    else
      command='touch hold-io; while test ! -e go-admission && test "$SECONDS" -lt 20; do sleep 0.05; done; test -e go-admission'
    fi
    body="$(jq -cn --arg workspace "$fixture" --arg command "$command" '{workspace:$workspace,command:$command}')"
    payload="$(jq -cn --argjson args "$body" '{jsonrpc:"2.0",id:6,method:"tools/call",params:{name:"run_command",arguments:$args}}')"
    mcp_request "$payload" "$scratch/holder-$kind" &
    holders+=("$!")
  done
  for attempt in $(seq 1 60); do
    if sudo test -f "$fixture/hold-cpu" && sudo test -f "$fixture/hold-io"; then break; fi
    sleep 0.1
  done
  sudo test -f "$fixture/hold-cpu" && sudo test -f "$fixture/hold-io" || fail 'mixed worker holders did not start'
  body="$(jq -cn --arg workspace "$fixture" '{workspace:$workspace,path:"hold-io"}')"
  payload="$(jq -cn --argjson args "$body" '{jsonrpc:"2.0",id:7,method:"tools/call",params:{name:"workspace_stat",arguments:$args}}')"
  start_ms="$(date +%s%3N)"
  mcp_request "$payload" "$scratch/short-$wait_seconds" &
  short_pid=$!
  if [ "$wait_seconds" -eq 0 ]; then
    wait "$short_pid" || fail 'fail-fast request transport failed'
    jq -e '.result.structuredContent | .error_code=="resource_limit" and .admission_reason=="wait_disabled"' "$scratch/short-$wait_seconds" >/dev/null ||
      fail 'disabled waiting did not reproduce definite busy'
    end_ms="$(date +%s%3N)"
  else
    observed=false
    for attempt in $(seq 1 25); do
      mcp_call runtime_list '{}'
      check_ok 'runtime_list during saturation'
      if jq -e '.result.structuredContent.runtime_capacity | .worker_limit==2 and .workers_active==2 and .workers_waiting==1 and .worker_wait_limit==2' "$scratch/response" >/dev/null; then
        observed=true
        break
      fi
      sleep 0.05
    done
    [ "$observed" = true ] || fail 'pending worker admission was not observable'
  fi
  sudo touch "$fixture/go-admission"
  for pid in "${holders[@]}"; do wait "$pid" || fail 'mixed worker holder transport failed'; done
  for kind in cpu io; do
    jq -e '.result.structuredContent.ok==true' "$scratch/holder-$kind" >/dev/null || fail "mixed holder failed: $kind"
  done
  if [ "$wait_seconds" -ne 0 ]; then
    wait "$short_pid" || fail 'waiting request transport failed'
    end_ms="$(date +%s%3N)"
    jq -e '.result.structuredContent.ok==true' "$scratch/short-$wait_seconds" >/dev/null || fail 'short worker operation did not recover without retry'
  fi
  mcp_call runtime_list '{}'
  check_ok 'runtime_list after saturation'
  jq -e --argjson wait "$wait_seconds" '.result.structuredContent.runtime_capacity | .worker_limit==2 and .workers_active==0 and .workers_waiting==0 and .worker_admission_wait_seconds==$wait and (if $wait==0 then .worker_wait_limit==0 and .worker_busy_total>=1 else .worker_wait_limit==2 and .worker_waited_total>=1 end)' "$scratch/response" >/dev/null ||
    fail 'worker admission counters or recovery inconsistent'
  printf 'MIXED_WORKER_ADMISSION wait_seconds=%s short_request_ms=%s result=%s
' "$wait_seconds" "$((end_ms-start_ms))" "$(jq -r '.result.structuredContent.ok' "$scratch/short-$wait_seconds")"
done
reset_runtime worker_admission_wait_seconds

# Genuine eight-at-once worker command admission, not just configuration text.
set_runtime worker_command_slots 8
grep -Fq 'worker_command_slots=8 slots' <(sudo ai-server-agent-manage runtime-show) ||
  fail 'Worker effective override missing'
pids=()
for n in $(seq 1 8); do
  command="touch start-$n; while test ! -e go; do sleep 0.2; done; printf RELEASED"
  body="$(jq -cn --arg workspace "$fixture" --arg command "$command" '{workspace:$workspace,command:$command}')"
  payload="$(jq -cn --argjson args "$body" '{jsonrpc:"2.0",id:5,method:"tools/call",params:{name:"run_command",arguments:$args}}')"
  mcp_request "$payload" "$scratch/parallel-$n" &
  pids+=("$!")
done
started=0
for attempt in $(seq 1 90); do
  started="$(sudo find "$fixture" -maxdepth 1 -type f -name 'start-*' | wc -l)"
  [ "$started" -eq 8 ] && break
  sleep 0.2
done
sudo touch "$fixture/go"
for pid in "${pids[@]}"; do wait "$pid" || fail 'Parallel command failed'; done
[ "$started" -eq 8 ] || fail "Eight worker commands were not concurrent: $started"
for n in $(seq 1 8); do
  jq -e '.result.structuredContent.ok==true and (.result.structuredContent.output | contains("RELEASED"))' \
    "$scratch/parallel-$n" >/dev/null || fail "Parallel worker $n failed"
done

# Full 64-slot settings are accepted by the installed root-managed path and
# observable through authenticated MCP (without spawning 128 real processes).
set_runtime worker_command_slots 64
grep -Fq 'worker_command_slots=64 slots' <(sudo ai-server-agent-manage runtime-show) ||
  fail '64 worker command override not shown'
set_runtime persistent_task_slots 64
set_runtime persistent_service_slots 64
set_runtime stdio_session_slots 64
grep -Fq 'stdio_session_slots=64 sessions' <(sudo ai-server-agent-manage runtime-show) ||
  fail '64 shared session override not shown'
capacity 64 0 0 64
mcp_call runtime_list '{}'
check_ok 'Configured shared session limit'
jq -e '.result.structuredContent.runtime_capacity.session_limit==64' "$scratch/response" >/dev/null ||
  fail '64 shared session limit not visible through authenticated MCP'

# Exercise real bounded systemd task and service admission below the maximum
# to limit CI resource consumption. Deterministic source tests test 64+64.
set_runtime persistent_service_slots 2
set_runtime persistent_task_slots 8
reset_runtime stdio_session_slots
# Eight real systemd tasks survive an eight-to-one Executor restart.
capacity 8 0 0
for n in $(seq 1 8); do
  start_job task "$n"
  check_ok "task $n"
  job_id="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
  [[ "$job_id" =~ ^[0-9]+$ ]] || fail 'Invalid systemd task identity'
  job_ids+=("$job_id")
done
capacity 8 8 0
start_job task 9
check_limit 'Task 9 at 8 slots'
set_runtime persistent_task_slots 1
capacity 1 8 0
for job_id in "${job_ids[@]}"; do
  body="$(jq -cn --arg job_id "$job_id" '{job_id:$job_id}')"
  mcp_call job_status "$body"
  check_ok "Original task lost after restart: $job_id"
done
start_job task 10
check_limit 'Task after downscale'
for n in 1 2; do
  start_job service "$n"
  check_ok "Independent service $n"
  job_id="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
  [[ "$job_id" =~ ^[0-9]+$ ]] || fail 'Invalid service identity'
  job_ids+=("$job_id")
done
capacity 1 8 2
start_job service 30
check_limit 'Third service at explicitly configured two-slot limit'
set_runtime persistent_service_slots 3
capacity 1 8 2 3
start_job service 3
check_ok 'Third independent service after raising limit'
job_id="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
job_ids+=("$job_id")
capacity 1 8 3 3
start_job service 4
check_limit 'Fourth service at three-slot limit'
set_runtime persistent_service_slots 1
capacity 1 8 3 1
start_job service 5
check_limit 'Downscale must keep the three original services'
for job_id in "${job_ids[@]}"; do
  body="$(jq -cn --arg job_id "$job_id" '{job_id:$job_id}')"
  mcp_call job_stop "$body"
  check_ok "Stopping $job_id"
done
for attempt in $(seq 1 30); do
  mcp_call runtime_list '{}'
  if jq -e '.result.structuredContent.ok==true and .result.structuredContent.runtime_capacity.tasks_active==0 and .result.structuredContent.runtime_capacity.services_active==0' "$scratch/response" >/dev/null; then
    break
  fi
  sleep 1
done
capacity 1 0 0 1
reset_runtime persistent_service_slots
capacity 1 0 0 3

# Prove BOTH transfer dimensions independently. Error codes alone are
# ambiguous: production uses one transfer_quota_exceeded code for session and
# cumulative reservation pressure, so the other limit must have spare capacity.
set_runtime transfer_staging_mib 16
set_runtime transfer_active_sessions 2
begin_transfer ci118-quota-first-key-1 quota-one.bin 9437184
check_ok 'First 9 MiB reservation'
quota_first="$(jq -er '.result.structuredContent.transfer_id' "$scratch/response")"
transfer_ids+=("$quota_first:quota-one.bin")

# Positive control: with the 9 MiB reservation still active, a distinct 1 MiB
# reservation succeeds. Thus the installed two-session setting is effective
# and there are at least two available admission slots.
begin_transfer ci118-quota-control-1 quota-control.bin 1048576
check_ok 'Second session must work below cumulative 16 MiB'
quota_control="$(jq -er '.result.structuredContent.transfer_id' "$scratch/response")"
transfer_ids+=("$quota_control:quota-control.bin")
abort_transfer "$quota_control" quota-control.bin

# Only ONE session is now active (limit=2): the second distinct 9 MiB request
# must be refused because 9+9 > 16 MiB, not due to session exhaustion.
begin_transfer ci118-quota-second-1 quota-two.bin 9437184
jq -e '.result.isError==true and .result.structuredContent.error_code=="transfer_quota_exceeded"' "$scratch/response" >/dev/null ||
  fail 'Installed cumulative 16 MiB staging quota was not enforced'
abort_transfer "$quota_first" quota-one.bin
begin_transfer ci118-quota-second-1 quota-two.bin 9437184
check_ok 'Aborting first reservation did not reclaim staging bytes'
quota_second="$(jq -er '.result.structuredContent.transfer_id' "$scratch/response")"
transfer_ids+=("$quota_second:quota-two.bin")
abort_transfer "$quota_second" quota-two.bin

# Conversely, the one-session bound is verified with TWO 1 MiB requests:
# their total 2 MiB reservation is safely below the configured 16 MiB quota.
set_runtime transfer_active_sessions 1
begin_transfer ci118-session-first-1 session-one.bin 1048576
check_ok 'First small transfer below staging quota'
session_first="$(jq -er '.result.structuredContent.transfer_id' "$scratch/response")"
transfer_ids+=("$session_first:session-one.bin")
begin_transfer ci118-session-second-1 session-two.bin 1048576
jq -e '.result.isError==true and .result.structuredContent.error_code=="transfer_quota_exceeded"' "$scratch/response" >/dev/null ||
  fail 'Installed one-session limit was not enforced'
abort_transfer "$session_first" session-one.bin
begin_transfer ci118-session-second-1 session-two.bin 1048576
check_ok 'Aborting the first session did not restore session admission'
session_second="$(jq -er '.result.structuredContent.transfer_id' "$scratch/response")"
transfer_ids+=("$session_second:session-two.bin")
abort_transfer "$session_second" session-two.bin

for path in quota-one.bin quota-control.bin quota-two.bin session-one.bin session-two.bin; do
  sudo test ! -e "$fixture/$path" || fail "Aborted transfer published $path"
done

# Real timing verifies configured-versus-effective command timeout.
set_runtime command_timeout_seconds 10
grep -Fq 'command_timeout_seconds=10 seconds' <(sudo ai-server-agent-manage runtime-show) ||
  fail 'Operator timeout not shown'
mcp_call run_command '{"command":"sleep 12"}'
jq -e '.result.structuredContent.timed_out==true' "$scratch/response" >/dev/null ||
  fail '10-second operator timeout was not effective'
reset_runtime command_timeout_seconds
mcp_call run_command '{"command":"sleep 11; printf RESTORED"}'
check_ok 'Command failed after timeout reset'
jq -e '.result.structuredContent.output | contains("RESTORED")' "$scratch/response" >/dev/null ||
  fail 'Reset timeout remained effective'

# One-shot real restart failure and verified exact rollback, not a mocked manager.
pace_restart
before="$(sudo sha256sum /etc/ai-server-agent/config.json | awk '{print $1}')"
mkdir "$scratch/bin"
cat > "$scratch/bin/systemctl" <<'SYSTEMCTL'
#!/usr/bin/env bash
if [ "$1" = restart ] && [ ! -e "$RUNTIME_CI_FAIL_ONCE" ]; then
  touch "$RUNTIME_CI_FAIL_ONCE"
  exit 93
fi
exec /usr/bin/systemctl "$@"
SYSTEMCTL
chmod 0755 "$scratch/bin/systemctl"
if sudo env AI_SERVER_AGENT_MANAGE_LIBRARY_ONLY=1 \
  RUNTIME_CI_FAIL_ONCE="$scratch/restart-failed" PATH="$scratch/bin:/usr/bin:/bin" \
  bash -c 'source /usr/local/lib/ai-server-agent/manage.sh; runtime_apply set command_timeout_seconds 15' \
  >"$scratch/injected" 2>&1; then
  fail 'Failed restart falsely applied new settings'
fi
test -f "$scratch/restart-failed" || fail 'Restart fault injector did not run'
grep -Fq 'old config and local service health restored' "$scratch/injected" ||
  fail 'Rollback was not fully health verified'
[ "$(sudo sha256sum /etc/ai-server-agent/config.json | awk '{print $1}')" = "$before" ] ||
  fail 'Failed restart changed original configuration'
test -z "$(sudo find /etc/ai-server-agent -maxdepth 1 -name '.runtime-old.*' -print)" ||
  fail 'Unresolved snapshot remained after healthy rollback'
sudo systemctl is-active --quiet ai-server-agent.service || fail 'Agent unhealthy after rollback'
sudo systemctl is-active --quiet ai-server-agent-executor.service || fail 'Executor unhealthy after rollback'
[ "$(sudo jq -er '.instance_id' /etc/ai-server-agent/config.json)" = "$instance_before" ] ||
  fail 'Instance identity changed'
[ "$(sudo sha256sum /etc/ai-server-agent/mcp-credentials.json | awk '{print $1}')" = "$credential_before" ] ||
  fail 'Credentials mutated'
mcp_call runtime_list '{}'
check_ok 'Authenticated client unavailable after rollback'
sudo cmp -s /tmp/ai-server-agent /usr/local/bin/ai-server-agent || fail 'Installed binary changed'

# A published pre-structured-job Stable must still accept ordinary jobs after
# rollback, including when the candidate has an active direct program runner.
# This is deliberately pinned to the preceding immutable Stable, not "latest".
await_terminal(){
  local id="$1" code="$2"
  for attempt in $(seq 1 100); do
    mcp_call job_status "$(jq -cn --arg id "$id" '{job_id:$id}')"
    check_ok "Job status $id"
    if jq -e '.result.structuredContent.status=="completed"' "$scratch/response" >/dev/null; then break; fi
    sleep 0.1
  done
  jq -e --argjson code "$code" '.result.structuredContent | .status=="completed" and .exit_code==$code' "$scratch/response" >/dev/null ||
    fail "Terminal result not proven: $id"
}
assert_job_output(){
  local id="$1" expected="$2" stream="$3" body
  body="$(jq -cn --arg id "$id" --arg stream "$stream" '{job_id:$id} + (if $stream=="" then {} else {stream:$stream} end)')"
  mcp_call job_output "$body"
  check_ok "Job output $id $stream"
  jq -e --arg expected "$expected" '.result.structuredContent.output==$expected' "$scratch/response" >/dev/null ||
    fail "Unexpected retained output: $id $stream"
}
mcp_call start_job "$(jq -cn --arg w "$fixture" '{workspace:$w,operation_id:"ci279-rollback-completed",program:{executable:"/bin/bash",args:["-c","printf retained; printf diagnostic >&2; exit 7"]}}')"
check_ok 'Start completed rollback fixture'
rollback_completed="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
[[ "$rollback_completed" =~ ^[0-9]+$ ]] || fail 'Invalid completed job ID'
job_ids+=("$rollback_completed")
await_terminal "$rollback_completed" 7
jq -e '.result.structuredContent.process_started==true' "$scratch/response" >/dev/null || fail 'Missing structured start evidence'
assert_job_output "$rollback_completed" retained stdout
assert_job_output "$rollback_completed" diagnostic stderr

# Additive recoverable plan on the real installed candidate. Preserve
# ordinary modes and use exact task-owned effects and indexed native output.
plan_req="$(jq -cn --arg w "$fixture" '{workspace:$w,operation_id:"ci295-plan",plan:{version:1,stages:[{id:"build",command:"printf compiled"},{id:"test",program:{executable:"/bin/sh",args:["-c","printf assertion >&2; exit 7"]}},{id:"blocked",command:"touch plan-unexpected",requires:["test"]},{id:"diagnostic",command:"printf retained",after:["blocked"]}]}}')"
mcp_call start_job "$plan_req"
check_ok 'Start installed execution plan'
plan_id="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
[[ "$plan_id" =~ ^[0-9]+$ ]] || fail 'Invalid plan Job ID'
job_ids+=("$plan_id")
for attempt in $(seq 1 80); do
  mcp_call job_status "$(jq -cn --arg id "$plan_id" '{job_id:$id}')"
  check_ok 'Installed plan status'
  if jq -e '.result.structuredContent.status=="completed"' "$scratch/response" >/dev/null; then break; fi
  sleep 0.1
done
jq -e '.result.structuredContent | .status=="completed" and .exit_code==1 and .job_plan.aggregate=="failed" and .job_plan.counts.succeeded==2 and .job_plan.counts.failed==1 and .job_plan.counts.blocked==1 and .job_plan.first_failure_id=="test"' "$scratch/response" >/dev/null || fail 'Installed plan aggregate/receipt mismatch'
mcp_call job_output "$(jq -cn --arg id "$plan_id" '{job_id:$id,stage_id:"test",stream:"stderr"}')"
check_ok 'Read installed plan diagnostic'
jq -e '.result.structuredContent | .output=="assertion" and .job_stage.id=="test" and .job_stage.exit_code==7 and .eof==true' "$scratch/response" >/dev/null || fail 'Indexed stage native diagnostic mismatch'
sudo test ! -e "$fixture/plan-unexpected" || fail 'Blocked plan stage ran'
mcp_call start_job "$plan_req"
check_ok 'Replay installed execution plan'
jq -e --arg id "$plan_id" '.result.structuredContent | .job_id==$id and .idempotent_replay==true' "$scratch/response" >/dev/null || fail 'Plan replay changed identity'
echo 'INSTALLED_JOB_PLAN_ACCEPTANCE_PASS'

# Use an independently admitted service so the existing one-task configuration
# also allows the positive ordinary Bash control while this runner is active.
mcp_call start_job "$(jq -cn --arg w "$fixture" '{workspace:$w,kind:"service",label:"ci279-rollback",operation_id:"ci279-rollback-active",program:{executable:"/bin/bash",args:["-c","printf active; printf running >&2; touch rollback-ready; while test ! -e go-rollback && test \"$SECONDS\" -lt 300; do sleep 0.1; done; test -e go-rollback || exit 9; exit 0"]}}')"
check_ok 'Start active rollback fixture'
rollback_active="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
[[ "$rollback_active" =~ ^[0-9]+$ ]] || fail 'Invalid active job ID'
job_ids+=("$rollback_active")
for attempt in $(seq 1 100); do
  if sudo test -f "$fixture/rollback-ready"; then break; fi
  sleep 0.1
done
sudo test -f "$fixture/rollback-ready" || fail 'Active structured runner not ready'
sudo systemctl is-active --quiet "ai-job-$rollback_active.service" || fail 'Structured unit not active before rollback'
pace_restart
if ! sudo env AI_SERVER_AGENT_UPDATE_CHANNEL=stable AI_SERVER_AGENT_VERSION=v0.1.31 ai-server-agent-manage update >"$scratch/stable-rollback" 2>&1; then
  tail -n 30 "$scratch/stable-rollback" >&2
  fail 'Protected immutable Stable rollback failed'
fi
record_restart
sudo jq -e '.channel=="stable" and .version=="v0.1.31" and .ref=="v0.1.31"' /etc/ai-server-agent/control/install-state.json >/dev/null ||
  fail 'Stable rollback target identity not proven'
if sudo cmp -s /tmp/ai-server-agent /usr/local/bin/ai-server-agent; then fail 'Candidate still installed after rollback'; fi
[ "$(sudo jq -er '.instance_id' /etc/ai-server-agent/config.json)" = "$instance_before" ] || fail 'Rollback changed instance identity'
[ "$(sudo sha256sum /etc/ai-server-agent/mcp-credentials.json | awk '{print $1}')" = "$credential_before" ] || fail 'Rollback changed credentials'
await_terminal "$rollback_completed" 7
assert_job_output "$rollback_completed" retained ""
assert_job_output "$plan_id" compiledretained ""
sudo systemctl is-active --quiet "ai-job-$rollback_active.service" || fail 'Structured unit lost across rollback'

mcp_call start_job "$(jq -cn --arg w "$fixture" '{workspace:$w,command:"printf ordinary",operation_id:"ci279-rollback-ordinary"}')"
check_ok 'Pre-structured Stable ordinary Bash admission'
rollback_ordinary="$(jq -er '.result.structuredContent.job_id' "$scratch/response")"
[[ "$rollback_ordinary" =~ ^[0-9]+$ ]] || fail 'Invalid ordinary job ID'
job_ids+=("$rollback_ordinary")
await_terminal "$rollback_ordinary" 0
assert_job_output "$rollback_ordinary" ordinary ""
sudo touch "$fixture/go-rollback"
await_terminal "$rollback_active" 0
assert_job_output "$rollback_active" active ""

# Restore the exact CI candidate through the existing root-trusted source
# installer. This is a disposable unpublished-candidate test, not a release.
pace_restart
if ! sudo env AI_SERVER_AGENT_BINARY=/run/asa-trusted-source-bin/ai-server-agent AI_SERVER_AGENT_NONINTERACTIVE=1 AI_SERVER_AGENT_SETUP_MODE=keep bash install.sh >"$scratch/candidate-restore" 2>&1; then
  tail -n 30 "$scratch/candidate-restore" >&2
  fail 'Candidate reinstall failed'
fi
record_restart
sudo cmp -s /tmp/ai-server-agent /usr/local/bin/ai-server-agent || fail 'Exact candidate not restored'
[ "$(sudo jq -er '.instance_id' /etc/ai-server-agent/config.json)" = "$instance_before" ] || fail 'Restore changed instance identity'
[ "$(sudo sha256sum /etc/ai-server-agent/mcp-credentials.json | awk '{print $1}')" = "$credential_before" ] || fail 'Restore changed credentials'
for id in "$rollback_completed" "$rollback_active"; do
  code=0; expected=active; diagnostic=running
  if [ "$id" = "$rollback_completed" ]; then code=7; expected=retained; diagnostic=diagnostic; fi
  await_terminal "$id" "$code"
  jq -e '.result.structuredContent.process_started==true' "$scratch/response" >/dev/null || fail 'Structured start evidence lost across rollback'
  assert_job_output "$id" "$expected" stdout
  assert_job_output "$id" "$diagnostic" stderr
done
await_terminal "$rollback_ordinary" 0
assert_job_output "$rollback_ordinary" ordinary ""
await_terminal "$plan_id" 1
mcp_call job_output "$(jq -cn --arg id "$plan_id" '{job_id:$id,stage_id:"test",stream:"stderr"}')"
check_ok 'Read restored plan diagnostic'
jq -e '.result.structuredContent | .output=="assertion" and .job_stage.id=="test" and .job_stage.exit_code==7' "$scratch/response" >/dev/null || fail 'Plan receipts lost across rollback'
mcp_call start_job "$plan_req"
check_ok 'Replay restored plan'
jq -e --arg id "$plan_id" '.result.structuredContent | .job_id==$id and .idempotent_replay==true' "$scratch/response" >/dev/null || fail 'Plan claim lost across rollback'
job_ids=()
echo 'INSTALLED_STRUCTURED_JOB_STABLE_ROLLBACK_PASS previous=v0.1.31 completed=preserved active=preserved ordinary=admitted reupgrade=verified'

# Authenticate through the actual installed MCP and deliberately consume only
# result.content[0].text. One item exceeds the minimum text fallback budget.
# Its exact data and continuation must survive without any larger setting.
set_runtime text_fallback_bytes 4096
repo_scope="$fixture/discovery"
sudo -u aiworker mkdir -p "$repo_scope/a-large" "$repo_scope/z-small"
for repo in a-large z-small; do
  sudo -u aiworker git -C "$repo_scope/$repo" init -q
  sudo -u aiworker git -C "$repo_scope/$repo" -c user.name=Fixture -c user.email=fixture@example.invalid commit -q --allow-empty -m fixture
done
for i in $(seq 1 40); do
  sudo -u aiworker git -C "$repo_scope/a-large" remote add "remote-$i" "https://example.invalid/organization/$(printf 'project-%.0s' {1..12})$i.git"
done
head="$(sudo -u aiworker git -C "$repo_scope/a-large" rev-parse HEAD)"
mcp_call repository_discover "$(jq -cn --arg path "$repo_scope" '{path:$path,limit:1}')"
check_ok 'Oversized discovery record'
jq -er '.result.content[0].text' "$scratch/response" > "$scratch/discovery-envelope"
[ "$(wc -c < "$scratch/discovery-envelope")" -le 4097 ] || fail 'Oversized text envelope'
artifact="$(jq -er 'select(.ok and .truncated and .repository_next_after==null and .delivery.original_ok==true) | .job_id' "$scratch/discovery-envelope")"
expected_bytes="$(jq -er '.bytes_seen' "$scratch/discovery-envelope")"
[[ "$artifact" =~ ^[0-9]+$ ]] || fail 'Missing recoverable discovery artifact'
[ "$expected_bytes" -gt 4096 ] || fail 'Fixture did not exceed text budget'
offset=0
: > "$scratch/discovery-record"
while :; do
  mcp_call job_output "$(jq -cn --arg id "$artifact" --argjson offset "$offset" '{job_id:$id,offset:$offset,limit:256}')"
  jq -er '.result.content[0].text' "$scratch/response" > "$scratch/discovery-chunk"
  python3 - "$scratch/discovery-chunk" "$scratch/discovery-record" "$offset" <<'PY'
import base64,json,sys
r=json.load(open(sys.argv[1])); off=int(sys.argv[3])
assert r["ok"] and r["next_offset"]>off and not r.get("retention_truncated")
v=r["output"]
b=base64.b64decode(v) if r["output_encoding"]=="base64" else v.encode("utf-8")
assert len(b)==r["next_offset"]-off
with open(sys.argv[2],"ab") as f:f.write(b)
PY
  offset="$(jq -er '.next_offset' "$scratch/discovery-chunk")"
  if jq -e '.eof==true' "$scratch/discovery-chunk" >/dev/null; then break; fi
  [ "$offset" -lt "$expected_bytes" ] || fail 'Discovery artifact failed to terminate'
done
[ "$(wc -c < "$scratch/discovery-record")" -eq "$expected_bytes" ] || fail 'Incomplete discovery artifact'
jq -e --arg root "$repo_scope" --arg head "$head" '.ok and .repository_scan_root==$root and (.repositories|length)==1 and .repositories[0].root==($root+"/a-large") and .repositories[0].head==$head and (.repositories[0].remotes|length)==40' "$scratch/discovery-record" >/dev/null || fail 'Recovered repository identity incomplete'
after="$(jq -er '.repository_next_after' "$scratch/discovery-record")"
mcp_call repository_discover "$(jq -cn --arg path "$repo_scope" --arg after "$after" '{path:$path,after:$after,limit:1}')"
jq -er '.result.content[0].text' "$scratch/response" | jq -e --arg root "$repo_scope" '.ok and (.repositories|length)==1 and .repositories[0].root==($root+"/z-small") and .repository_next_after==null' >/dev/null || fail 'Continuation after large record skipped data'
reset_runtime text_fallback_bytes
printf 'INSTALLED_DISCOVERY_TEXT_RECOVERY_PASS bytes=%s remotes=40 limit=1 continuation=verified\n' "$expected_bytes"

printf 'INSTALLED_RUNTIME_CONFIG_ACCEPTANCE_PASS worker_slots=64_config_8_real task_slots=64_config_8_to_1_real old_tasks=preserved service_slots=64_config_2_to_3_to_1_real old_services=preserved transfer_staging_bytes=bounded transfer_sessions=bounded abort=recovered timeout=set_reset rollback=verified authenticated_client=yes\n'
