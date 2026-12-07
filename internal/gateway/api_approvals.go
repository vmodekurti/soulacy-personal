// api_approvals.go — REST API handlers for tool-call approvals.
// Split from api.go; behavior unchanged.
package gateway

import (
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/soulacy/soulacy/internal/policy"
	"github.com/soulacy/soulacy/pkg/message"
)

// handleToolConfirm resolves a pending tool-confirmation request.
// The client POSTs here after the user approves or denies a "tool_confirm" SSE event.
//
//	POST /api/v1/chat/confirm
//	{"call_id": "<id>", "approved": true}
func (s *Server) handleToolConfirm(c *fiber.Ctx) error {
	var req struct {
		CallID   string `json:"call_id"`
		Approved bool   `json:"approved"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if req.CallID == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "call_id is required")
	}
	// Capture the pending request's context (tool/agent/session) before it is
	// resolved and removed, so we can record who approved what.
	var tool, agentID, sessionID string
	principal, _, admin := authenticatedPrincipal(c)
	for _, p := range s.engine.Broker().ListForPrincipal(principal, admin) {
		if p.CallID == req.CallID {
			tool, agentID, sessionID = p.Tool, p.AgentID, p.SessionID
			break
		}
	}
	if !s.engine.Broker().ResolveForPrincipal(req.CallID, req.Approved, principal, admin) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": "call_id not found — it may have already timed out or been resolved",
		})
	}
	s.recordApproval(agentID, sessionID, tool, req.CallID, req.Approved, approverIdentity(c))
	return c.JSON(fiber.Map{"ok": true})
}

// approverIdentity resolves who made an approval decision. This system uses a
// single API key rather than per-user identity, so we record the client-provided
// name when given, else the calling device by IP — the meaningful granularity of
// "who approved what" available here.
func approverIdentity(c *fiber.Ctx) string {
	principal, authenticated, _ := authenticatedPrincipal(c)
	if authenticated && principal != "" {
		return principal
	}
	return "authenticated-unknown"
}

// recordApproval writes an approval/denial to the durable action log so the
// Activity view can show who approved what, at which risk tier.
func (s *Server) recordApproval(agentID, sessionID, tool, callID string, approved bool, approver string) {
	if s.actions == nil {
		return
	}
	s.actions.Append(message.Event{
		Type:      "tool.approval",
		AgentID:   agentID,
		SessionID: sessionID,
		Payload: map[string]any{
			"call_id":  callID,
			"tool":     tool,
			"approved": approved,
			"approver": approver,
			"risk":     policy.RiskTierOf(tool).String(),
		},
		Timestamp: time.Now().UTC(),
	})
}

// --- Channels ---
