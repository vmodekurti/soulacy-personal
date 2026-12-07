// api_channels.go — REST API handlers for channels, delivery diagnostics and WhatsApp pairing.
// Split from api.go; behavior unchanged.
package gateway

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/channels"
	wawebchan "github.com/soulacy/soulacy/internal/channels/whatsappweb"
	"github.com/soulacy/soulacy/internal/runtime"
	"github.com/soulacy/soulacy/internal/tier"
	"github.com/soulacy/soulacy/pkg/message"
)

// channelField describes one editable setting on a channel.
type channelField struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Type     string `json:"type"` // "text", "password", or "checkbox"
	Required bool   `json:"required"`
	Secret   bool   `json:"secret"`
	Help     string `json:"help,omitempty"`
}

// channelSpec is the static definition of a supported channel type.
type channelSpec struct {
	ID     string
	Name   string
	Always bool // always-on (e.g. http) — cannot be disabled
	Fields []channelField
}

type channelDiagnostic struct {
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Remedy   string `json:"remedy,omitempty"`
}

// channelSpecs is the catalog of every channel Soulacy supports. The GUI uses
// this to render configuration forms even for channels not yet configured.
var channelSpecs = []channelSpec{
	{ID: "http", Name: "HTTP", Always: true, Fields: nil},
	{ID: "telegram", Name: "Telegram", Fields: []channelField{
		{Key: "bot_name", Label: "Default outbound bot name", Type: "text", Required: false, Help: "Friendly name for the default sender used by scheduled/manual output"},
		{Key: "token", Label: "Default outbound bot token", Type: "password", Required: true, Secret: true, Help: "Get one from @BotFather; this top-level bot is the default sender for cron jobs"},
		{Key: "outbound_only", Label: "Send only", Type: "checkbox", Required: false, Help: "Recommended for the default outbound bot; interactive agents should use bot mappings below"},
		{Key: "default_output_to", Label: "Default output destination", Type: "text", Required: false, Help: "Optional default chat/channel ID used by scheduled agents when no destination is set"},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional template for scheduled output; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
		{Key: "agent_id", Label: "Default interactive agent ID", Type: "text", Required: false, Help: "Legacy single-bot mode only; prefer Add bot mapping for interactive agents"},
		{Key: "accept_privileged_exposure", Label: "Allow privileged agent exposure", Type: "checkbox", Required: false, Help: "Required before an interactive bot can expose an agent with system/file/write capabilities. Bot mappings inherit this unless they set their own value."},
		{Key: "trigger_phrase", Label: "Trigger phrase", Type: "text", Required: false, Help: "Only messages beginning with this phrase will trigger the agent; defaults to !soulacy"},
		{Key: "ignore_groups", Label: "Ignore group chats", Type: "text", Required: false, Help: "true by default; set false only for deliberate group usage"},
		{Key: "allowed_chat_ids", Label: "Allowed chat IDs", Type: "text", Required: false, Help: "Optional comma-separated Telegram chat IDs to allow"},
		{Key: "allowed_user_ids", Label: "Allowed user IDs", Type: "text", Required: false, Help: "Comma-separated Telegram user IDs"},
	}},
	{ID: "discord", Name: "Discord", Fields: []channelField{
		{Key: "bot_name", Label: "Bot name", Type: "text", Required: false, Help: "Friendly name shown in mappings and schedules"},
		{Key: "token", Label: "Bot token", Type: "password", Required: true, Secret: true},
		{Key: "default_output_to", Label: "Default output destination", Type: "text", Required: false, Help: "Optional default channel ID used by scheduled agents when no destination is set"},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional template for scheduled output; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
		{Key: "agent_id", Label: "Default agent ID", Type: "text", Required: true},
		{Key: "accept_privileged_exposure", Label: "Allow privileged agent exposure", Type: "checkbox", Required: false, Help: "Required before this bot can expose an agent with system/file/write capabilities."},
		{Key: "trigger_phrase", Label: "Trigger phrase", Type: "text", Required: false, Help: "Only messages beginning with this phrase will trigger the agent; defaults to !soulacy"},
		{Key: "ignore_groups", Label: "Ignore servers", Type: "text", Required: false, Help: "true by default; set false only for deliberate server usage"},
		{Key: "allowed_chat_ids", Label: "Allowed channel IDs", Type: "text", Required: false, Help: "Optional comma-separated Discord channel IDs to allow"},
		{Key: "allowed_user_ids", Label: "Allowed user IDs", Type: "text", Required: false, Help: "Optional comma-separated Discord user IDs to allow"},
		{Key: "guild_id", Label: "Guild ID", Type: "text", Required: false},
	}},
	{ID: "slack", Name: "Slack", Fields: []channelField{
		{Key: "bot_name", Label: "Bot name", Type: "text", Required: false, Help: "Friendly name shown in mappings and schedules"},
		{Key: "bot_token", Label: "Bot token", Type: "password", Required: true, Secret: true, Help: "xoxb-..."},
		{Key: "app_token", Label: "App token", Type: "password", Required: true, Secret: true, Help: "xapp-..."},
		{Key: "default_output_to", Label: "Default output destination", Type: "text", Required: false, Help: "Optional default channel ID used by scheduled agents when no destination is set"},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional template for scheduled output; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
		{Key: "agent_id", Label: "Default agent ID", Type: "text", Required: true},
		{Key: "accept_privileged_exposure", Label: "Allow privileged agent exposure", Type: "checkbox", Required: false, Help: "Required before this bot can expose an agent with system/file/write capabilities."},
		{Key: "trigger_phrase", Label: "Trigger phrase", Type: "text", Required: false, Help: "Only messages beginning with this phrase will trigger the agent; defaults to !soulacy"},
		{Key: "ignore_groups", Label: "Ignore channels", Type: "text", Required: false, Help: "true by default; set false only for deliberate channel usage"},
		{Key: "allowed_chat_ids", Label: "Allowed channel IDs", Type: "text", Required: false, Help: "Optional comma-separated Slack channel IDs to allow"},
		{Key: "allowed_user_ids", Label: "Allowed user IDs", Type: "text", Required: false, Help: "Optional comma-separated Slack user IDs to allow"},
	}},
	{ID: "teams", Name: "Microsoft Teams", Fields: []channelField{
		{Key: "webhook_url", Label: "Webhook / Workflow URL", Type: "password", Required: true, Secret: true, Help: "Teams Incoming Webhook or Workflow URL used for outbound agent and schedule messages"},
		{Key: "title", Label: "Message title", Type: "text", Required: false, Help: "Optional heading prepended to each Teams message"},
		{Key: "timeout_seconds", Label: "Timeout seconds", Type: "text", Required: false, Help: "Request timeout; defaults to 10"},
		{Key: "default_output_to", Label: "Default output destination", Type: "password", Required: false, Secret: true, Help: "Optional alternate webhook URL used by scheduled agents. Leave empty to use Webhook / Workflow URL."},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional scheduled-output wrapper; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
	}},
	{ID: "google_chat", Name: "Google Chat", Fields: []channelField{
		{Key: "webhook_url", Label: "Webhook URL", Type: "password", Required: true, Secret: true, Help: "Google Chat incoming webhook URL used for outbound agent and schedule messages"},
		{Key: "prefix", Label: "Message prefix", Type: "text", Required: false, Help: "Optional text prepended to each Google Chat message"},
		{Key: "timeout_seconds", Label: "Timeout seconds", Type: "text", Required: false, Help: "Request timeout; defaults to 10"},
		{Key: "default_output_to", Label: "Default output destination", Type: "password", Required: false, Secret: true, Help: "Optional alternate webhook URL used by scheduled agents. Leave empty to use Webhook URL."},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional scheduled-output wrapper; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
	}},
	{ID: "whatsapp", Name: "WhatsApp", Fields: []channelField{
		{Key: "bot_name", Label: "Bot name", Type: "text", Required: false, Help: "Friendly name shown in mappings and schedules"},
		{Key: "phone_number_id", Label: "Phone number ID", Type: "text", Required: true},
		{Key: "access_token", Label: "Access token", Type: "password", Required: true, Secret: true},
		{Key: "verify_token", Label: "Verify token", Type: "password", Required: true, Secret: true},
		{Key: "app_secret", Label: "App secret", Type: "password", Required: true, Secret: true, Help: "Meta app secret used to verify webhook signatures"},
		{Key: "default_output_to", Label: "Default output destination", Type: "text", Required: false, Help: "Optional default phone/user ID used by scheduled agents when no destination is set"},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional template for scheduled output; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
		{Key: "agent_id", Label: "Default agent ID", Type: "text", Required: true},
		{Key: "trigger_phrase", Label: "Trigger phrase", Type: "text", Required: false, Help: "Only messages beginning with this phrase will trigger the agent; defaults to !soulacy"},
		{Key: "allowed_user_ids", Label: "Allowed phone numbers", Type: "text", Required: false, Help: "Optional comma-separated WhatsApp sender IDs to allow"},
	}},
	{ID: "whatsapp_web", Name: "WhatsApp Web (experimental)", Fields: []channelField{
		{Key: "bot_name", Label: "Bot name", Type: "text", Required: false, Help: "Friendly name shown in mappings and schedules"},
		{Key: "default_output_to", Label: "Default output destination", Type: "text", Required: false, Help: "Optional default chat JID used by scheduled agents when no destination is set"},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional template for scheduled output; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
		{Key: "trigger_phrase", Label: "Trigger phrase", Type: "text", Required: false, Help: "Only messages beginning with this phrase will trigger the agent; defaults to !soulacy"},
		{Key: "ignore_groups", Label: "Ignore group chats", Type: "text", Required: false, Help: "true by default; set false only for deliberate group usage"},
		{Key: "allowed_chat_ids", Label: "Allowed chat IDs", Type: "text", Required: false, Help: "Optional comma-separated WhatsApp chat JIDs to allow"},
		{Key: "allowed_sender_ids", Label: "Allowed sender IDs", Type: "text", Required: false, Help: "Optional comma-separated WhatsApp sender JIDs to allow"},
		{Key: "command", Label: "Command", Type: "text", Required: false, Help: "Runtime executable; defaults to node"},
		{Key: "args", Label: "Arguments", Type: "text", Required: true, Help: "Command args, e.g. scripts/whatsapp-web-sidecar.mjs"},
		{Key: "session_dir", Label: "Session directory", Type: "text", Required: false, Help: "Where QR-linked auth state is stored"},
		{Key: "account_id", Label: "Account ID", Type: "text", Required: false, Help: "Session subdirectory for this linked account"},
		{Key: "agent_id", Label: "Default agent ID", Type: "text", Required: true},
	}},
	{ID: "email", Name: "Email (SMTP)", Fields: []channelField{
		{Key: "host", Label: "SMTP host", Type: "text", Required: true, Help: "e.g. smtp.gmail.com"},
		{Key: "port", Label: "Port", Type: "text", Help: "587 for STARTTLS (default), 465 for implicit TLS"},
		{Key: "username", Label: "Username", Type: "text", Help: "Usually your full email address."},
		{Key: "password", Label: "Password", Type: "password", Secret: true, Help: "Use an app password — not your account password."},
		{Key: "from", Label: "From", Type: "text", Help: "Defaults to the username. Accepts \"Name <addr@example.com>\"."},
		{Key: "default_output_to", Label: "Default recipient", Type: "text", Help: "Where scheduled output is emailed when no destination is set."},
		{Key: "subject", Label: "Default subject", Type: "text"},
		{Key: "tls", Label: "TLS", Type: "text", Help: "starttls | implicit | none (inferred from the port when blank)."},
	}},
	{ID: "webhook", Name: "Outgoing Webhook", Fields: []channelField{
		{Key: "url", Label: "Webhook URL", Type: "password", Required: true, Secret: true, Help: "Absolute http(s) endpoint that receives outbound JSON messages from agents and schedules"},
		{Key: "method", Label: "HTTP method", Type: "text", Required: false, Help: "Defaults to POST"},
		{Key: "headers", Label: "Headers", Type: "text", Required: false, Secret: true, Help: "Optional request headers as Key: value lines; useful for Authorization or shared secrets"},
		{Key: "template", Label: "Body template", Type: "text", Required: false, Help: "Optional plain-text body template. Use {text}, {agent_id}, {session_id}, {to}, {timestamp}. Leave empty for structured JSON."},
		{Key: "secret", Label: "Signing secret", Type: "password", Required: false, Secret: true, Help: "Optional. When set, each request is signed with HMAC-SHA256 — your receiver can verify X-Soulacy-Signature against X-Soulacy-Timestamp to prove the payload came from Soulacy and was not tampered with. Leave blank to send unsigned."},
		{Key: "timeout_seconds", Label: "Timeout seconds", Type: "text", Required: false, Help: "Request timeout; defaults to 10"},
		{Key: "default_output_to", Label: "Default output destination", Type: "password", Required: false, Secret: true, Help: "Optional override URL used by scheduled agents. Leave empty to use Webhook URL."},
		{Key: "default_output_template", Label: "Default output template", Type: "text", Required: false, Help: "Optional scheduled-output wrapper; use {reply}, {agent_id}, {agent_name}, {trigger}, {timestamp}"},
	}},
	{ID: "mobile", Name: "Soulacy Mobile", Always: true, Fields: nil},
}

