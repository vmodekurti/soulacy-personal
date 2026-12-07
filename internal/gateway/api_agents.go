// api_agents.go — REST API handlers for agents: CRUD, YAML, versions, capability audit.
// Split from api.go; behavior unchanged.
package gateway

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"
	"gopkg.in/yaml.v3"

	"github.com/soulacy/soulacy/internal/agentvalidate"
	"github.com/soulacy/soulacy/internal/channels"
	"github.com/soulacy/soulacy/internal/runtime"
	"github.com/soulacy/soulacy/internal/tier"
	"github.com/soulacy/soulacy/pkg/agent"
	"github.com/soulacy/soulacy/pkg/message"
)

func (s *Server) handleListAgents(c *fiber.Ctx) error {
	defs := s.loader.All()
	// Interface-aware design (Stories #11/#12): surface where each agent should
	// appear so clients (the Chat picker, channel routers) can filter — e.g.
	// hide cron-only agents from Chat. Computed, not stored, so it stays correct
	// for older agents that predate the Surfaces field.
	meta := make(map[string]fiber.Map, len(defs))
	for _, d := range defs {
		if d == nil {
			continue
		}
		entry := fiber.Map{
			"surfaces":      d.EffectiveSurfaces(),
			"chat_eligible": d.AppearsOnChat(),
		}
		// Why this agent is switched off, when boot validation switched it
		// off. Without it the dashboard shows "disabled" and the user has no
		// way to learn that a model is missing, let alone which one.
		if !d.Enabled {
			if reason, ok := s.disabledReasons.Load(d.ID); ok {
				entry["disabled_reason"] = reason
			}
		}
		meta[d.ID] = entry
	}
	// Optional ?surface=chat filter returns only agents that appear there.
	if surface := strings.TrimSpace(c.Query("surface")); surface != "" {
		filtered := make([]*agent.Definition, 0, len(defs))
		for _, d := range defs {
			if d != nil && d.AppearsOn(surface) {
				filtered = append(filtered, d)
			}
		}
		defs = filtered
	}
	return c.JSON(fiber.Map{"agents": defs, "count": len(defs), "interfaces": meta})
}

func (s *Server) handleGetAgent(c *fiber.Ctx) error {
	def := s.loader.Get(c.Params("id"))
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	return c.JSON(def)
}

// handleGetAgentYAML returns the raw SOUL.yaml text for one agent so the GUI can
// show it in an editor for hand fixes (syntax, template references, fields the
// form doesn't expose). It reads the exact on-disk file when available, and
// falls back to marshalling the in-memory Definition (e.g. a built-in agent with
// no source file) so the endpoint always returns something editable.
func (s *Server) handleGetAgentYAML(c *fiber.Ctx) error {
	id := c.Params("id")
	def := s.loader.Get(id)
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	var (
		raw  []byte
		path = def.SourcePath
		err  error
	)
	if path != "" {
		raw, err = os.ReadFile(path)
	}
	if path == "" || err != nil {
		// No file on disk (or unreadable): serialize the live definition instead.
		raw, err = yaml.Marshal(def)
		if err != nil {
			return s.errJSON(c, fiber.StatusInternalServerError, err)
		}
		path = ""
	}
	return c.JSON(fiber.Map{"id": def.ID, "path": path, "yaml": string(raw)})
}

