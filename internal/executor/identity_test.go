package executor

import (
	"context"
	"encoding/json"
	"github.com/ach1992/ai-server-agent/internal/config"
	"testing"
)

func TestExecutorIdentityPrivateAuthenticatedIPC(t *testing.T) {
	s := &Server{token: "fixture-token", buildVersion: "fixture-build", cfg: config.Config{InstanceID: "fixture-instance"}}
	denied := s.dispatchContext(context.Background(), Request{Action: "executor_identity", Token: "wrong-token"})
	if denied.OK || denied.Output != "" || denied.Error != "unauthorized" {
		t.Fatalf("unauthenticated identity disclosure: %+v", denied)
	}
	got := s.dispatchContext(context.Background(), Request{Action: "executor_identity", Token: "fixture-token"})
	var identity ProcessIdentity
	if err := json.Unmarshal([]byte(got.Output), &identity); err != nil || !got.OK || identity.Version != "fixture-build" || identity.InstanceID != "fixture-instance" {
		t.Fatalf("running identity response: %+v, %v", got, err)
	}
}