func channelSpecByID(id string) *channelSpec {
	for i := range channelSpecs {
		if channelSpecs[i].ID == id {
			return &channelSpecs[i]
		}
	}
	return nil
}

func channelSupportsBots(id string) bool {
	switch id {
	case "telegram", "discord", "slack":
		return true
	default:
		return false
	}
}

func valuePresent(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(t) != ""
	case []any:
		return len(t) > 0
	case []int64:
		return len(t) > 0
	case []int:
		return len(t) > 0
	default:
		return true
	}
}

func displayChannelValue(v any) any {
	switch t := v.(type) {
	case []any:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			parts = append(parts, fmt.Sprint(item))
		}
		return strings.Join(parts, ", ")
	case []int64:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			parts = append(parts, strconv.FormatInt(item, 10))
		}
		return strings.Join(parts, ", ")
	case []int:
		parts := make([]string, 0, len(t))
		for _, item := range t {
			parts = append(parts, strconv.Itoa(item))
		}
		return strings.Join(parts, ", ")
	case []string:
		return strings.Join(t, " ")
	default:
		return t
	}
}

func normalizeChannelValue(key, val string) any {
	if key == "outbound_only" || key == "ignore_groups" || key == "accept_privileged_exposure" {
		return strings.EqualFold(strings.TrimSpace(val), "true") || strings.TrimSpace(val) == "1"
	}
	if key == "args" {
		return strings.Fields(val)
	}
	if key != "allowed_user_ids" {
		return val
	}
	parts := strings.FieldsFunc(val, func(r rune) bool {
		return r == ',' || r == ' ' || r == '\n' || r == '\t'
	})
	out := make([]int64, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			if n, err := strconv.ParseInt(part, 10, 64); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func normalizeChannelBots(spec channelSpec, bots []map[string]any, existingRaw any) []map[string]any {
	existing := rawBotList(existingRaw)
	out := make([]map[string]any, 0, len(bots))
	for i, bot := range bots {
		row := map[string]any{}
		var existingBot map[string]any
		if i < len(existing) {
			existingBot = existing[i]
		}
		for _, f := range spec.Fields {
			raw, present := bot[f.Key]
			if !present {
				continue
			}
			val := strings.TrimSpace(fmt.Sprint(raw))
			if f.Secret && (val == "" || val == "***") {
				if existingBot != nil && valuePresent(existingBot[f.Key]) {
					row[f.Key] = existingBot[f.Key]
				}
				continue
			}
			row[f.Key] = normalizeChannelValue(f.Key, val)
		}
		out = append(out, row)
	}
	return out
}

func maskChannelBots(spec channelSpec, cfg map[string]any, statuses map[string]channels.AdapterStatus, loader *runtime.Loader) []fiber.Map {
	botList := rawBotList(cfg["bots"])
	out := make([]fiber.Map, 0, len(botList))
	defaultReserved := valuePresent(cfg["token"]) || valuePresent(cfg["bot_token"])
	for i, bot := range botList {
		row := fiber.Map{}
		for _, f := range spec.Fields {
			rawVal := bot[f.Key]
			if f.Secret && valuePresent(rawVal) {
				row[f.Key] = "***"
			} else {
				row[f.Key] = displayChannelValue(rawVal)
			}
		}
		agentID, _ := bot["agent_id"].(string)
		botName, _ := bot["bot_name"].(string)
		adapterID := channelAdapterID(spec.ID, agentID, botName, i, defaultReserved)
		st := statuses[adapterID]
		row["_adapter_id"] = adapterID
		row["_connected"] = st.Connected
		row["_detail"] = st.Detail
		if privilegedBotBlocked(bot, loader) {
			row["_blocked_reason"] = "privileged agent requires exposure approval"
		}
		out = append(out, row)
	}
	return out
}

func privilegedBotBlocked(bot map[string]any, loader *runtime.Loader) bool {
	if loader == nil || channels.ParseBoolValue(bot["outbound_only"], false) {
		return false
	}
	agentID, _ := bot["agent_id"].(string)
	agentID = strings.TrimSpace(agentID)
	if agentID == "" || channels.ParseBoolValue(bot["accept_privileged_exposure"], false) {
		return false
	}
	def := loader.Get(agentID)
	return tier.Compute(def, loader.Get) == tier.Privileged
}

func channelDiagnostics(spec channelSpec, cfg map[string]any, enabled, registered bool, st channels.AdapterStatus, bots []fiber.Map) []channelDiagnostic {
	var out []channelDiagnostic
	add := func(severity, message, remedy string) {
		out = append(out, channelDiagnostic{Severity: severity, Message: message, Remedy: remedy})
	}
	if spec.Always {
		return out
	}
	if cfg == nil || !enabled {
		add("info", "Channel is disabled.", "Enable it after saving required settings.")
		return out
	}
	for _, f := range spec.Fields {
		if !f.Required {
			continue
		}
		if channelSupportsBots(spec.ID) && len(bots) > 0 && !valuePresent(cfg[f.Key]) {
			continue
		}
		if f.Key == "agent_id" && spec.ID == "telegram" && channels.ParseBoolValue(cfg["outbound_only"], false) {
			continue
		}
		if !valuePresent(cfg[f.Key]) {
			add("fail", f.Label+" is missing.", "Open channel settings and fill this field.")
		}
	}
	if !registered {
		add("warn", "Adapter is not registered in the live gateway.", "Restart the gateway after saving channel settings.")
	} else if !st.Connected {
		detail := strings.TrimSpace(st.Detail)
		if detail == "" {
			detail = "adapter is offline"
		}
		add("warn", "Adapter is not connected: "+detail+".", "Check credentials, allowlists, network access, then restart or reconnect.")
	}
	if valuePresent(cfg["token"]) || valuePresent(cfg["bot_token"]) || valuePresent(cfg["access_token"]) {
		if !valuePresent(cfg["default_output_to"]) {
			add("info", "No default output destination is configured.", "Set a default output destination if cron agents should send here without per-agent schedule.output.to.")
		}
	}
	for _, bot := range bots {
		agentID, _ := bot["agent_id"].(string)
		adapterID, _ := bot["_adapter_id"].(string)
		connected, _ := bot["_connected"].(bool)
		outboundOnly := channels.ParseBoolValue(bot["outbound_only"], false)
		if !outboundOnly && strings.TrimSpace(agentID) == "" {
			add("fail", "Bot mapping "+adapterID+" has no agent.", "Select an agent for interactive bot mappings or mark the row send-only.")
		}
		if !connected {
			if reason, _ := bot["_blocked_reason"].(string); reason != "" {
				add("fail", "Bot mapping "+adapterID+" is blocked: "+reason+".", "Open the bot mapping, enable privileged exposure, save, then restart the gateway.")
			} else {
				add("warn", "Bot mapping "+adapterID+" is not connected.", "Restart the gateway or check that the bot token is valid.")
			}
		}
	}
	return out
}

func rawBotList(raw any) []map[string]any {
	switch list := raw.(type) {
	case []map[string]any:
		return list
	case []any:
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out
	default:
		return nil
	}
}

func channelAdapterID(channelID, agentID, botName string, index int, defaultReserved bool) string {
	if index == 0 && !defaultReserved {
		return channelID
	}
	suffix := sanitizeChannelID(agentID)
	if suffix == "" {
		suffix = sanitizeChannelID(botName)
	}
	if suffix == "" {
		suffix = strconv.Itoa(index + 1)
	}
	return channelID + "-" + suffix
}

func sanitizeChannelID(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	return b.String()
}

// handleListChannels returns every supported channel merged with its current
// config (secrets masked) and live connection status. This is an ARRAY so the
// GUI can iterate it directly.
func (s *Server) handleListChannels(c *fiber.Ctx) error {
	statuses := s.channels.Statuses()

	out := make([]fiber.Map, 0, len(channelSpecs))
	for _, spec := range channelSpecs {
		cfg := s.cfg.Channels[spec.ID] // may be nil

		enabled := spec.Always
		if v, ok := cfg["enabled"].(bool); ok {
			enabled = v
		}

		// Build masked settings view + flag whether anything is configured
		settings := make(fiber.Map, len(spec.Fields))
		configured := false
		for _, f := range spec.Fields {
			raw := cfg[f.Key]
			if valuePresent(raw) {
				configured = true
			}
			if f.Secret && valuePresent(raw) {
				settings[f.Key] = "***"
			} else {
				settings[f.Key] = displayChannelValue(raw)
			}
		}
		bots := maskChannelBots(spec, cfg, statuses, s.loader)
		if len(bots) > 0 {
			configured = true
		}

		st, registered := statuses[spec.ID]

		out = append(out, fiber.Map{
			"id":          spec.ID,
			"name":        spec.Name,
			"always":      spec.Always,
			"enabled":     enabled,
			"configured":  configured,
			"registered":  registered,
			"schema":      spec.Fields,
			"bot_schema":  spec.Fields,
			"multi_bot":   channelSupportsBots(spec.ID),
			"bots":        bots,
			"settings":    settings,
			"diagnostics": channelDiagnostics(spec, cfg, enabled, registered, st, bots),
			"status": fiber.Map{
				"connected": st.Connected,
				"detail":    st.Detail,
				"qr_code":   st.QRCode,
			},
		})
	}
	return c.JSON(fiber.Map{"channels": out})
}

// handleTestChannelDelivery sends a real outbound message through the live
// channel registry. It exists so operators can verify a channel destination
// from the same screen where they configure it, instead of guessing from logs.
func (s *Server) handleTestChannelDelivery(c *fiber.Ctx) error {
	id := strings.TrimSpace(c.Params("id"))
	if channelSpecByID(id) == nil {
		return s.errMsg(c, fiber.StatusNotFound, "unknown channel: "+id)
	}
	if s.channels == nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "channel registry is unavailable")
	}
	statuses := s.channels.Statuses()

	var req struct {
		AdapterID   string `json:"adapter_id"`
		To          string `json:"to"`
		Destination string `json:"destination"`
		ChatID      string `json:"chat_id"`
		ChannelID   string `json:"channel_id"`
		Text        string `json:"text"`
		Message     string `json:"message"`
	}
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&req); err != nil {
			return s.errJSON(c, fiber.StatusBadRequest, err)
		}
	}

	adapterID := strings.TrimSpace(req.AdapterID)
	if adapterID == "" {
		adapterID = id
	}
	cfg := s.cfg.Channels[id]
	to := firstNonBlank(req.To, req.Destination, req.ChatID, req.ChannelID)
	if to == "" {
		to = channelDefaultDestination(cfg, id, adapterID)
	}
	if to == "" && adapterID == "mobile" {
		to = "all"
	}
	if to == "" && adapterID != "webhook" && adapterID != "teams" && adapterID != "google_chat" {
		return s.errMsg(c, fiber.StatusBadRequest, "destination is required; provide to or configure default_output_to")
	}

	text := firstNonBlank(req.Text, req.Message)
	if text == "" {
		text = "Soulacy channel delivery test from " + adapterID + " at " + time.Now().Format(time.RFC3339)
	}
	if _, ok := statuses[adapterID]; !ok {
		return s.errMsg(c, fiber.StatusBadRequest, "channel "+adapterID+" is not registered; save settings and restart the gateway")
	}
	out := message.Message{
		ID:        uuid.New().String(),
		SessionID: "channel-test-" + uuid.New().String(),
		AgentID:   "channel-test",
		Channel:   adapterID,
		ThreadID:  to,
		UserID:    "operator",
		Username:  "operator",
		Role:      message.RoleAssistant,
		Parts:     message.Text(text),
		Metadata:  map[string]string{"source": "channels.test"},
		CreatedAt: time.Now().UTC(),
	}
	if err := s.channels.Send(c.UserContext(), out); err != nil {
		status := statuses[adapterID]
		diag := channels.DiagnoseDelivery(adapterID, to, true, status.Connected, err)
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"error":          "channel delivery test failed: " + err.Error(),
			"channel":        adapterID,
			"channel_family": id,
			"to":             to,
			"diagnosis":      diag,
		})
	}
	return c.JSON(fiber.Map{"ok": true, "channel": adapterID, "channel_family": id, "to": to})
}

