// api_providers.go — REST API handlers for model providers and credentials.
// Split from api.go; behavior unchanged.
package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/agentvalidate"
	"github.com/soulacy/soulacy/internal/config"
	"github.com/soulacy/soulacy/internal/llm"
	"github.com/soulacy/soulacy/internal/secrets"
	"github.com/soulacy/soulacy/sdk/registry"
)

// handleListProviders returns each configured provider with its API key redacted.
// Also includes which provider IDs are currently registered (live) so the GUI
// can show a "configured but needs restart" state for newly-added providers.
func (s *Server) handleListProviders(c *fiber.Ctx) error {
	registered := map[string]bool{}
	if s.llmRouter != nil {
		for _, id := range s.llmRouter.ProviderIDs() {
			registered[id] = true
		}
	}
	providers := make(fiber.Map, len(s.cfg.LLM.Providers))
	for name, pc := range s.cfg.LLM.Providers {
		apiKey := ""
		if pc.APIKey != "" {
			apiKey = "***"
		}
		providers[name] = fiber.Map{
			"base_url":                   pc.BaseURL,
			"api_key":                    apiKey,
			"model":                      pc.Model,
			"keep_alive":                 pc.KeepAlive,
			"options":                    pc.Options,
			"prompt_caching":             pc.PromptCaching,
			"region":                     pc.Region,
			"retention":                  pc.Retention,
			"local":                      pc.Local,
			"allowed_data_classes":       pc.AllowedDataClasses,
			"cache_allowed_data_classes": pc.CacheAllowedDataClasses,
			"max_tokens_per_minute":      pc.MaxTokensPerMinute,
			"thinking_budget":            pc.ThinkingBudget,
			"safety_level":               pc.SafetyLevel,
			"extended_thinking":          pc.ExtendedThinking,
			"organization":               pc.Organization,
			"parallel_tool_calls":        pc.ParallelToolCalls,
			"registered":                 registered[name],
		}
	}
	// Known provider IDs the GUI should always offer (even when not yet
	// configured), so users can pick them from a dropdown to add credentials.
	known := []string{"ollama", "openai", "anthropic", "google", "groq", "mistral", "openrouter", "deepseek", "together"}
	routingHealth := []map[string]any{}
	if s.llmRouter != nil {
		routingHealth = s.llmRouter.RoutingHealth()
	}
	return c.JSON(fiber.Map{
		"providers":        providers,
		"default_provider": s.cfg.LLM.DefaultProvider,
		"known":            known,
		"registered":       s.llmRouter.ProviderIDs(),
		"routing_health":   routingHealth,
	})
}

// handleListModels asks the live provider for its available models.
// For Ollama this performs the equivalent of `ollama list` (GET /api/tags).
//
// E4 — Failure handling: when the provider call fails, the raw error is passed
// through llm.ClassifyProviderError so the GUI Providers page can show a
// friendly reason + concrete fix instead of a bare `openai: /models returned
// 401: {...}` string. The classifier output is attached as `diagnosis` on the
// response body; the top-level `error` is set to the diagnosis reason so older
// callers that only read `error` still see the friendly text.
func (s *Server) handleListModels(c *fiber.Ctx) error {
	id := c.Params("id")
	if s.llmRouter == nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "LLM router unavailable")
	}
	p := s.llmRouter.Provider(id)
	if p == nil {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": fmt.Sprintf("provider %q is not registered (configured: %v)", id, s.llmRouter.ProviderIDs()),
		})
	}

	ctx, cancel := context.WithTimeout(c.Context(), 15*time.Second)
	defer cancel()

	models, err := p.Models(ctx)
	if err != nil {
		return s.providerErrJSON(c, fiber.StatusBadGateway, id, err)
	}

	selected := ""
	if pc, ok := s.cfg.LLM.Providers[id]; ok {
		selected = pc.Model
	}
	return c.JSON(fiber.Map{"models": models, "selected": selected})
}

