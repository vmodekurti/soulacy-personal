// api_templates.go — REST API handlers for agent templates.
// Split from api.go; behavior unchanged.
package gateway

import (
	"strings"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/templates"
	"github.com/soulacy/soulacy/pkg/agent"
)

// templatesCatalog is constructed per-request rather than cached on Server
// so a user can drop new files into ~/.soulacy/templates without a
// restart. The List() call is cheap (parses ~4 small YAML files).
func (s *Server) templatesCatalog() *templates.Catalog {
	return templates.New(templates.DefaultUserDir())
}

func (s *Server) handleListTemplates(c *fiber.Ctx) error {
	entries, err := s.templatesCatalog().List()
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.applyTemplateRuntimeDefaults(entries)
	return c.JSON(fiber.Map{"templates": entries, "count": len(entries)})
}

func (s *Server) applyTemplateRuntimeDefaults(entries []templates.Entry) {
	for i := range entries {
		if entries[i].Definition == nil {
			continue
		}
		s.applyTemplateDefinitionDefaults(entries[i].Definition)
		modelDetail := strings.TrimSpace(entries[i].Definition.LLM.Provider)
		if model := strings.TrimSpace(entries[i].Definition.LLM.Model); model != "" {
			if modelDetail != "" {
				modelDetail += " / "
			}
			modelDetail += model
		}
		for j := range entries[i].Setup {
			if entries[i].Setup[j].Key != "model" {
				continue
			}
			entries[i].Setup[j].Status = "ready"
			entries[i].Setup[j].Detail = modelDetail
		}
	}
}

func (s *Server) applyTemplateDefinitionDefaults(def *agent.Definition) {
	if def == nil || s.cfg.LLM.DefaultProvider == "" {
		return
	}
	def.LLM.Provider = s.cfg.LLM.DefaultProvider
	if pc, ok := s.cfg.LLM.Providers[def.LLM.Provider]; ok && strings.TrimSpace(pc.Model) != "" {
		def.LLM.Model = strings.TrimSpace(pc.Model)
	}
}

// handleInstantiateTemplate clones a template into a fresh agent via the
// loader. Body (all optional):
//
//	{
//	  "id": "my-bot",                         // desired agent ID; auto-derived if omitted
//	  "cron": "0 7 * * *",                   // optional schedule override
//	  "output": {"channel":"telegram","to":"@my_channel","template":"{reply}"}
//	}
//
// Returns the created Definition. The agent is created enabled (matches the
// normal create-agent flow) so it shows up in the GUI immediately. The
// scheduler is also notified so cron-triggered templates start ticking.
func (s *Server) handleInstantiateTemplate(c *fiber.Ctx) error {
	name := c.Params("name")
	if name == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "template name is required")
	}
	var req struct {
		ID     string `json:"id"`
		Cron   string `json:"cron"`
		Output struct {
			Channel  string `json:"channel"`
			To       string `json:"to"`
			BotName  string `json:"bot_name"`
			Template string `json:"template"`
		} `json:"output"`
	}
	// Body is optional — empty body is fine; only log unexpected parse errors.
	if err := c.BodyParser(&req); err != nil && err != fiber.ErrUnprocessableEntity {
		s.log.Debug("template instantiate body parse", zap.Error(err))
	}

	def, err := s.templatesCatalog().Instantiate(name, req.ID, func(candidate string) bool {
		return s.loader.Get(candidate) == nil
	})
	if err != nil {
		return s.errJSON(c, fiber.StatusNotFound, err)
	}

	// Starter templates should run on the user's configured default model.
	// Embedded templates intentionally carry conservative example providers
	// (often local Ollama), but a one-click install should not create an agent
	// that gets disabled at boot because the example model is unavailable.
	s.applyTemplateDefinitionDefaults(def)
	if strings.TrimSpace(req.Cron) != "" {
		if def.Schedule == nil {
			def.Schedule = &agent.Schedule{}
		}
		def.Schedule.Cron = strings.TrimSpace(req.Cron)
		def.Trigger = agent.TriggerCron
	}
	if strings.TrimSpace(req.Output.Channel) != "" || strings.TrimSpace(req.Output.To) != "" {
		if def.Schedule == nil {
			def.Schedule = &agent.Schedule{}
		}
		def.Schedule.Output = &agent.ScheduleOutput{
			Channel:  strings.TrimSpace(req.Output.Channel),
			To:       strings.TrimSpace(req.Output.To),
			BotName:  strings.TrimSpace(req.Output.BotName),
			Template: strings.TrimSpace(req.Output.Template),
		}
	}
	def.Enabled = true

	dir := ""
	if len(s.cfg.AgentDirs) > 0 {
		dir = s.cfg.AgentDirs[0]
	}
	if err := s.loader.Upsert(dir, def); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	// Register with scheduler if applicable (cron / oneshot templates). If this
	// fails for a scheduled template, roll back the just-created agent so the
	// install doesn't leave a half-broken agent that never fires — the wizard
	// then reports a clean, recoverable failure.
	if err := s.scheduler.RegisterAgent(def); err != nil {
		if def.Trigger == agent.TriggerCron {
			s.scheduler.DeregisterAgent(def.ID)
			if delErr := s.loader.Delete(def.ID); delErr != nil {
				s.log.Warn("template install rollback: delete failed", zap.String("agent", def.ID), zap.Error(delErr))
			}
			return s.errMsg(c, fiber.StatusBadGateway,
				"could not schedule the agent ("+err.Error()+"); the partially-created agent was removed — fix the schedule and try again")
		}
		// Non-scheduled template: registration failure is non-fatal.
		s.log.Warn("scheduler registration failed", zap.String("agent", def.ID), zap.Error(err))
	}

	return c.Status(fiber.StatusCreated).JSON(def)
}
