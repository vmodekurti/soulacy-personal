// api_actions_memory.go — REST API handlers for agent actions and memory.
// Split from api.go; behavior unchanged.
package gateway

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/gofiber/fiber/v2"

	"github.com/soulacy/soulacy/pkg/message"
)

// handleAgentActions returns recent events from the agent's action log.
//
// The action log is an append-only record of every event the engine emits for
// an agent: message.in, message.out, tool.call, tool.result, error, etc.
// This handler tails the log and optionally filters it.
//
// Query params:
//
//	limit (int, default 500)  — maximum number of events to return (most recent)
//	types (string, optional)  — comma-separated allowlist of event types.
//	                            When supplied, only events whose Type field
//	                            appears in the list are returned. Example:
//	                            "message.in,message.out,error" returns only
//	                            conversation turns and failures, omitting the
//	                            verbose tool.call / tool.result lines that
//	                            inflate the History view payload. When omitted,
//	                            all event types are returned.
func (s *Server) handleAgentActions(c *fiber.Ctx) error {
	id := c.Params("id")
	if s.actions == nil {
		return c.JSON(fiber.Map{"agent_id": id, "path": "", "events": []message.Event{}, "note": "action logging disabled"})
	}
	limit := c.QueryInt("limit", 500)

	// Optional event-type filter — callers like the History panel only need a
	// subset (message.in,message.out,error,tool.result). Filtering must happen
	// DURING the tail: otherwise verbose tool.log lines from a few recent runs
	// consume the whole window and older runs' boundary events fall off, so those
	// runs vanish from the History panel. When the backend supports it, ask it to
	// count only the allowed types toward the limit.
	allowed := map[string]bool{}
	if typesParam := c.Query("types", ""); typesParam != "" {
		for _, t := range strings.Split(typesParam, ",") {
			if t = strings.TrimSpace(t); t != "" {
				allowed[t] = true
			}
		}
	}

	var events []message.Event
	var err error
	if c.QueryBool("durable", false) {
		if qf, ok := s.actions.(interface {
			QueryFiltered(string, int, map[string]bool) ([]message.Event, error)
		}); ok {
			events, err = qf.QueryFiltered(id, limit, allowed)
		}
	}
	if events == nil && err == nil {
		if tf, ok := s.actions.(interface {
			TailFiltered(string, int, map[string]bool) ([]message.Event, error)
		}); ok && len(allowed) > 0 {
			events, err = tf.TailFiltered(id, limit, allowed)
		} else {
			events, err = s.actions.Tail(id, limit)
		}
	}
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	// Fallback post-filter for backends without TailFiltered (keeps behaviour
	// correct even if the tail returned mixed types).
	if len(allowed) > 0 {
		filtered := events[:0]
		for _, ev := range events {
			if allowed[ev.Type] {
				filtered = append(filtered, ev)
			}
		}
		events = filtered
	}
	for i := range events {
		events[i].Payload = compactActionPayload(events[i].Payload, 64*1024)
	}

	return c.JSON(fiber.Map{
		"agent_id": id,
		"path":     s.actions.EventFilePath(id),
		"events":   events,
		"count":    len(events),
	})
}

func compactActionPayload(payload any, maxBytes int) any {
	if maxBytes <= 0 {
		maxBytes = 64 * 1024
	}
	b, err := json.Marshal(payload)
	if err != nil || len(b) <= maxBytes {
		return payload
	}
	return fiber.Map{
		"truncated": true,
		"bytes":     len(b),
		"preview":   compactPayloadPreview(payload, 1200),
	}
}

func compactPayloadPreview(payload any, max int) string {
	if max <= 0 {
		max = 1200
	}
	var s string
	switch v := payload.(type) {
	case string:
		s = v
	default:
		b, err := json.Marshal(payload)
		if err != nil {
			s = fmt.Sprint(payload)
		} else {
			s = string(b)
		}
	}
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + "..."
}

// --- Memory ---

func (s *Server) handleListMemory(c *fiber.Ctx) error {
	agentID := c.Params("agent_id")
	query := c.Query("q", "")

	var entries interface{}
	var err error
	if query != "" {
		entries, err = s.engine.MemorySearch(agentID, query, 200)
	} else {
		entries, err = s.engine.MemoryList(agentID, 200)
	}
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	return c.JSON(fiber.Map{"entries": entries})
}

func (s *Server) handleDeleteMemorySession(c *fiber.Ctx) error {
	sessionID := c.Params("session_id")
	if err := s.engine.MemoryPurgeSession(sessionID); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	return c.JSON(fiber.Map{"message": "session memory purged", "session_id": sessionID})
}

// --- Providers ---
