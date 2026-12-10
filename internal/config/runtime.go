package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
)

// RuntimeSettings are user-operational budgets, not absolute content-size or
// security protocol limits. Values are persisted in config.json and become
// effective on the next authenticated Agent/Executor service start.
type RuntimeSettings struct {
	HTTPReadHeaderTimeoutSeconds int `json:"http_read_header_timeout_seconds"`
	HTTPIdleTimeoutSeconds       int `json:"http_idle_timeout_seconds"`
	CommandTimeoutSeconds        int `json:"command_timeout_seconds"`
	WorkspaceFileTimeoutSeconds  int `json:"workspace_file_timeout_seconds"`
	TextFallbackBytes            int `json:"text_fallback_bytes"`
	SyncOutputSpoolMiB           int `json:"sync_output_spool_mib"`
	TransferStagingMiB           int `json:"transfer_staging_mib"`
	TransferSessionTTLSeconds    int `json:"transfer_session_ttl_seconds"`
	TransferActiveSessions       int `json:"transfer_active_sessions"`
	WorkerCommandSlots           int `json:"worker_command_slots"`
	WorkerAdmissionWaitSeconds   int `json:"worker_admission_wait_seconds"`
	PersistentTaskSlots          int `json:"persistent_task_slots"`
	JobCaptureMiB                int `json:"job_capture_mib,omitempty"`
	JobRetainedSets              int `json:"job_retained_sets,omitempty"`
	PersistentServiceSlots       int `json:"persistent_service_slots"`
	StdioSessionSlots            int `json:"stdio_session_slots"`
	BrowserConcurrentSlots       int `json:"browser_concurrent_slots"`
}

type RuntimeSettingSpec struct {
	Key         string `json:"key"`
	Default     int    `json:"default"`
	Minimum     int    `json:"minimum"`
	Maximum     int    `json:"maximum"`
	Unit        string `json:"unit"`
	Description string `json:"description"`
}

const (
	DefaultJobCaptureMiB   = 8
	DefaultJobRetainedSets = 32
	// Two independent rings plus fixed metadata must fit signed file offsets
	// and disk accounting. This is a representation bound, not a disk quota.
	MaxJobCaptureMiB = int((math.MaxInt64 - (128 << 20)) / (2 << 20))
	// The supported hosts are 64-bit; keep counts exactly representable by
	// the existing JSON/jq management path, including an extra page item.
	MaxJobRetainedSets = int((1 << 53) - 2)
)

func (r RuntimeSettings) EffectiveJobCaptureMiB() int {
	if r.JobCaptureMiB == 0 {
		return DefaultJobCaptureMiB
	}
	return r.JobCaptureMiB
}
func (r RuntimeSettings) EffectiveJobRetainedSets() int {
	if r.JobRetainedSets == 0 {
		return DefaultJobRetainedSets
	}
	return r.JobRetainedSets
}

var runtimeSettingSpecs = []RuntimeSettingSpec{
	{Key: "http_read_header_timeout_seconds", Default: 10, Minimum: 2, Maximum: 120, Unit: "seconds", Description: "Time allowed for an HTTP client to send request headers; not a long-lived session lifetime"},
	{Key: "http_idle_timeout_seconds", Default: 90, Minimum: 10, Maximum: 3600, Unit: "seconds", Description: "Idle HTTP keep-alive timeout; does not affect MCP credential or terminal session expiry"},
	{Key: "command_timeout_seconds", Default: 300, Minimum: 10, Maximum: 1800, Unit: "seconds", Description: "Maximum synchronous command duration; use start_job for longer ordinary Bash/argv work without protected credentials. Downstream MCP calls have no equivalent Job session operation"},
	{Key: "workspace_file_timeout_seconds", Default: 30, Minimum: 5, Maximum: 300, Unit: "seconds", Description: "Per-call worker workspace file helper timeout; large files use version-pinned windows"},
	{Key: "text_fallback_bytes", Default: 32768, Minimum: 4096, Maximum: 262144, Unit: "bytes", Description: "Maximum serialized text-only MCP fallback; structuredContent and model context have separate budgets"},
	{Key: "sync_output_spool_mib", Default: 64, Minimum: 8, Maximum: 1024, Unit: "MiB", Description: "Maximum complete recoverable synchronous command output; excess fails explicitly. Use start_job for high-output ordinary Bash/argv work without protected credentials"},
	{Key: "transfer_staging_mib", Default: 512, Minimum: 16, Maximum: 1048576, Unit: "MiB", Description: "Cumulative declared bytes for concurrent staged worker transfers; not a permanent file-size limit"},
	{Key: "transfer_session_ttl_seconds", Default: 3600, Minimum: 60, Maximum: 86400, Unit: "seconds", Description: "Idle lifetime for resumable worker transfers, including final status receipts"},
	{Key: "transfer_active_sessions", Default: 8, Minimum: 1, Maximum: 64, Unit: "sessions", Description: "Maximum simultaneous durable worker transfer sessions"},
	{Key: "worker_command_slots", Default: 0, Minimum: 0, Maximum: 64, Unit: "slots", Description: "Parallel unprivileged run_command capacity; 0=automatic min(effective CPUs,64), 1..64=operator override; root stays at one slot"},
	{Key: "worker_admission_wait_seconds", Default: 2, Minimum: 0, Maximum: 60, Unit: "seconds", Description: "Bounded wait for ordinary worker capacity; 0=immediate busy. Pending requests are bounded by worker slots; root and protected operations remain fail-fast"},
	{Key: "persistent_task_slots", Default: 6, Minimum: 1, Maximum: 64, Unit: "tasks", Description: "Simultaneous persistent task jobs; independent from service and worker command slots"},
	{Key: "job_capture_mib", Default: 0, Minimum: 0, Maximum: MaxJobCaptureMiB, Unit: "MiB", Description: "Per-stream persistent job ring capacity at admission; 0=8 MiB. Structured jobs reserve two rings. Existing jobs and retained logs keep their recorded capacity"},
	{Key: "job_retained_sets", Default: 0, Minimum: 0, Maximum: MaxJobRetainedSets, Unit: "sets", Description: "Newest terminal job/artifact sets and separate failed-claim history; 0=32. Lowering this value explicitly changes future cleanup; active and unresolved launch records are not expired by this count"},
	{Key: "persistent_service_slots", Default: 3, Minimum: 1, Maximum: 64, Unit: "services", Description: "Simultaneous persistent service jobs; independent from task and worker command slots"},
	{Key: "stdio_session_slots", Default: 8, Minimum: 1, Maximum: 64, Unit: "sessions", Description: "Shared private LSP/DAP/terminal/browser process-session admission; Browser has its own concurrency budget"},
	{Key: "browser_concurrent_slots", Default: 2, Minimum: 1, Maximum: 64, Unit: "browsers", Description: "Simultaneous managed Browser sessions and runs; shared profile exclusive, isolated profiles independent, and setup globally exclusive"},
}