// handleDiagnoseChannelDelivery is the "delivery doctor" behind each mapping's
// Diagnose button. Unlike /test (which returns a raw error on failure), this
// always returns 200 with a structured, plain-language Diagnosis: what happened
// and how to fix it. With {"dry": true} it only runs precondition checks
// (destination set? adapter registered? connected?) without sending a message.
func (s *Server) handleDiagnoseChannelDelivery(c *fiber.Ctx) error {
	id := strings.TrimSpace(c.Params("id"))
	if channelSpecByID(id) == nil {
		return s.errMsg(c, fiber.StatusNotFound, "unknown channel: "+id)
	}
	if s.channels == nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "channel registry is unavailable")
	}
	statuses := s.channels.Statuses()

	var req struct {
		AdapterID   string `json:"adapter_id"`
		To          string `json:"to"`
		Destination string `json:"destination"`
		ChatID      string `json:"chat_id"`
		ChannelID   string `json:"channel_id"`
		Text        string `json:"text"`
		Message     string `json:"message"`
		Dry         bool   `json:"dry"`
	}
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&req); err != nil {
			return s.errJSON(c, fiber.StatusBadRequest, err)
		}
	}

	adapterID := strings.TrimSpace(req.AdapterID)
	if adapterID == "" {
		adapterID = id
	}
	cfg := s.cfg.Channels[id]
	to := firstNonBlank(req.To, req.Destination, req.ChatID, req.ChannelID)
	if to == "" {
		to = channelDefaultDestination(cfg, id, adapterID)
	}

	status, registered := statuses[adapterID]

	respond := func(d channels.Diagnosis) error {
		return c.JSON(fiber.Map{
			"channel":        adapterID,
			"channel_family": id,
			"to":             to,
			"diagnosis":      d,
		})
	}

	// Precondition problems short-circuit before any send attempt.
	if to == "" && adapterID != "webhook" && adapterID != "teams" && adapterID != "google_chat" {
		return respond(channels.DiagnoseDelivery(adapterID, "", registered, status.Connected, nil))
	}
	if !registered {
		return respond(channels.DiagnoseDelivery(adapterID, to, false, false, nil))
	}
	if req.Dry {
		// No live send: report readiness only.
		return respond(channels.DiagnoseDelivery(adapterID, to, true, status.Connected, nil))
	}

	text := firstNonBlank(req.Text, req.Message)
	if text == "" {
		text = "Soulacy delivery doctor check from " + adapterID + " at " + time.Now().Format(time.RFC3339)
	}
	out := message.Message{
		ID:        uuid.New().String(),
		SessionID: "channel-diagnose-" + uuid.New().String(),
		AgentID:   "channel-diagnose",
		Channel:   adapterID,
		ThreadID:  to,
		UserID:    "operator",
		Username:  "operator",
		Role:      message.RoleAssistant,
		Parts:     message.Text(text),
		Metadata:  map[string]string{"source": "channels.diagnose"},
		CreatedAt: time.Now().UTC(),
	}
	sendErr := s.channels.Send(c.UserContext(), out)
	return respond(channels.DiagnoseDelivery(adapterID, to, true, status.Connected, sendErr))
}

