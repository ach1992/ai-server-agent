package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/ach1992/ai-server-agent/internal/executor"
	"github.com/ach1992/ai-server-agent/internal/manifest"
)

func (s *Server) liveManifest(ctx context.Context) manifest.Manifest {
	m := manifest.Build(s.cfg)
	m.ControlPlane = s.observeControlPlane(ctx)
	return m
}

func (s *Server) observeControlPlane(parent context.Context) *manifest.LiveControlPlane {
	observed := &manifest.LiveControlPlane{AgentVersion: ImplementationVersion(), ExecutorStatus: "unverified"}
	// A passive readiness probe must never tie up a live environment call
	// behind the normal execution timeout.
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	reply, err := executor.ClientCallContext(ctx, s.cfg.ExecutorSocket, s.executorToken, executor.Request{Action: "executor_identity"})
	if err != nil {
		observed.ExecutorReason = "executor_transport"
		var transport *executor.CallTransportError
		if errors.As(err, &transport) {
			observed.ExecutorReason += "_" + transport.Stage
		}
		return observed
	}
	if !reply.OK {
		observed.ExecutorReason = "identity_probe_failed"
		if reply.Error == "unknown action" {
			observed.ExecutorReason = "identity_probe_not_supported"
		} else if reply.Error == "unauthorized" {
			observed.ExecutorReason = "executor_authentication_failed"
		}
		return observed
	}
	var identity executor.ProcessIdentity
	if err := json.Unmarshal([]byte(reply.Output), &identity); err != nil || identity.Version == "" {
		observed.ExecutorReason = "identity_response_invalid"
		return observed
	}
	observed.ExecutorStatus = "responding"
	observed.ExecutorVersion = identity.Version
	observed.ExecutorInstanceID = identity.InstanceID
	if observed.AgentVersion != "source-unknown" && identity.Version != "source-unknown" {
		match := identity.Version == observed.AgentVersion
		observed.VersionMatch = &match
	}
	if s.cfg.InstanceID != "" && identity.InstanceID != "" {
		match := identity.InstanceID == s.cfg.InstanceID
		observed.InstanceMatch = &match
	}
	return observed
}