func RuntimeSettingSpecs() []RuntimeSettingSpec {
	out := make([]RuntimeSettingSpec, len(runtimeSettingSpecs))
	copy(out, runtimeSettingSpecs)
	return out
}

func DefaultRuntimeSettings() RuntimeSettings {
	return RuntimeSettings{
		HTTPReadHeaderTimeoutSeconds: 10,
		HTTPIdleTimeoutSeconds:       90,
		CommandTimeoutSeconds:        300,
		WorkspaceFileTimeoutSeconds:  30,
		TextFallbackBytes:            32768,
		SyncOutputSpoolMiB:           64,
		TransferStagingMiB:           512,
		TransferSessionTTLSeconds:    3600,
		TransferActiveSessions:       8,
		WorkerCommandSlots:           0,
		WorkerAdmissionWaitSeconds:   2,
		PersistentTaskSlots:          6,
		PersistentServiceSlots:       3,
		StdioSessionSlots:            8,
		BrowserConcurrentSlots:       2,
	}
}

func (r RuntimeSettings) Validate() error {
	values := map[string]int{
		"http_read_header_timeout_seconds": r.HTTPReadHeaderTimeoutSeconds,
		"http_idle_timeout_seconds":        r.HTTPIdleTimeoutSeconds,
		"command_timeout_seconds":          r.CommandTimeoutSeconds,
		"workspace_file_timeout_seconds":   r.WorkspaceFileTimeoutSeconds,
		"text_fallback_bytes":              r.TextFallbackBytes,
		"sync_output_spool_mib":            r.SyncOutputSpoolMiB,
		"transfer_staging_mib":             r.TransferStagingMiB,
		"transfer_session_ttl_seconds":     r.TransferSessionTTLSeconds,
		"transfer_active_sessions":         r.TransferActiveSessions,
		"worker_command_slots":             r.WorkerCommandSlots,
		"worker_admission_wait_seconds":    r.WorkerAdmissionWaitSeconds,
		"persistent_task_slots":            r.PersistentTaskSlots,
		"job_capture_mib":                  r.JobCaptureMiB,
		"job_retained_sets":                r.JobRetainedSets,
		"persistent_service_slots":         r.PersistentServiceSlots,
		"stdio_session_slots":              r.StdioSessionSlots,
		"browser_concurrent_slots":         r.BrowserConcurrentSlots,
	}
	for _, spec := range runtimeSettingSpecs {
		got := values[spec.Key]
		if got < spec.Minimum || got > spec.Maximum {
			return fmt.Errorf("runtime.%s=%d outside supported range %d..%d %s", spec.Key, got, spec.Minimum, spec.Maximum, spec.Unit)
		}
	}
	return nil
}

func (r *RuntimeSettings) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		return fmt.Errorf("runtime settings cannot be null")
	}
	// Keep DefaultRuntimeSettings values for omitted fields. Reject typos:
	// silently ignored "timeout" settings would falsely appear active.
	type alias RuntimeSettings
	value := alias(*r)
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&value); err != nil {
		return fmt.Errorf("parse runtime settings: %w", err)
	}
	var extra interface{}
	if err := dec.Decode(&extra); err != io.EOF {
		return fmt.Errorf("unexpected runtime settings content: %v", err)
	}
	*r = RuntimeSettings(value)
	return nil
}
