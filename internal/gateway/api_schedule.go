// api_schedule.go — REST API handlers for schedules, manual triggers, replay and monitors.
// Split from api.go; behavior unchanged.
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/runtime"
	"github.com/soulacy/soulacy/internal/scheduler"
	"github.com/soulacy/soulacy/pkg/agent"
	"github.com/soulacy/soulacy/pkg/message"
)

func (s *Server) handleListSchedule(c *fiber.Ctx) error {
	return c.JSON(fiber.Map{"schedule": s.scheduler.Entries()})
}

func isGenieOwnedMonitor(def *agent.Definition) bool {
	return def != nil && def.Labels["soulacy.owner"] == runtime.GenieAgentID && def.Labels["soulacy.kind"] == "monitor"
}

func (s *Server) handlePauseGenieMonitor(c *fiber.Ctx) error {
	id := strings.TrimSpace(c.Params("id"))
	def := s.loader.Get(id)
	if !isGenieOwnedMonitor(def) {
		return s.errMsg(c, fiber.StatusForbidden, "only Genie-owned monitors can be managed through this endpoint")
	}
	def.Enabled = false
	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	if err := s.loader.Upsert(dir, def); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.scheduler.DeregisterAgent(id)
	s.recordAdminAudit(c, "schedule.pause", "agent", id, "ok", nil)
	return c.JSON(fiber.Map{"ok": true, "id": id, "status": "paused"})
}

func (s *Server) handleCancelGenieMonitor(c *fiber.Ctx) error {
	id := strings.TrimSpace(c.Params("id"))
	if !isGenieOwnedMonitor(s.loader.Get(id)) {
		return s.errMsg(c, fiber.StatusForbidden, "only Genie-owned monitors can be managed through this endpoint")
	}
	s.scheduler.DeregisterAgent(id)
	if err := s.loader.Delete(id); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.recordAdminAudit(c, "schedule.cancel", "agent", id, "ok", nil)
	return c.SendStatus(fiber.StatusNoContent)
}

func (s *Server) handleManualTrigger(c *fiber.Ctx) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	def := s.loader.Get(id)
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}

	// Block concurrent runs: if this agent is already executing (manual or
	// scheduled), refuse rather than running it twice.
	if !s.scheduler.TryStartRun(id) {
		return s.errMsg(c, fiber.StatusConflict, "agent is already running")
	}
	defer s.scheduler.FinishRun(id)

	sessionID := fmt.Sprintf("manual-%s-%d", id, time.Now().UnixNano())
	msg := message.Message{
		ID:        uuid.New().String(),
		SessionID: sessionID,
		AgentID:   id,
		Channel:   "http",
		ThreadID:  "manual-trigger",
		UserID:    "manual-trigger",
		Username:  "manual-trigger",
		Role:      message.RoleUser,
		Parts:     message.Text("__trigger:manual__"),
		CreatedAt: time.Now().UTC(),
	}

	runStart := time.Now()
	s.log.Info("manual trigger started",
		zap.String("agent", id),
		zap.String("session", sessionID),
		zap.String("llm_provider", def.LLM.Provider),
		zap.String("llm_model", def.LLM.Model),
	)

	// Decouple client connection drop from background execution. Use the
	// agent's run_timeout — long-running tools (e.g. NotebookLM audio gen)
	// would blow the old 120s ceiling.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), s.resolveRunTimeout(def))
	defer cancel()
	ctx = withRequestPrincipal(c, ctx)

	reply, err := s.engine.Handle(ctx, msg)
	elapsed := time.Since(runStart).Round(time.Millisecond)
	if err != nil {
		s.log.Error("manual trigger failed",
			zap.String("agent", id),
			zap.String("session", sessionID),
			zap.Duration("elapsed", elapsed),
			zap.Error(err),
		)
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	replyText := ""
	for _, p := range reply.Parts {
		if p.Type == message.ContentText && p.Text != "" {
			replyText = p.Text
			break
		}
	}
	s.log.Info("manual trigger completed",
		zap.String("agent", id),
		zap.String("session", sessionID),
		zap.Duration("elapsed", elapsed),
		zap.Int("reply_len", len(replyText)),
		zap.String("reply_preview", func() string {
			if len(replyText) > 120 {
				return replyText[:120] + "…"
			}
			return replyText
		}()),
	)

	// Publish to the configured output channel too, so a manual "Run" of a
	// scheduled agent tests the WHOLE path (not just the GUI preview) and the
	// result actually reaches Telegram/Slack/etc. Gated to agents that declare a
	// cron trigger or a resolvable output target so we never spam a channel from
	// an ad-hoc run of a plain chat agent.
	delivered := false
	if s.scheduler != nil && strings.TrimSpace(replyText) != "" &&
		(def.AppearsOn(agent.SurfaceSchedule) || s.scheduler.HasScheduledOutputTarget(def)) {
		s.scheduler.DeliverScheduledReply(ctx, def, msg, replyText, "manual", reply.Metadata)
		delivered = s.scheduler.HasScheduledOutputTarget(def)
	}
	return c.JSON(fiber.Map{"result": replyText, "delivered": delivered})
}

