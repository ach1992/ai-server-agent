package executor

import "encoding/json"

// ProcessIdentity is observed from the responding Executor process, not
// from the file at its configured installation path.
type ProcessIdentity struct {
	Version    string `json:"version"`
	InstanceID string `json:"instance_id,omitempty"`
}

// Private authenticated IPC only. No command execution or resource mutation.
func (s *Server) processIdentityResponse() Response {
	data, err := json.Marshal(ProcessIdentity{Version: s.buildVersion, InstanceID: s.cfg.InstanceID})
	if err != nil {
		return fileError("executor_identity_unavailable", "state", err)
	}
	return Response{OK: true, Output: string(data), OutputEncoding: "utf-8"}
}