func channelDefaultDestination(cfg map[string]any, channelID, adapterID string) string {
	if valuePresent(cfg["default_output_to"]) && (adapterID == "" || adapterID == channelID) {
		return strings.TrimSpace(fmt.Sprint(cfg["default_output_to"]))
	}
	hasDefaultBot := valuePresent(cfg["token"]) || valuePresent(cfg["bot_token"])
	for i, bot := range rawBotList(cfg["bots"]) {
		botAdapterID := channelAdapterID(channelID, cfgStringFromMap(bot, "agent_id"), cfgStringFromMap(bot, "bot_name"), i, hasDefaultBot)
		if botAdapterID == adapterID && valuePresent(bot["default_output_to"]) {
			return strings.TrimSpace(fmt.Sprint(bot["default_output_to"]))
		}
	}
	return ""
}

func cfgStringFromMap(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func firstNonBlank(values ...string) string {
	for _, value := range values {
		if s := strings.TrimSpace(value); s != "" {
			return s
		}
	}
	return ""
}

// handleUpdateChannel merges channel settings (and optional enabled flag) into
// config.yaml. Secret fields sent as "***" or empty are preserved (not clobbered).
func (s *Server) handleUpdateChannel(c *fiber.Ctx) error {
	id := c.Params("id")
	spec := channelSpecByID(id)
	if spec == nil {
		return s.errMsg(c, fiber.StatusNotFound, "unknown channel: "+id)
	}
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist channel settings")
	}

	var req struct {
		Enabled  *bool            `json:"enabled"`
		Settings map[string]any   `json:"settings"`
		Bots     []map[string]any `json:"bots"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if channelReferencesProtectedSystem(id, req.Settings, req.Bots) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "system agent is web-only and cannot be assigned to external channels",
		})
	}

	// Existing in-memory settings for this channel (source of truth for secrets we keep).
	existing := s.cfg.Channels[id]

	// Apply to on-disk config.
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errMsg(c, fiber.StatusInternalServerError, "read config: "+err.Error())
	}
	channelsMap := getOrCreateMap(raw, "channels")
	chMap := getOrCreateMap(channelsMap, id)

	if req.Enabled != nil {
		chMap["enabled"] = *req.Enabled
	}
	for _, f := range spec.Fields {
		rawVal, present := req.Settings[f.Key]
		if !present {
			continue
		}
		var val string
		switch v := rawVal.(type) {
		case bool:
			val = strconv.FormatBool(v)
		case string:
			val = v
		case nil:
			val = ""
		default:
			val = fmt.Sprint(v)
		}
		// Preserve a secret when the client sends back the mask or blank.
		if f.Secret && (val == "" || val == "***") {
			if prev, ok := existing[f.Key].(string); ok && prev != "" {
				chMap[f.Key] = prev
			}
			continue
		}
		chMap[f.Key] = normalizeChannelValue(f.Key, val)
	}
	if req.Bots != nil {
		if len(req.Bots) == 0 {
			delete(chMap, "bots")
		} else if !channelSupportsBots(id) {
			return s.errMsg(c, fiber.StatusBadRequest, id+" does not support multiple bot mappings")
		} else {
			chMap["bots"] = normalizeChannelBots(*spec, req.Bots, existing["bots"])
		}
	}
	if channelMapReferencesProtectedSystem(id, chMap) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "system agent is web-only and cannot be assigned to external channels",
		})
	}

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errMsg(c, fiber.StatusInternalServerError, "write config: "+err.Error())
	}

	// Mirror into the live in-memory config so the list reflects changes pre-restart.
	s.applyChannelToMemory(id, chMap)

	s.log.Info("channel settings updated via API", zap.String("channel", id))
	details := map[string]any{
		"enabled_changed": auditBoolPtrSet(req.Enabled),
		"setting_keys":    channelSettingKeys(req.Settings, spec),
	}
	if req.Bots != nil {
		details["bots_changed"] = true
		details["bots_count"] = len(req.Bots)
	}
	s.recordAdminAudit(c, "channel.update", "channel", id, "ok", details)
	return c.JSON(fiber.Map{
		"ok":      true,
		"message": "Channel saved. Restart the gateway to connect/disconnect adapters.",
	})
}

func (s *Server) handleStartWhatsAppWebPairing(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist WhatsApp Web settings")
	}
	var req struct {
		AgentID          string `json:"agent_id"`
		TriggerPhrase    string `json:"trigger_phrase"`
		IgnoreGroups     *bool  `json:"ignore_groups"`
		AllowedChatIDs   string `json:"allowed_chat_ids"`
		AllowedSenderIDs string `json:"allowed_sender_ids"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	agentID := strings.TrimSpace(req.AgentID)
	if agentID == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "agent_id is required")
	}
	if isProtectedSystemAgent(agentID) {
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{
			"error": "system agent is web-only and cannot be assigned to WhatsApp Web",
		})
	}
	if s.loader.Get(agentID) == nil {
		return s.errMsg(c, fiber.StatusBadRequest, "unknown agent: "+agentID)
	}

	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errMsg(c, fiber.StatusInternalServerError, "read config: "+err.Error())
	}
	chMap := getOrCreateMap(getOrCreateMap(raw, "channels"), "whatsapp_web")
	chMap["enabled"] = true
	chMap["agent_id"] = agentID
	// NOTE: cfgMapStr (not fmt.Sprint) — a missing key is nil and
	// fmt.Sprint(nil) == "<nil>", which silently skipped every default on
	// FRESH configs (the "mkdir : no such file or directory" pair failure).
	if cfgMapStr(chMap, "command") == "" {
		chMap["command"] = "node"
	}
	if cfgMapStr(chMap, "session_dir") == "" {
		base := filepath.Dir(s.cfg.Memory.Dir)
		if base == "." || base == "" {
			base = filepath.Dir(s.cfgPath)
		}
		chMap["session_dir"] = filepath.Join(base, "whatsapp-web")
	}
	// The sidecar script + its Baileys dependency must exist for INSTALLED
	// binaries, not just repo checkouts: materialise the embedded script
	// into the session dir and npm-install the dependency next to it when
	// the configured args are absent or point at a missing file.
	sessionDirVal := cfgMapStr(chMap, "session_dir")
	if sessionDirVal == "" {
		return s.errMsg(c, fiber.StatusInternalServerError, "whatsapp_web: session_dir could not be resolved")
	}
	existingArgs := parseStringListValue(chMap["args"])
	switch {
	case len(existingArgs) == 0 || !pathExists(existingArgs[0]):
		scriptPath, serr := wawebchan.EnsureSidecarScript(sessionDirVal)
		if serr != nil {
			return s.errMsg(c, fiber.StatusInternalServerError, serr.Error())
		}
		chMap["args"] = []string{scriptPath}
	case filepath.Base(existingArgs[0]) == wawebchan.SidecarScriptName:
		// Managed script: re-sync its content so binary upgrades actually
		// ship sidecar fixes (the file existing must not freeze it forever).
		if _, serr := wawebchan.EnsureSidecarScript(filepath.Dir(existingArgs[0])); serr != nil {
			return s.errMsg(c, fiber.StatusInternalServerError, serr.Error())
		}
	}
	if scriptArgs := parseStringListValue(chMap["args"]); len(scriptArgs) > 0 {
		if berr := wawebchan.EnsureBaileys(c.Context(), filepath.Dir(scriptArgs[0])); berr != nil {
			return s.errMsg(c, fiber.StatusInternalServerError, berr.Error())
		}
	}
	if cfgMapStr(chMap, "account_id") == "" {
		chMap["account_id"] = "default"
	}
	if cfgMapStr(chMap, "bot_name") == "" {
		chMap["bot_name"] = "WhatsApp Web"
	}
	if strings.TrimSpace(req.TriggerPhrase) != "" {
		chMap["trigger_phrase"] = strings.TrimSpace(req.TriggerPhrase)
	} else if cfgMapStr(chMap, "trigger_phrase") == "" {
		chMap["trigger_phrase"] = "!soulacy"
	}
	if req.IgnoreGroups != nil {
		chMap["ignore_groups"] = *req.IgnoreGroups
	} else if _, ok := chMap["ignore_groups"]; !ok {
		chMap["ignore_groups"] = true
	}
	if strings.TrimSpace(req.AllowedChatIDs) != "" {
		chMap["allowed_chat_ids"] = strings.TrimSpace(req.AllowedChatIDs)
	}
	if strings.TrimSpace(req.AllowedSenderIDs) != "" {
		chMap["allowed_sender_ids"] = strings.TrimSpace(req.AllowedSenderIDs)
	}

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errMsg(c, fiber.StatusInternalServerError, "write config: "+err.Error())
	}
	s.applyChannelToMemory("whatsapp_web", chMap)

	command, _ := chMap["command"].(string)
	args := parseStringListValue(chMap["args"])
	sessionDir, _ := chMap["session_dir"].(string)
	accountID, _ := chMap["account_id"].(string)
	activation := channels.ActivationPolicy{
		TriggerPhrase:    strings.TrimSpace(fmt.Sprint(chMap["trigger_phrase"])),
		IgnoreGroups:     parseBoolValue(chMap["ignore_groups"], true),
		AllowedThreadIDs: parseDelimitedStringList(chMap["allowed_chat_ids"]),
		AllowedUserIDs:   parseDelimitedStringList(chMap["allowed_sender_ids"]),
	}
	adapter := wawebchan.New("whatsapp_web", command, args, sessionDir, agentID, accountID, activation, s.log)
	if err := s.channels.StartAdapter(context.Background(), adapter); err != nil {
		return s.errMsg(c, fiber.StatusInternalServerError, "start WhatsApp Web sidecar: "+err.Error())
	}

	return c.JSON(fiber.Map{
		"ok":      true,
		"message": "WhatsApp Web pairing started. Scan the QR when it appears.",
	})
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// cfgMapStr returns a trimmed string value from a raw config map. Missing
// keys and non-string values yield "" (unlike fmt.Sprint, which renders nil
// as "<nil>" and silently defeats empty-checks).
func cfgMapStr(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

func parseStringListValue(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case string:
		return strings.Fields(v)
	default:
		return nil
	}
}