func (s *Server) handleReplayAgentRun(c *fiber.Ctx) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	def := s.loader.Get(id)
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	if s.actions == nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "action logging disabled")
	}
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	req.SessionID = strings.TrimSpace(req.SessionID)
	if req.SessionID == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "session_id is required")
	}

	events, err := s.actions.Tail(id, 5000)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	orig, found, err := replaySourceMessage(events, id, req.SessionID)
	if err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if !found {
		return s.errMsg(c, fiber.StatusNotFound, "message.in event not found for session")
	}

	if !s.scheduler.TryStartRun(id) {
		return s.errMsg(c, fiber.StatusConflict, "agent is already running")
	}
	defer s.scheduler.FinishRun(id)

	replaySession := fmt.Sprintf("replay-%s-%s", req.SessionID, uuid.NewString()[:8])
	msg := orig
	msg.ID = uuid.NewString()
	msg.SessionID = replaySession
	msg.AgentID = id
	msg.Channel = "http"
	msg.ThreadID = "replay:" + req.SessionID
	if msg.UserID == "" {
		msg.UserID = "replay"
	}
	if msg.Username == "" {
		msg.Username = "replay"
	}
	msg.Role = message.RoleUser
	msg.CreatedAt = time.Now().UTC()
	if msg.Metadata == nil {
		msg.Metadata = map[string]string{}
	}
	msg.Metadata["trigger"] = "replay"
	msg.Metadata["replay_from_session"] = req.SessionID
	msg.Metadata["replay_from_channel"] = orig.Channel

	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), s.resolveRunTimeout(def))
	defer cancel()
	ctx = withRequestPrincipal(c, ctx)

	reply, err := s.engine.Handle(ctx, msg)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	replyText := ""
	for _, p := range reply.Parts {
		if p.Type == message.ContentText && p.Text != "" {
			replyText = p.Text
			break
		}
	}
	return c.JSON(fiber.Map{
		"agent_id":            id,
		"source_session_id":   req.SessionID,
		"replay_session_id":   replaySession,
		"source_channel":      orig.Channel,
		"source_message_id":   orig.ID,
		"replayed_as_channel": msg.Channel,
		"result":              replyText,
	})
}

func replaySourceMessage(events []message.Event, agentID, sessionID string) (message.Message, bool, error) {
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type != "message.in" || ev.AgentID != agentID || ev.SessionID != sessionID {
			continue
		}
		var msg message.Message
		data, err := json.Marshal(ev.Payload)
		if err != nil {
			return message.Message{}, false, fmt.Errorf("marshal source payload: %w", err)
		}
		if err := json.Unmarshal(data, &msg); err != nil {
			return message.Message{}, false, fmt.Errorf("parse source message: %w", err)
		}
		if msg.AgentID == "" {
			msg.AgentID = agentID
		}
		if msg.SessionID == "" {
			msg.SessionID = sessionID
		}
		return msg, true, nil
	}
	return message.Message{}, false, nil
}