// handleUpdateAgentYAML accepts edited SOUL.yaml text, parses + validates it, and
// (on success) writes it back via the loader. YAML syntax or structural errors
// are returned as 400s with the parser/validator message so the user can fix
// them in the editor — nothing is written to disk unless the YAML is valid.
func (s *Server) handleUpdateAgentYAML(c *fiber.Ctx) error {
	id := c.Params("id")
	existing := s.loader.Get(id)
	if existing == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}

	body := c.Body()
	if len(strings.TrimSpace(string(body))) == 0 {
		return s.errMsg(c, fiber.StatusBadRequest, "YAML body is empty")
	}

	// Parse leniently — matching the loader, which tolerates unknown fields (it
	// only warns on them) so editing a SOUL.yaml that carries extra keys doesn't
	// get rejected. A real syntax error still fails here and is reported back.
	var def agent.Definition
	if err := yaml.Unmarshal(body, &def); err != nil {
		return s.errMsg(c, fiber.StatusBadRequest, "YAML error: "+err.Error())
	}

	// The id is part of the resource path and the on-disk folder; a raw edit must
	// not move the agent. Carry over the non-serialized bookkeeping fields.
	def.ID = id
	def.SourcePath = existing.SourcePath
	def.LoadedAt = existing.LoadedAt

	// Protected system agents keep their required invariants regardless of edits,
	// mirroring handleUpdateAgent, so a raw edit can't brick the system agent.
	if isProtectedSystemAgent(id) {
		def.Enabled = true
		def.SystemTools = true
		def.Channels = []string{"http"}
		if len(def.ConfirmTools) == 0 {
			def.ConfirmTools = existing.ConfirmTools
		}
	}

	// Structural validation (same checks as POST /agents/validate). Blocking
	// errors are returned so the user can fix them; the report also rides along
	// on success so the UI can surface non-blocking warnings.
	report := agentvalidate.Definition(&def, "", s.agentValidationOptions(c.Context()), agentvalidate.Report{})
	if report.Errors > 0 {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error":      "validation failed",
			"validation": report,
		})
	}

	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	// See handleUpdateAgent for the ack-gate rationale — raw YAML saves take
	// the same audit path so a text edit can't sneak past the modal.
	peek := s.computeAgentCapabilityAudit(existing, &def)
	if peek.RequiresAck && !hasCapabilityAck(c) {
		return s.respondCapabilityAckRequired(c, peek)
	}
	if err := s.loader.Upsert(dir, &def); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	audit := s.auditAgentCapabilityChange(existing, &def)

	// Re-register schedule, mirroring handleUpdateAgent.
	s.scheduler.DeregisterAgent(id)
	if err := s.scheduler.RegisterAgent(&def); err != nil {
		s.log.Warn("scheduler re-registration failed", zap.String("agent", id), zap.Error(err))
	}

	if def.HasCapability("system") {
		c.Set("X-Soulacy-Warning", "WARNING: This agent has been granted 'system' capabilities. It has raw access to shell execution and file writing. Ensure you fully trust the agent's prompt to avoid local machine compromise.")
	}

	return c.JSON(fiber.Map{"agent": &def, "validation": report, "capability_audit": audit})
}

func (s *Server) handleListAgentVersions(c *fiber.Ctx) error {
	id := c.Params("id")
	if s.loader.Get(id) == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	versions, err := s.loader.AgentVersions(id)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	return c.JSON(fiber.Map{"agent_id": id, "versions": versions, "count": len(versions)})
}

func (s *Server) handleGetAgentVersion(c *fiber.Ctx) error {
	id := c.Params("id")
	if s.loader.Get(id) == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	data, version, err := s.loader.ReadAgentVersion(id, c.Params("version"))
	if err != nil {
		return s.errJSON(c, fiber.StatusNotFound, err)
	}
	return c.JSON(fiber.Map{"agent_id": id, "version": version, "yaml": string(data)})
}

