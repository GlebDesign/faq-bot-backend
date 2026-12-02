package jobs

import "testing"

func TestResultFence(t *testing.T) {
	id := Identity{JobID: "job", OperationID: "operation", AccountID: "company-a", AgentID: "agent-a",
		Kind: "document.index", ResourceID: "doc", Version: 1, KnowledgeRevision: 1, Attempt: 2}
	current := Resource{AccountID: id.AccountID, AgentID: id.AgentID, ID: id.ResourceID,
		CurrentJobID: id.JobID, Version: id.Version, KnowledgeRevision: id.KnowledgeRevision, Status: "processing"}
	for _, tc := range []struct {
		name, status, account, agent string
		attempt                      int64
		want                         string
	}{
		{"apply", "processing", "company-a", "agent-a", 2, "apply"},
		{"duplicate", "completed", "company-a", "agent-a", 2, "duplicate"},
		{"old-attempt", "processing", "company-a", "agent-a", 1, "stale"},
		{"other-company", "processing", "company-b", "agent-a", 2, "reject"},
		{"other-agent", "processing", "company-a", "agent-b", 2, "reject"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := Record{Identity: id, Status: "completed"}
			res.AccountID, res.AgentID, res.Attempt = tc.account, tc.agent, tc.attempt
			if got := DecideResult(Record{Identity: id, Status: tc.status}, current, res); got != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestPendingResourceDefersResult(t *testing.T) {
	for _, kind := range []string{"document.index", "coverage.run"} {
		id := Identity{JobID: "job", OperationID: "operation", AccountID: "account", AgentID: "agent",
			Kind: kind, ResourceID: "resource", Version: 1, KnowledgeRevision: 1, Attempt: 1}
		current := Resource{AccountID: id.AccountID, AgentID: id.AgentID, ID: id.ResourceID,
			CurrentJobID: id.JobID, Version: id.Version, KnowledgeRevision: id.KnowledgeRevision, Status: "pending"}
		if got := DecideResult(Record{Identity: id, Status: "queued"}, current, Record{Identity: id, Status: "completed"}); got != "defer" {
			t.Errorf("%s: got %s, want defer", kind, got)
		}
	}
}