func (s *Server) handleTestScheduledOutput(c *fiber.Ctx) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	def := s.loader.Get(id)
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	if def.Schedule == nil || def.Schedule.Output == nil {
		return s.errMsg(c, fiber.StatusBadRequest, "agent has no schedule.output configured")
	}
	outCfg := def.Schedule.Output
	channelID := strings.TrimSpace(outCfg.Channel)
	to := strings.TrimSpace(outCfg.To)
	if channelID == "" || to == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "schedule.output requires both channel and destination")
	}
	if s.channels == nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "channel registry is unavailable")
	}
	statuses := s.channels.Statuses()
	st, ok := statuses[channelID]
	if !ok {
		return s.errMsg(c, fiber.StatusBadRequest, "scheduled output channel is not registered: "+channelID)
	}
	if !st.Connected {
		detail := strings.TrimSpace(st.Detail)
		if detail == "" {
			detail = "adapter is offline"
		}
		return s.errMsg(c, fiber.StatusBadGateway, "scheduled output channel is not connected: "+detail)
	}

	replyText := fmt.Sprintf("Soulacy scheduled-output test for %s at %s.", def.ID, time.Now().UTC().Format(time.RFC3339))
	text := scheduler.RenderScheduledOutput(outCfg.Template, def, replyText, "test_output")
	msg := message.Message{
		ID:        uuid.New().String(),
		SessionID: fmt.Sprintf("test-output-%s-%d", def.ID, time.Now().UnixNano()),
		AgentID:   def.ID,
		Channel:   channelID,
		ThreadID:  to,
		UserID:    "schedule-test",
		Username:  "schedule-test",
		Role:      message.RoleAssistant,
		Parts:     message.Text(text),
		Metadata: map[string]string{
			"trigger":  "test_output",
			"bot_name": outCfg.BotName,
		},
		CreatedAt: time.Now().UTC(),
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.UserContext()), 20*time.Second)
	defer cancel()
	if err := s.channels.Send(ctx, msg); err != nil {
		s.log.Warn("scheduled output test failed",
			zap.String("agent", def.ID),
			zap.String("channel", channelID),
			zap.String("to", to),
			zap.String("bot_name", outCfg.BotName),
			zap.Error(err))
		return s.errJSON(c, fiber.StatusBadGateway, err)
	}
	s.log.Info("scheduled output test sent",
		zap.String("agent", def.ID),
		zap.String("channel", channelID),
		zap.String("to", to),
		zap.String("bot_name", outCfg.BotName))
	return c.JSON(fiber.Map{
		"ok":       true,
		"agent_id": def.ID,
		"channel":  channelID,
		"to":       to,
		"message":  text,
	})
}

// resolveRunTimeout returns the max wall-clock duration for one agent run.
// Honors agent.RunTimeout (Go duration string) when set, else falls back to
// the shared generous runtime default.
func resolveRunTimeout(def *agent.Definition) time.Duration {
	return def.ResolvedRunTimeout(agent.DefaultRunTimeout)
}

func (s *Server) resolveRunTimeout(def *agent.Definition) time.Duration {
	fallback := agent.DefaultRunTimeout
	if s != nil && s.cfg != nil {
		fallback = agent.ParseExecutionTimeout(s.cfg.Runtime.Timeouts.Run, fallback)
	}
	return def.ResolvedRunTimeout(fallback)
}

// handleScheduleStatus returns live run state for polling by the GUI:
//   - running:   agentID → ISO start time for agents currently executing
//   - next:      agentID → ISO next scheduled fire time (enabled cron agents)
//   - backfills: agentID → {missed_at, replayed_at, cron, window, late_by} for
//     the most recent startup catch-up since the process started
//
// The `backfills` map exists so the Schedule page can render "Auto-replayed
// on ..." beside an agent whose gateway missed one of its scheduled fires —
// otherwise a boot-time backfill is invisible to the operator, which is
// exactly the E4 (Cohort E — Schedule failure handling) gap.
func (s *Server) handleScheduleStatus(c *fiber.Ctx) error {
	running := s.scheduler.RunningSnapshot()
	runningOut := make(fiber.Map, len(running))
	for id, t := range running {
		runningOut[id] = t.UTC()
	}

	next := fiber.Map{}
	for _, e := range s.scheduler.Entries() {
		if !e.Next.IsZero() {
			next[e.AgentID] = e.Next.UTC()
		}
	}

	backfillsOut := fiber.Map{}
	for id, b := range s.scheduler.LastBackfillsSnapshot() {
		backfillsOut[id] = fiber.Map{
			"missed_at":   b.MissedAt,
			"replayed_at": b.ReplayedAt,
			"cron":        b.Cron,
			"window":      b.Window,
			"late_by":     b.LateBy,
		}
	}
	return c.JSON(fiber.Map{"running": runningOut, "next": next, "backfills": backfillsOut})
}
