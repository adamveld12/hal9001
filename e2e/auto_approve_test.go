package e2e

import (
	"strings"
	"testing"
)

// Approving a tool call with auto_approve turns on auto approval mode for its conversation: the next calls that are
// not sensitive run without an approval and are recorded as auto-approved, a sensitive call (a write to .git/) still
// asks, and after the mode is turned off the next call asks again.
func TestAutoApprovalModeOfAConversation(t *testing.T) {
	d, _ := sandboxDaemon(t, "always", "persistent", []step{
		mcp("c1", "shell", map[string]any{"command": "echo one"}),
		mcp("c2", "shell", map[string]any{"command": "echo two"}),
		mcp("c3", "fs_write", map[string]any{"path": "notes/a.txt", "expected_hash": "", "content": "hello"}),
		mcp("c4", "fs_write", map[string]any{"path": ".git/config", "expected_hash": "", "content": "x"}),
		mcp("c5", "shell", map[string]any{"command": "echo three"}),
	})
	runID := d.InjectRun("src", map[string]any{"id": "9"})

	first := d.WaitApproval("tool_call")
	if first.Conversation == nil {
		t.Fatalf("approval has no conversation: %+v", first)
	}
	conv := first.Conversation.ID
	conversationAuto := func() bool {
		var c struct {
			AutoApprove bool `json:"auto_approve"`
		}
		d.Get("/api/conversations/" + conv).Want(200).JSON(&c)
		return c.AutoApprove
	}
	if conversationAuto() {
		t.Fatal("auto mode is on before anyone chose it")
	}
	d.Decide(first.ID, true, map[string]any{"auto_approve": true})
	if !conversationAuto() {
		t.Fatal("approving with auto_approve did not turn the mode on")
	}

	// c2 and c3 run unasked; c4 is sensitive and waits.
	sensitive := d.WaitApproval("tool_call")
	if !strings.Contains(string(sensitive.PermissionRequest.RawInput), ".git/config") {
		t.Fatalf("the pending approval is not the .git write: %s", sensitive.PermissionRequest.RawInput)
	}
	if n := len(d.Approvals("")); n != 2 {
		t.Errorf("approvals = %d, want 2 (c1 and c4): c2 and c3 must not ask", n)
	}
	var auto int
	for _, p := range d.Permissions(sensitive.AgentRunID) {
		if p.MatchedRule == "hal:auto-mode" && p.DecidedBy == "policy" && p.Decision == "allow" && strings.HasPrefix(p.Reason, "auto-approved (auto mode)") {
			auto++
		}
	}
	if auto != 2 {
		t.Errorf("auto-approved records = %d, want 2: %+v", auto, d.Permissions(sensitive.AgentRunID))
	}

	d.Delete("/api/conversations/" + conv + "/auto-approve").Want(200)
	if conversationAuto() {
		t.Fatal("the mode is still on after turning it off")
	}
	d.Decide(sensitive.ID, true, nil)
	last := d.WaitApproval("tool_call") // c5 asks again
	if !strings.Contains(string(last.PermissionRequest.RawInput), "echo three") {
		t.Fatalf("the pending approval is not c5: %s", last.PermissionRequest.RawInput)
	}
	d.Decide(last.ID, true, nil)
	d.WaitRun(runID, "succeeded")
}

// auto_approve belongs to tool_call approvals; on any other approval it is a 422.
func TestAutoApproveOnAProposalIsRejected(t *testing.T) {
	d := newDaemon(t)
	d.IdleSensor("src")
	d.Prompt("p", "none", "Review {{.input.id}}")
	d.Runtime("fake", proposalScript(true))
	d.Flow("f", approvalFlow("proposal", ""))
	d.Start()
	d.InjectRun("src", map[string]any{"id": "1"})
	ap := d.WaitApproval("proposal")
	d.Post("/api/approvals/"+ap.ID+"/approve", map[string]any{"auto_approve": true}).Want(422)
	if got := d.Approvals("pending"); len(got) != 1 {
		t.Errorf("the rejected request decided the approval: %+v", got)
	}
}