// providerErrJSON wraps a provider call failure with llm.ClassifyProviderError
// so the response is the same friendly shape everywhere in the gateway. Use
// this instead of s.errJSON whenever a provider driver returned the error.
//
// Response body:
//
//	{
//	  "error":     "<friendly reason so old GUI still shows something useful>",
//	  "detail":    "<raw provider error>",
//	  "diagnosis": {"ok":false, "category":"bad_key", "reason":"…", "fix":"…", "detail":"…"}
//	}
func (s *Server) providerErrJSON(c *fiber.Ctx, status int, providerID string, err error) error {
	d := llm.ClassifyProviderError(providerID, err)
	msg := d.Reason
	if msg == "" {
		msg = err.Error()
	}
	return c.Status(status).JSON(fiber.Map{
		"error":     msg,
		"detail":    d.Detail,
		"diagnosis": d,
	})
}

func (s *Server) agentValidationOptions(ctx context.Context) agentvalidate.Options {
	opts := agentvalidate.Options{Config: s.cfg, ProviderModels: map[string][]string{}}
	if s.llmRouter == nil {
		return opts
	}
	if ctx == nil {
		ctx = context.Background()
	}
	opts.RegisteredProviders = s.llmRouter.ProviderIDs()
	for _, id := range opts.RegisteredProviders {
		p := s.llmRouter.Provider(id)
		if p == nil {
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		models, err := p.Models(probeCtx)
		cancel()
		if err == nil && len(models) > 0 {
			opts.ProviderModels[id] = models
		}
	}
	return opts
}

// handleSetProviderModel persists the chosen default model for a provider into
// config.yaml (llm.providers.<id>.model) and updates the live config.
func (s *Server) handleSetProviderModel(c *fiber.Ctx) error {
	id := c.Params("id")
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if req.Model == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "model is required")
	}

	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	llmMap := getOrCreateMap(raw, "llm")
	provsMap := getOrCreateMap(llmMap, "providers")
	provMap := getOrCreateMap(provsMap, id)
	provMap["model"] = req.Model

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	// Mirror into live config.
	if s.cfg.LLM.Providers == nil {
		s.cfg.LLM.Providers = map[string]config.ProviderConfig{}
	}
	pc := s.cfg.LLM.Providers[id]
	pc.Model = req.Model
	s.cfg.LLM.Providers[id] = pc

	// Re-register the provider in s.llmRouter so it updates without a gateway restart
	if s.llmRouter != nil {
		m := providerCfgMap(pc)
		m["id"] = id
		p, ok, perr := registry.NewProvider(id, m)
		if !ok {
			if pc.BaseURL != "" {
				p, _, perr = registry.NewProvider("openai", m)
			}
		}
		if perr == nil && p != nil {
			s.llmRouter.Register(p)
			s.log.Info("provider model dynamically re-registered in llm router", zap.String("provider", id), zap.String("model", req.Model))
		} else {
			s.log.Warn("failed to dynamically re-register provider in llm router on model update", zap.String("provider", id), zap.Error(perr))
		}
	}

	s.log.Info("provider model updated via API", zap.String("provider", id), zap.String("model", req.Model))
	return c.JSON(fiber.Map{
		"ok":      true,
		"model":   req.Model,
		"message": "Model saved.",
	})
}

func providerCfgMap(p config.ProviderConfig) map[string]any {
	m := map[string]any{}
	if p.BaseURL != "" {
		m["base_url"] = p.BaseURL
	}
	if p.APIKey != "" {
		m["api_key"] = p.APIKey
	}
	if p.Model != "" {
		m["model"] = p.Model
	}
	if p.KeepAlive != "" {
		m["keep_alive"] = p.KeepAlive
	}
	if p.Options != nil {
		m["options"] = p.Options
	}
	if p.PromptCaching {
		m["prompt_caching"] = true
	}
	if p.ExtendedThinking {
		m["extended_thinking"] = true
	}
	if p.ThinkingBudget != 0 {
		m["thinking_budget"] = p.ThinkingBudget
	}
	if p.SafetyLevel != "" {
		m["safety_level"] = p.SafetyLevel
	}
	if p.Organization != "" {
		m["organization"] = p.Organization
	}
	if p.ParallelToolCalls != nil {
		m["parallel_tool_calls"] = p.ParallelToolCalls
	}
	return m
}

