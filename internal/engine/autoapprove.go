package engine

import (
	"context"
	"fmt"

	"hal9001/internal/core"
	"hal9001/internal/store"
	"hal9001/internal/tools"
)

// AutoApproveRule is the matched rule of a permission request that auto approval mode allowed (decided by policy).
const AutoApproveRule = "hal:auto-mode"

// AutoApprove reports whether the conversation is in auto approval mode: its tool calls that are not sensitive are
// approved without asking (see tools.Classify). The mode is kept in memory, so a restart turns it off.
func (e *Engine) AutoApprove(conversationID string) bool {
	e.autoMu.Lock()
	defer e.autoMu.Unlock()
	_, on := e.autoConv[conversationID]
	return on
}

// SetAutoApprove turns the conversation's auto approval mode on or off.
func (e *Engine) SetAutoApprove(conversationID string, on bool) {
	e.autoMu.Lock()
	defer e.autoMu.Unlock()
	if !on {
		delete(e.autoConv, conversationID)
		return
	}
	if e.autoConv == nil {
		e.autoConv = map[string]struct{}{}
	}
	e.autoConv[conversationID] = struct{}{}
}

// runConversation is the id of the conversation an agent run belongs to, the id its approvals carry.
func (e *Engine) runConversation(ctx context.Context, runID string) (string, error) {
	ar, err := e.st.GetAgentRun(ctx, runID)
	if err != nil {
		return "", fmt.Errorf("agent run of the call: %w", err)
	}
	if ar.AssistSessionID != "" {
		return ar.AssistSessionID, nil
	}
	return e.conversationRoot(ctx, ar)
}

// autoApproved records req as allowed by auto approval mode when its conversation is in that mode and the call is not
// sensitive. ok is false when the call must be put to the user.
func (h halToolHost) autoApproved(ctx context.Context, req tools.ApprovalRequest, p *store.PermissionRequest) (ok bool, err error) {
	e := h.e
	if req.Sensitive {
		return false, nil
	}
	conv, err := e.runConversation(ctx, req.RunID)
	if err != nil || !e.AutoApprove(conv) {
		return false, err
	}
	now := e.st.Now()
	p.Decision, p.DecidedBy, p.DecidedAt, p.MatchedRule = store.PermAllow, store.DecidedByPolicy, &now, AutoApproveRule
	p.Reason = "auto-approved (auto mode): " + req.Reason
	if err := e.st.CreatePermissionRequest(context.WithoutCancel(ctx), p); err != nil {
		return false, err
	}
	return true, nil
}

// checkAutoApprove refuses auto_approve on anything but a tool_call approval.
func checkAutoApprove(ap *store.Approval, d core.ApprovalDecision) error {
	if d.AutoApprove && (ap.Type != store.ApprovalToolCall || !d.Approve) {
		return fmt.Errorf("%w: auto_approve applies to approving tool_call approvals", core.ErrInvalidState)
	}
	return nil
}
