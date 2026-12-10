package executor

import (
	"encoding/json"
	"time"

	"github.com/ach1992/ai-server-agent/internal/managedincus"
	"github.com/ach1992/ai-server-agent/internal/serviceaccess"
)

type ServiceUseSpec struct {
	Method                string            `json:"method,omitempty"`
	Path                  string            `json:"path,omitempty"`
	Body                  string            `json:"body,omitempty"`
	BodySecretRef         string            `json:"body_secret_ref,omitempty"`
	BodySecretJSONPointer string            `json:"body_secret_json_pointer,omitempty"`
	ContentType           string            `json:"content_type,omitempty"`
	AuthHeader            string            `json:"auth_header,omitempty"`
	AuthMode              string            `json:"auth_mode,omitempty"`
	Headers               map[string]string `json:"headers,omitempty"`
	Command               string            `json:"command,omitempty"`
	Query                 string            `json:"query,omitempty"`
}

type Request struct {
	Token              string               `json:"token"`
	Action             string               `json:"action"`
	Command            string               `json:"command,omitempty"`
	Program            *ProgramSpec         `json:"program,omitempty"`
	Plan               *JobPlan             `json:"plan,omitempty"`
	LocalMCP           *LocalMCPSpec        `json:"local_mcp,omitempty"`
	ProjectCode        *ProjectCodeSpec     `json:"project_code,omitempty"`
	ParseJSON          bool                 `json:"parse_json,omitempty"`
	Root               bool                 `json:"root,omitempty"`
	Approval           bool                 `json:"approval,omitempty"`
	TimeoutMS          int64                `json:"timeout_ms,omitempty"`
	RequestID          string               `json:"request_id,omitempty"`
	OperationID        string               `json:"operation_id,omitempty"`
	ApprovalID         string               `json:"approval_id,omitempty"`
	AuditAction        string               `json:"audit_action,omitempty"`
	BrowserProfileMode string               `json:"browser_profile_mode,omitempty"`
	BrowserSandbox     bool                 `json:"browser_chromium_sandbox,omitempty"`
	PrincipalID        string               `json:"principal_id,omitempty"`
	PrincipalClass     string               `json:"principal_class,omitempty"`
	PrincipalName      string               `json:"principal_name,omitempty"`
	JobID              string               `json:"job_id,omitempty"`
	JobStream          string               `json:"job_stream,omitempty"`
	StageID            string               `json:"stage_id,omitempty"`
	StageAfter         int                  `json:"stage_after,omitempty"`
	Kind               string               `json:"kind,omitempty"`
	Label              string               `json:"label,omitempty"`
	SessionID          string               `json:"session_id,omitempty"`
	SessionEpoch       string               `json:"session_epoch,omitempty"`
	Cursor             uint64               `json:"cursor,omitempty"`
	WaitMS             int                  `json:"wait_ms,omitempty"`
	Columns            int                  `json:"columns,omitempty"`
	Rows               int                  `json:"rows,omitempty"`
	Offset             int64                `json:"offset,omitempty"`
	Limit              int                  `json:"limit,omitempty"`
	Path               string               `json:"path,omitempty"`
	Content            string               `json:"content,omitempty"`
	Mode               uint32               `json:"mode,omitempty"`
	FileVersion        string               `json:"file_version,omitempty"`
	MustNotExist       bool                 `json:"must_not_exist,omitempty"`
	RuntimeAfter       string               `json:"runtime_after,omitempty"`
	RepositoryAfter    string               `json:"repository_after,omitempty"`
	RepositoryPath     string               `json:"repository_path,omitempty"`
	WorktreePath       string               `json:"worktree_path,omitempty"`
	Branch             string               `json:"branch,omitempty"`
	StartRef           string               `json:"start_ref,omitempty"`
	ExpectedSHA        string               `json:"expected_sha,omitempty"`
	RemoteIdentity     string               `json:"remote_identity,omitempty"`
	RemoteName         string               `json:"remote_name,omitempty"`
	RemoteBranch       string               `json:"remote_branch,omitempty"`
	VerifyRemote       bool                 `json:"verify_remote,omitempty"`
	Disposable         bool                 `json:"disposable,omitempty"`
	CodeMethod         string               `json:"code_method,omitempty"`
	SQLDialect         string               `json:"sql_dialect,omitempty"`
	DebugMethod        string               `json:"debug_method,omitempty"`
	DebugProgram       string               `json:"debug_program,omitempty"`
	DebugMode          string               `json:"debug_mode,omitempty"`
	DebugHTTPPort      int                  `json:"debug_http_port,omitempty"`
	DebugHTTPTrigger   string               `json:"debug_http_trigger,omitempty"`
	DebugLines         []int                `json:"debug_lines,omitempty"`
	DebugThreadID      int                  `json:"debug_thread_id,omitempty"`
	DebugFrameID       int                  `json:"debug_frame_id,omitempty"`
	DebugReference     int                  `json:"debug_reference,omitempty"`
	DebugExpression    string               `json:"debug_expression,omitempty"`
	DebugStopOnEntry   bool                 `json:"debug_stop_on_entry,omitempty"`
	Line               int                  `json:"line,omitempty"`
	Character          int                  `json:"character,omitempty"`
	SearchMode         string               `json:"search_mode,omitempty"`
	Language           string               `json:"language,omitempty"`
	Pattern            string               `json:"pattern,omitempty"`
	Workspace          string               `json:"workspace,omitempty"`
	SearchPaths        []string             `json:"search_paths,omitempty"`
	Globs              []string             `json:"globs,omitempty"`
	SearchLimit        int                  `json:"search_limit,omitempty"`
	Literal            bool                 `json:"literal,omitempty"`
	SearchHidden       bool                 `json:"search_hidden,omitempty"`
	WorkspaceEdits     []WorkspaceFileEdit  `json:"workspace_edits,omitempty"`
	TransferKey        string               `json:"transfer_key,omitempty"`
	TransferOp         string               `json:"transfer_op,omitempty"`
	TransferID         string               `json:"transfer_id,omitempty"`
	ExpectedSize       int64                `json:"expected_size,omitempty"`
	SHA256             string               `json:"sha256,omitempty"`
	ChunkBase64        string               `json:"chunk_base64,omitempty"`
	ChunkSHA256        string               `json:"chunk_sha256,omitempty"`
	ManagedEnv         managedincus.Request `json:"managed_env,omitempty"`
	ServiceAccess      serviceaccess.Input  `json:"service_access,omitempty"`
	ServiceUse         ServiceUseSpec       `json:"service_use,omitempty"`
	CredentialRef      string               `json:"credential_ref,omitempty"`
}