// handleSetProviderCredentials persists base_url / api_key for a provider into
// config.yaml. The new provider takes effect after a gateway restart — the
// response surfaces that hint to the GUI.
func (s *Server) handleSetProviderCredentials(c *fiber.Ctx) error {
	id := c.Params("id")
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	var req struct {
		BaseURL                 string         `json:"base_url"`
		APIKey                  string         `json:"api_key"`
		Model                   string         `json:"model"`
		KeepAlive               *string        `json:"keep_alive"`
		Options                 map[string]any `json:"options"`
		PromptCaching           *bool          `json:"prompt_caching"`      // pointer: omitted ≠ false
		ThinkingBudget          *int           `json:"thinking_budget"`     // Google/Anthropic: 0=off, -1=auto, N=tokens
		SafetyLevel             *string        `json:"safety_level"`        // Google: ""|"default"|"off"|"strict"
		ExtendedThinking        *bool          `json:"extended_thinking"`   // Anthropic: Claude 3.7+ thinking
		Organization            *string        `json:"organization"`        // OpenAI: Org ID header
		ParallelToolCalls       *bool          `json:"parallel_tool_calls"` // OpenAI: false=serialize tool calls
		Region                  *string        `json:"region"`
		Retention               *string        `json:"retention"`
		Local                   *bool          `json:"local"`
		AllowedDataClasses      *[]string      `json:"allowed_data_classes"`
		CacheAllowedDataClasses *[]string      `json:"cache_allowed_data_classes"`
		MaxTokensPerMinute      *int           `json:"max_tokens_per_minute"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if id == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "provider id is required")
	}

	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	llmMap := getOrCreateMap(raw, "llm")
	provsMap := getOrCreateMap(llmMap, "providers")
	provMap := getOrCreateMap(provsMap, id)
	realAPIKey := strings.TrimSpace(req.APIKey)
	hasNewAPIKey := realAPIKey != "" && realAPIKey != "***"
	keySavedToVault := false
	if hasNewAPIKey && s.credVault != nil {
		name := "llm.providers." + id + ".api_key"
		if err := secrets.New(s.credVault).Set(c.Context(), name, realAPIKey); err != nil {
			return s.errJSON(c, fiber.StatusInternalServerError, err)
		}
		keySavedToVault = true
	}
	// Only update fields the caller actually sent (so a Save Model only doesn't
	// clobber the api_key — *** is not a real value).
	if req.BaseURL != "" {
		provMap["base_url"] = req.BaseURL
	}
	if hasNewAPIKey {
		if keySavedToVault {
			delete(provMap, "api_key")
		} else {
			provMap["api_key"] = realAPIKey
		}
	}
	if req.Model != "" {
		provMap["model"] = req.Model
	}
	if id == "ollama" && req.KeepAlive != nil {
		provMap["keep_alive"] = *req.KeepAlive
	}
	if req.PromptCaching != nil {
		provMap["prompt_caching"] = *req.PromptCaching
	}
	if req.Region != nil {
		provMap["region"] = strings.TrimSpace(*req.Region)
	}
	if req.Retention != nil {
		provMap["retention"] = strings.TrimSpace(*req.Retention)
	}
	if req.Local != nil {
		provMap["local"] = *req.Local
	}
	if req.AllowedDataClasses != nil {
		provMap["allowed_data_classes"] = *req.AllowedDataClasses
	}
	if req.CacheAllowedDataClasses != nil {
		provMap["cache_allowed_data_classes"] = *req.CacheAllowedDataClasses
	}
	if req.MaxTokensPerMinute != nil {
		provMap["max_tokens_per_minute"] = *req.MaxTokensPerMinute
	}
	if req.ThinkingBudget != nil {
		provMap["thinking_budget"] = *req.ThinkingBudget
	}
	if req.SafetyLevel != nil {
		provMap["safety_level"] = *req.SafetyLevel
	}
	if req.ExtendedThinking != nil {
		provMap["extended_thinking"] = *req.ExtendedThinking
	}
	if req.Organization != nil {
		provMap["organization"] = *req.Organization
	}
	if req.ParallelToolCalls != nil {
		provMap["parallel_tool_calls"] = *req.ParallelToolCalls
	}
	if req.Options != nil {
		if len(req.Options) == 0 {
			delete(provMap, "options")
		} else {
			provMap["options"] = req.Options
		}
	}

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	// Mirror to live config.
	if s.cfg.LLM.Providers == nil {
		s.cfg.LLM.Providers = map[string]config.ProviderConfig{}
	}
	pc := s.cfg.LLM.Providers[id]
	if req.BaseURL != "" {
		pc.BaseURL = req.BaseURL
	}
	if hasNewAPIKey {
		pc.APIKey = realAPIKey
	}
	if req.Model != "" {
		pc.Model = req.Model
	}
	if id == "ollama" && req.KeepAlive != nil {
		pc.KeepAlive = *req.KeepAlive
	}
	if req.PromptCaching != nil {
		pc.PromptCaching = *req.PromptCaching
	}
	if req.Region != nil {
		pc.Region = strings.TrimSpace(*req.Region)
	}
	if req.Retention != nil {
		pc.Retention = strings.TrimSpace(*req.Retention)
	}
	if req.Local != nil {
		pc.Local = *req.Local
	}
	if req.AllowedDataClasses != nil {
		pc.AllowedDataClasses = append([]string(nil), (*req.AllowedDataClasses)...)
	}
	if req.CacheAllowedDataClasses != nil {
		pc.CacheAllowedDataClasses = append([]string(nil), (*req.CacheAllowedDataClasses)...)
	}
	if req.MaxTokensPerMinute != nil {
		pc.MaxTokensPerMinute = *req.MaxTokensPerMinute
	}
	if req.ThinkingBudget != nil {
		pc.ThinkingBudget = *req.ThinkingBudget
	}
	if req.SafetyLevel != nil {
		pc.SafetyLevel = *req.SafetyLevel
	}
	if req.ExtendedThinking != nil {
		pc.ExtendedThinking = *req.ExtendedThinking
	}
	if req.Organization != nil {
		pc.Organization = *req.Organization
	}
	if req.ParallelToolCalls != nil {
		pc.ParallelToolCalls = req.ParallelToolCalls
	}
	if req.Options != nil {
		pc.Options = req.Options
	}
	s.cfg.LLM.Providers[id] = pc

	registered := false
	if s.llmRouter != nil {
		m := providerCfgMap(pc)
		m["id"] = id
		p, ok, perr := registry.NewProvider(id, m)
		if !ok {
			if pc.BaseURL != "" {
				p, _, perr = registry.NewProvider("openai", m)
			}
		}
		if perr == nil && p != nil {
			s.llmRouter.Register(p)
			registered = true
			s.log.Info("provider dynamically registered in llm router", zap.String("provider", id))
		} else {
			s.log.Warn("failed to dynamically register provider in llm router", zap.String("provider", id), zap.Error(perr))
		}
	}

	if id == "ollama" && hasNewAPIKey && s.engine != nil {
		s.engine.SetOllamaAPIKey(realAPIKey)
	}

	s.log.Info("provider credentials updated", zap.String("provider", id))
	s.recordAdminAudit(c, "provider.credentials.update", "provider", id, "ok", map[string]any{"credential_changed": hasNewAPIKey})
	return c.JSON(fiber.Map{
		"ok":             true,
		"message":        "Saved.",
		"registered":     registered,
		"setup_required": !registered,
	})
}

// handleDeleteProvider removes a provider from config.yaml
func (s *Server) handleDeleteProvider(c *fiber.Ctx) error {
	id := c.Params("id")
	if id == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "provider id is required")
	}
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}

	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	llmMap := getOrCreateMap(raw, "llm")
	provsMap := getOrCreateMap(llmMap, "providers")

	// Check if it exists
	if _, ok := provsMap[id]; !ok {
		return s.errMsg(c, fiber.StatusNotFound, "provider not found")
	}

	delete(provsMap, id)

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	// Mirror to live config
	if s.cfg.LLM.Providers != nil {
		delete(s.cfg.LLM.Providers, id)
	}
	if s.llmRouter != nil {
		s.llmRouter.Unregister(id)
	}
	s.recordAdminAudit(c, "provider.delete", "provider", id, "ok", nil)

	return c.JSON(fiber.Map{"message": "Provider deleted."})
}

// --- Skills ---