func parseDelimitedStringList(raw any) []string {
	switch v := raw.(type) {
	case []string:
		return parseStringListValue(v)
	case []any:
		return parseStringListValue(v)
	case string:
		parts := strings.FieldsFunc(v, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\t'
		})
		out := make([]string, 0, len(parts))
		for _, p := range parts {
			p = strings.TrimSpace(p)
			if p != "" {
				out = append(out, p)
			}
		}
		return out
	default:
		return nil
	}
}

func parseBoolValue(raw any, fallback bool) bool {
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "yes", "1", "on":
			return true
		case "false", "no", "0", "off":
			return false
		}
	}
	return fallback
}

// applyChannelToMemory copies a freshly-written channel config block into the
// live config so GET /channels reflects it without a restart.
func (s *Server) applyChannelToMemory(id string, chMap map[string]any) {
	if s.cfg.Channels == nil {
		s.cfg.Channels = map[string]map[string]any{}
	}
	merged := map[string]any{}
	for k, v := range chMap {
		merged[k] = v
	}
	s.cfg.Channels[id] = merged
}

func (s *Server) setChannelEnabled(c *fiber.Ctx, enabled bool) error {
	id := c.Params("id")
	spec := channelSpecByID(id)
	if spec == nil {
		return s.errMsg(c, fiber.StatusNotFound, "unknown channel: "+id)
	}
	if spec.Always {
		return s.errMsg(c, fiber.StatusBadRequest, id+" is always enabled")
	}
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	chMap := getOrCreateMap(getOrCreateMap(raw, "channels"), id)
	chMap["enabled"] = enabled
	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.applyChannelToMemory(id, chMap)
	action := "channel.disable"
	if enabled {
		action = "channel.enable"
	}
	s.recordAdminAudit(c, action, "channel", id, "ok", map[string]any{"enabled": enabled})
	return c.JSON(fiber.Map{
		"ok":      true,
		"id":      id,
		"enabled": enabled,
		"message": "Saved. Restart the gateway to apply.",
	})
}

func (s *Server) handleEnableChannel(c *fiber.Ctx) error  { return s.setChannelEnabled(c, true) }
func (s *Server) handleDisableChannel(c *fiber.Ctx) error { return s.setChannelEnabled(c, false) }

// --- Schedule ---