// ResponseDelivery distinguishes a transport projection from the observed
// operation result. It is present only when delivery could not preserve the
// complete response; callers must reconcile the original effect, not replay it.
type ResponseDelivery struct {
	OriginalOK         bool     `json:"original_ok"`
	OriginalStatus     string   `json:"original_status,omitempty"`
	OriginalErrorCode  string   `json:"original_error_code,omitempty"`
	OriginalErrorClass string   `json:"original_error_class,omitempty"`
	OriginalReasonCode string   `json:"original_reason_code,omitempty"`
	OmittedFields      []string `json:"omitted_fields,omitempty"`
}

type Response struct {
	OK                           bool                       `json:"ok"`
	Delivery                     *ResponseDelivery          `json:"delivery,omitempty"`
	OutputRecoveryError          string                     `json:"output_recovery_error,omitempty"`
	Stage                        string                     `json:"stage,omitempty"`
	Error                        string                     `json:"error,omitempty"`
	ReasonCode                   string                     `json:"reason_code,omitempty"`
	PrerequisiteCode             string                     `json:"prerequisite_code,omitempty"`
	OperatorHint                 string                     `json:"operator_hint,omitempty"`
	ErrorCode                    string                     `json:"error_code"`
	ErrorClass                   string                     `json:"error_class"`
	Retryable                    bool                       `json:"retryable,omitempty"`
	AdmissionReason              string                     `json:"admission_reason,omitempty"`
	AdmissionWaitMS              int64                      `json:"admission_wait_ms,omitempty"`
	AuditDegraded                bool                       `json:"audit_degraded,omitempty"`
	AuditError                   string                     `json:"audit_error,omitempty"`
	RequestID                    string                     `json:"request_id,omitempty"`
	OperationID                  string                     `json:"operation_id,omitempty"`
	Output                       string                     `json:"output"`
	OutputEncoding               string                     `json:"output_encoding"`
	MIMEType                     string                     `json:"mime_type,omitempty"`
	CaptureQuality               int                        `json:"capture_quality,omitempty"`
	RegionVerified               bool                       `json:"capture_region_verified,omitempty"`
	CaptureCropX                 int                        `json:"capture_crop_x,omitempty"`
	CaptureCropY                 int                        `json:"capture_crop_y,omitempty"`
	CaptureWidth                 int                        `json:"capture_width,omitempty"`
	CaptureHeight                int                        `json:"capture_height,omitempty"`
	BytesSeen                    int64                      `json:"bytes_seen"`
	BytesReturned                int64                      `json:"bytes_returned"`
	Truncated                    bool                       `json:"truncated"`
	OmittedBytes                 int64                      `json:"omitted_bytes"`
	HeadBytes                    int64                      `json:"head_bytes,omitempty"`
	TailBytes                    int64                      `json:"tail_bytes,omitempty"`
	DurationMS                   int64                      `json:"duration_ms"`
	TimedOut                     bool                       `json:"timed_out"`
	ExitCode                     int                        `json:"exit_code"`
	Signal                       int                        `json:"signal,omitempty"`
	ProcessStarted               *bool                      `json:"process_started,omitempty"`
	Stderr                       *ProgramStream             `json:"stderr,omitempty"`
	JSONOutput                   json.RawMessage            `json:"json_output,omitempty"`
	JSONStatus                   string                     `json:"json_status,omitempty"`
	Approval                     interface{}                `json:"approval,omitempty"`
	JobID                        string                     `json:"job_id,omitempty"`
	JobState                     string                     `json:"job_state,omitempty"`
	JobStream                    string                     `json:"job_stream,omitempty"`
	JobPlan                      *JobPlanStatus             `json:"job_plan,omitempty"`
	JobStage                     *JobStageReceipt           `json:"job_stage,omitempty"`
	StageEffectiveOffset         *int64                     `json:"stage_effective_offset,omitempty"`
	RuntimeAfter                 string                     `json:"runtime_after,omitempty"`
	RuntimeNextAfter             *string                    `json:"runtime_next_after,omitempty"`
	RuntimeObservationIncomplete bool                       `json:"runtime_observation_incomplete,omitempty"`
	RuntimeEntries               []RuntimeEntry             `json:"runtime_entries,omitempty"`
	LocalMCPIdentity             *LocalMCPIdentity          `json:"local_mcp_identity,omitempty"`
	RuntimeCapacity              *RuntimeCapacity           `json:"runtime_capacity,omitempty"`
	BrowserAdmission             *BrowserAdmissionSnapshot  `json:"browser_admission,omitempty"`
	SessionID                    string                     `json:"session_id,omitempty"`
	SessionEpoch                 string                     `json:"session_epoch,omitempty"`
	TerminalEvents               []TerminalOutputEvent      `json:"terminal_events,omitempty"`
	ReadWaitSupported            bool                       `json:"terminal_read_wait_supported,omitempty"`
	Earliest                     uint64                     `json:"earliest,omitempty"`
	Latest                       uint64                     `json:"latest,omitempty"`
	RequestedCursor              *uint64                    `json:"requested_cursor,omitempty"`
	NextCursor                   uint64                     `json:"next_cursor,omitempty"`
	Running                      *bool                      `json:"running,omitempty"`
	Columns                      int                        `json:"columns,omitempty"`
	Rows                         int                        `json:"rows,omitempty"`
	IdempotentReplay             bool                       `json:"idempotent_replay,omitempty"`
	HTTPStatusCode               int                        `json:"http_status_code,omitempty"`
	HTTPComplete                 *bool                      `json:"http_response_complete,omitempty"`
	Status                       string                     `json:"status,omitempty"`
	PID                          int                        `json:"pid,omitempty"`
	RequestedOffset              int64                      `json:"requested_offset,omitempty"`
	Offset                       *int64                     `json:"offset,omitempty"`
	AvailableFromOffset          int64                      `json:"available_from_offset,omitempty"`
	NextOffset                   *int64                     `json:"next_offset,omitempty"`
	CurrentEnd                   int64                      `json:"current_end,omitempty"`
	FileSize                     *int64                     `json:"file_size,omitempty"`
	FileVersion                  string                     `json:"file_version,omitempty"`
	TransferID                   string                     `json:"transfer_id,omitempty"`
	ExpectedSize                 int64                      `json:"expected_size,omitempty"`
	TransferredBytes             int64                      `json:"transferred_bytes,omitempty"`
	PreparedBytes                int64                      `json:"prepared_bytes,omitempty"`
	SHA256                       string                     `json:"sha256,omitempty"`
	ExpiresAt                    string                     `json:"expires_at,omitempty"`
	EOF                          *bool                      `json:"eof,omitempty"`
	RetentionTruncated           bool                       `json:"retention_truncated,omitempty"`
	Repository                   *RepositoryState           `json:"repository,omitempty"`
	Repositories                 []RepositoryState          `json:"repositories,omitempty"`
	RepositoryErrors             []RepositoryDiscoveryError `json:"repository_errors,omitempty"`
	RepositoryScanRoot           string                     `json:"repository_scan_root,omitempty"`
	RepositoryAfter              string                     `json:"repository_after,omitempty"`
	RepositoryNextAfter          *string                    `json:"repository_next_after,omitempty"`
	DiscoveryTruncated           bool                       `json:"discovery_truncated,omitempty"`
	GeneratedAt                  time.Time                  `json:"generated_at,omitempty"`
}

func int64Ptr(v int64) *int64 { return &v }
func boolPtr(v bool) *bool    { return &v }