func (s *Server) handleRollbackAgent(c *fiber.Ctx) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	if s.loader.Get(id) == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	var req struct {
		Version string `json:"version"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if strings.TrimSpace(req.Version) == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "version is required")
	}
	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	def, version, err := s.loader.RestoreAgentVersion(dir, id, req.Version)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.scheduler.DeregisterAgent(id)
	if err := s.scheduler.RegisterAgent(def); err != nil {
		s.log.Warn("scheduler re-registration failed", zap.String("agent", id), zap.Error(err))
	}
	return c.JSON(fiber.Map{"agent": def, "restored_version": version})
}

// handleGetAgentTier returns the capability tier for an agent plus the
// reasons that produced it. Companion to the `sy agent tier` CLI and a
// future GUI badge — see docs/CHANNEL_DESIGN.md Q1 and the implementation
// in internal/tier. The endpoint is RBAC-gated under agents:read so the
// same audience that can view an agent can see its tier.
//
// Response shape:
//
//	{ "agent_id": "system", "tier": "privileged",
//	  "reasons": ["system_tools: true (OS-level shell access)", ...] }
func (s *Server) handleGetAgentTier(c *fiber.Ctx) error {
	id := c.Params("id")
	def := s.loader.Get(id)
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	exp := tier.Explain(def, s.loader.Get)
	return c.JSON(fiber.Map{
		"agent_id": def.ID,
		"tier":     exp.Tier.String(),
		"reasons":  exp.Reasons,
	})
}

func (s *Server) handleValidateAgent(c *fiber.Ctx) error {
	var def agent.Definition
	if err := c.BodyParser(&def); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	report := agentvalidate.Definition(&def, "", s.agentValidationOptions(c.Context()), agentvalidate.Report{})
	return c.JSON(report)
}

func (s *Server) handleCreateAgent(c *fiber.Ctx) error {
	def := agent.Definition{Enabled: true}
	if err := c.BodyParser(&def); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if def.ID == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "id is required")
	}
	if isProtectedSystemAgent(def.ID) {
		return protectedSystemAgentResponse(c)
	}

	// Default LLM to configured provider
	if def.LLM.Provider == "" {
		def.LLM.Provider = s.cfg.LLM.DefaultProvider
	}

	// Write to first agent dir
	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	// New agents rarely have pre-existing interactive bindings, so this peek
	// is usually a no-op. When it isn't (an operator re-creates an agent ID
	// that channel mappings already point at), we still refuse to write
	// without X-Acknowledge-Audit — mirroring the update path.
	peek := s.computeAgentCapabilityAudit(nil, &def)
	if peek.RequiresAck && !hasCapabilityAck(c) {
		return s.respondCapabilityAckRequired(c, peek)
	}
	connectionSelection, connectionErr := s.prepareAuthenticatedConnectionSelection(c, def.ID, def.Connections)
	if connectionErr != nil {
		return connectionErr
	}
	if err := s.loader.Upsert(dir, &def); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	if err := s.applyAuthenticatedConnectionSelection(c, def.ID, connectionSelection); err != nil {
		return err
	}
	audit := s.auditAgentCapabilityChange(nil, &def)

	// Register with scheduler if applicable
	if err := s.scheduler.RegisterAgent(&def); err != nil {
		s.log.Warn("scheduler registration failed", zap.String("agent", def.ID), zap.Error(err))
	}

	if def.HasCapability("system") {
		c.Set("X-Soulacy-Warning", "WARNING: This agent has been granted 'system' capabilities. It has raw access to shell execution and file writing. Ensure you fully trust the agent's prompt to avoid local machine compromise.")
	}

	return c.Status(fiber.StatusCreated).JSON(agentDefinitionResponse(&def, audit))
}

func (s *Server) handleUpdateAgent(c *fiber.Ctx) error {
	id := c.Params("id")
	existing := s.loader.Get(id)
	if existing == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}

	var updates agent.Definition
	if err := c.BodyParser(&updates); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	updates.ID = id // ID cannot be changed via update
	updates.SourcePath = existing.SourcePath
	updates.LoadedAt = existing.LoadedAt

	preserveHiddenAgentUpdateFields(&updates, existing)
	connectionSelection, connectionErr := s.prepareAuthenticatedConnectionSelection(c, id, updates.Connections)
	if connectionErr != nil {
		return connectionErr
	}

	if isProtectedSystemAgent(id) {
		updates.Enabled = true
		updates.SystemTools = true
		updates.Channels = []string{"http"}
		if len(updates.ConfirmTools) == 0 {
			updates.ConfirmTools = existing.ConfirmTools
		}
	}

	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	// Peek at the capability audit BEFORE writing. If the change requires
	// explicit ack (privileged tier + exposed via interactive channels) and
	// the client hasn't set X-Acknowledge-Audit, refuse the write and let the
	// GUI show a blocking modal. No side effect is recorded here.
	peek := s.computeAgentCapabilityAudit(existing, &updates)
	if peek.RequiresAck && !hasCapabilityAck(c) {
		return s.respondCapabilityAckRequired(c, peek)
	}
	if err := s.loader.Upsert(dir, &updates); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	if err := s.applyAuthenticatedConnectionSelection(c, id, connectionSelection); err != nil {
		return err
	}
	audit := s.auditAgentCapabilityChange(existing, &updates)

	// Re-register schedule
	s.scheduler.DeregisterAgent(id)
	if err := s.scheduler.RegisterAgent(&updates); err != nil {
		s.log.Warn("scheduler re-registration failed", zap.String("agent", id), zap.Error(err))
	}

	if updates.HasCapability("system") {
		c.Set("X-Soulacy-Warning", "WARNING: This agent has been granted 'system' capabilities. It has raw access to shell execution and file writing. Ensure you fully trust the agent's prompt to avoid local machine compromise.")
	}

	return c.JSON(agentDefinitionResponse(&updates, audit))
}

type agentCapabilityAudit struct {
	Changed     bool     `json:"changed"`
	Escalated   bool     `json:"escalated"`
	OldTier     string   `json:"old_tier"`
	NewTier     string   `json:"new_tier"`
	Reasons     []string `json:"reasons,omitempty"`
	Bindings    []string `json:"bindings,omitempty"`
	Warnings    []string `json:"warnings,omitempty"`
	RequiresAck bool     `json:"requires_ack,omitempty"`
}

// capabilityAckHeader is the request header operators (or the GUI on their
// behalf) set to acknowledge a save that escalates an agent's capability tier
// while the agent is already exposed through interactive channel mappings.
// Without it, the save handler returns 409 with the peeked audit so the GUI
// can render a blocking modal.
const capabilityAckHeader = "X-Acknowledge-Audit"

// hasCapabilityAck reports whether the client explicitly acknowledged the
// capability change for this save. Accepts "1", "true", "yes" (case-insensitive).
func hasCapabilityAck(c *fiber.Ctx) bool {
	v := strings.ToLower(strings.TrimSpace(c.Get(capabilityAckHeader)))
	return v == "1" || v == "true" || v == "yes"
}

// respondCapabilityAckRequired returns the standard 409 body used by every
// save path that computes an ack-requiring audit before writing. Callers pass
// the peeked audit — no side effect is recorded until the retried save
// (with capabilityAckHeader set) actually writes.
func (s *Server) respondCapabilityAckRequired(c *fiber.Ctx, audit agentCapabilityAudit) error {
	return c.Status(fiber.StatusConflict).JSON(fiber.Map{
		"error":            "capability escalation requires acknowledgement",
		"needs_ack":        true,
		"capability_audit": audit,
	})
}

// computeAgentCapabilityAudit is the pure form of auditAgentCapabilityChange:
// it computes the tier diff and warnings without any side effects (no
// actionlog append). Callers use this to PEEK at what a save would do — the
// save-blocking modal path relies on this: check RequiresAck first, and only
// call recordAgentCapabilityAudit after the confirmed write actually happens.
func (s *Server) computeAgentCapabilityAudit(oldDef, newDef *agent.Definition) agentCapabilityAudit {
	oldExp := tier.Explain(oldDef, s.loader.Get)
	newExp := tier.Explain(newDef, s.loader.Get)
	audit := agentCapabilityAudit{
		Changed:   oldExp.Tier != newExp.Tier,
		Escalated: newExp.Tier > oldExp.Tier,
		OldTier:   oldExp.Tier.String(),
		NewTier:   newExp.Tier.String(),
		Reasons:   newExp.Reasons,
	}
	if newDef != nil {
		audit.Bindings = s.interactiveChannelBindingsForAgent(newDef.ID)
	}
	if audit.Escalated {
		audit.Warnings = append(audit.Warnings, fmt.Sprintf("Capability tier changed from %s to %s.", audit.OldTier, audit.NewTier))
	}
	if newExp.Tier == tier.Privileged && len(audit.Bindings) > 0 {
		audit.RequiresAck = true
		audit.Warnings = append(audit.Warnings, "This privileged agent is exposed through interactive channel mappings: "+strings.Join(audit.Bindings, ", ")+". Review each mapping's privileged exposure approval.")
	}
	return audit
}

// auditAgentCapabilityChange keeps the old signature for callers that want the
// full "compute + record" side-effect (e.g. imports/rollbacks that don't run
// through the ack modal). Save handlers now compute the peek first, gate on
// RequiresAck, and record only after the write succeeds.
func (s *Server) auditAgentCapabilityChange(oldDef, newDef *agent.Definition) agentCapabilityAudit {
	audit := s.computeAgentCapabilityAudit(oldDef, newDef)
	if audit.Changed {
		s.recordAgentCapabilityAudit(newDef, audit)
	}
	return audit
}

func (s *Server) recordAgentCapabilityAudit(def *agent.Definition, audit agentCapabilityAudit) {
	if s.actions == nil || def == nil {
		return
	}
	s.actions.Append(message.Event{
		Type:      "agent.capability_tier_changed",
		AgentID:   def.ID,
		SessionID: "config",
		Payload: map[string]any{
			"old_tier":     audit.OldTier,
			"new_tier":     audit.NewTier,
			"escalated":    audit.Escalated,
			"bindings":     audit.Bindings,
			"warnings":     audit.Warnings,
			"requires_ack": audit.RequiresAck,
			"reasons":      audit.Reasons,
		},
		Timestamp: time.Now().UTC(),
	})
}

func (s *Server) interactiveChannelBindingsForAgent(agentID string) []string {
	agentID = strings.TrimSpace(agentID)
	if agentID == "" {
		return nil
	}
	var out []string
	for channelID, cfg := range s.cfg.Channels {
		if channelID == "http" || cfg == nil {
			continue
		}
		if strings.TrimSpace(fmt.Sprint(cfg["agent_id"])) == agentID && !channels.ParseBoolValue(cfg["outbound_only"], false) {
			out = append(out, channelID)
		}
		for i, bot := range rawBotList(cfg["bots"]) {
			if strings.TrimSpace(fmt.Sprint(bot["agent_id"])) != agentID || channels.ParseBoolValue(bot["outbound_only"], false) {
				continue
			}
			botName := strings.TrimSpace(fmt.Sprint(bot["bot_name"]))
			if botName == "" {
				botName = channelAdapterID(channelID, agentID, "", i, false)
			}
			out = append(out, channelID+"/"+botName)
		}
	}
	return out
}

func agentDefinitionResponse(def *agent.Definition, audit agentCapabilityAudit) fiber.Map {
	raw, _ := json.Marshal(def)
	var out fiber.Map
	if err := json.Unmarshal(raw, &out); err != nil || out == nil {
		out = fiber.Map{}
	}
	out["capability_audit"] = audit
	return out
}

// preserveHiddenAgentUpdateFields protects advanced SOUL.yaml fields that are
// not rendered by every GUI edit surface. Without this, a normal Save from a
// partial editor payload can silently wipe security, tool policy, workflow, and
// routing fields that the user configured by hand.
func preserveHiddenAgentUpdateFields(updates, existing *agent.Definition) {
	if updates == nil || existing == nil {
		return
	}
	if updates.Security == nil {
		updates.Security = existing.Security
	}
	if updates.Builtins == nil {
		updates.Builtins = existing.Builtins
	}
	if updates.MCPServers == nil {
		updates.MCPServers = existing.MCPServers
	}
	if updates.MCPTools == nil {
		updates.MCPTools = existing.MCPTools
	}
	if updates.Workflow == nil {
		updates.Workflow = existing.Workflow
	}
	if updates.NotifyOnFailure == nil {
		updates.NotifyOnFailure = existing.NotifyOnFailure
	}
	if updates.RunTimeout == "" {
		updates.RunTimeout = existing.RunTimeout
	}
	if !updates.SystemTools {
		updates.SystemTools = existing.SystemTools
	}
	if updates.ConfirmTools == nil {
		updates.ConfirmTools = existing.ConfirmTools
	}
	if len(updates.Labels) == 0 {
		updates.Labels = existing.Labels
	}
	if len(updates.Agents) == 0 {
		updates.Agents = existing.Agents
	}
	if len(updates.Knowledge) == 0 {
		updates.Knowledge = existing.Knowledge
	}
	if len(updates.Tags) == 0 {
		updates.Tags = existing.Tags
	}
}

func (s *Server) handleDeleteAgent(c *fiber.Ctx) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	// Core agents that are otherwise ordinary. Answered separately from the
	// built-in response so the message does not claim more is locked than is:
	// Steward can still be edited, renamed and switched off.
	if runtime.IsUndeletableAgent(id) {
		return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
			"error": "this agent is core to Soulacy and cannot be deleted. You can edit it, rename it, or switch it off.",
		})
	}
	s.scheduler.DeregisterAgent(id)
	if err := s.loader.Delete(id); err != nil {
		return s.errJSON(c, fiber.StatusNotFound, err)
	}
	return c.SendStatus(fiber.StatusNoContent)
}

func (s *Server) handleEnableAgent(c *fiber.Ctx) error {
	return s.setAgentEnabled(c, true)
}

func (s *Server) handleDisableAgent(c *fiber.Ctx) error {
	return s.setAgentEnabled(c, false)
}

func (s *Server) setAgentEnabled(c *fiber.Ctx, enabled bool) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	def := s.loader.Get(id)
	if def == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}
	def.Enabled = enabled
	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	if err := s.loader.Upsert(dir, def); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	if enabled {
		if err := s.scheduler.RegisterAgent(def); err != nil {
			s.log.Warn("scheduler registration failed", zap.String("agent", id), zap.Error(err))
		}
	} else {
		s.scheduler.DeregisterAgent(id)
	}
	return c.JSON(fiber.Map{"id": id, "enabled": enabled})
}

// handleCloneAgent duplicates an existing agent under a new, unique ID.
// The clone is created disabled so duplicate schedules don't fire unexpectedly.
func (s *Server) handleCloneAgent(c *fiber.Ctx) error {
	id := c.Params("id")
	if isProtectedSystemAgent(id) {
		return protectedSystemAgentResponse(c)
	}
	src := s.loader.Get(id)
	if src == nil {
		return s.errMsg(c, fiber.StatusNotFound, "agent not found")
	}

	// Value copy, then deep-copy the Schedule pointer so the clone and original
	// don't share a *Schedule (editing one would otherwise affect the other).
	clone := *src
	if src.Schedule != nil {
		sc := *src.Schedule
		clone.Schedule = &sc
	}
	clone.ID = s.uniqueAgentID(id + "-copy")
	if clone.Name != "" {
		clone.Name = clone.Name + " (copy)"
	}
	clone.Enabled = false
	clone.SourcePath = "" // force a fresh file in its own folder

	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	if err := s.loader.Upsert(dir, &clone); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	return c.Status(fiber.StatusCreated).JSON(clone)
}

// uniqueAgentID returns base if free, otherwise base-2, base-3, …
func (s *Server) uniqueAgentID(base string) string {
	if s.loader.Get(base) == nil {
		return base
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if s.loader.Get(candidate) == nil {
			return candidate
		}
	}
}

// --- Chat ---
