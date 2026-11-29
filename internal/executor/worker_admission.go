package executor

import (
	"context"
	"errors"
	"time"
)

// The active slot is still the only permission to execute. A bounded number
// of authenticated ordinary worker requests can wait for an existing slot;
// no subprocess, additional execution capacity or automatic retry is created.
// The per-call wait is independent of queue size and obeys the parent deadline.
func (l *runLimiter) acquireWorker(ctx context.Context, wait time.Duration) (func(), string) {
	if ctx.Err() != nil {
		return nil, "request_canceled"
	}
	if release, ok := l.acquire(false); ok {
		// A cancellation racing the grant must return the slot before dispatch.
		if ctx.Err() != nil {
			release()
			return nil, "request_canceled"
		}
		return release, ""
	}
	if wait <= 0 {
		return nil, "wait_disabled"
	}
	select {
	case l.workerWaiters <- struct{}{}:
	default:
		return nil, "wait_queue_full"
	}
	defer func() { <-l.workerWaiters }()
	waitCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	select {
	case l.worker <- struct{}{}:
		if waitCtx.Err() == nil {
			l.workerWaited.Add(1)
			return func() { <-l.worker }, ""
		}
		// Deadline/cancellation and slot availability can both become ready.
		<-l.worker
	case <-waitCtx.Done():
	}
	if ctx.Err() != nil {
		return nil, "request_canceled"
	}
	return nil, "wait_expired"
}

func (s *Server) admitWorker(ctx context.Context) (func(), *Response) {
	started := time.Now()
	wait := time.Duration(s.cfg.EffectiveRuntime().WorkerAdmissionWaitSeconds) * time.Second
	release, reason := s.runs.acquireWorker(ctx, wait)
	if reason == "" {
		return release, nil
	}
	resp := runCapacityResponse(false)
	resp.AdmissionReason = reason
	resp.AdmissionWaitMS = time.Since(started).Milliseconds()
	resp.DurationMS = resp.AdmissionWaitMS
	resp.OperatorHint = "The worker operation did not start. Retry only if it is still intended; use runtime_list to inspect capacity and start_job for long-running commands."
	if reason == "request_canceled" {
		resp.Error = "worker request canceled before execution admission"
		resp.ReasonCode = "admission_canceled"
		resp.ErrorCode = "admission_canceled"
		resp.ErrorClass = "context"
		resp.Status = "not_started"
		resp.Retryable = false
		resp.TimedOut = errors.Is(ctx.Err(), context.DeadlineExceeded)
	} else if s.runs != nil {
		s.runs.workerBusy.Add(1)
	}
	return nil, &resp
}
