// api_mcp.go — REST API handlers for MCP servers and registry provisioning.
// Split from api.go; behavior unchanged.
package gateway

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/builder"
	"github.com/soulacy/soulacy/internal/mcp"
	"github.com/soulacy/soulacy/internal/netguard"
	"github.com/soulacy/soulacy/internal/redact"
	"github.com/soulacy/soulacy/internal/secrets"
)

// handleListMCP returns the configured MCP servers with connection status and
// each server's tool list. Used by the MCP page in the GUI.
func (s *Server) handleListMCP(c *fiber.Ctx) error {
	if s.mcp == nil {
		return c.JSON(fiber.Map{"servers": []any{}, "note": "MCP not initialised"})
	}
	return c.JSON(fiber.Map{"servers": redactMCPServers(s.mcp.ServersSnapshot())})
}

const openNotebookMCPID = "open-notebook"

// redactMCPServers masks the credential-bearing fields of an MCP server before
// the status list leaves the process.
//
// An MCP server is configured with `env` and `headers` — which is where its
// GITHUB_TOKEN or `Authorization: Bearer sk-…` lives — and the snapshot
// returned them verbatim to anyone holding mcp:read, a permission the VIEWER
// role has. The channels list and the providers list have both redacted for
// this exact reason (see safeChannelsView); the MCP list did not.
//
// Names are kept and values masked: an operator debugging a server needs to see
// THAT a token is configured, never what it is.
func redactMCPServers(servers []mcp.ServerStatus) []mcp.ServerStatus {
	out := make([]mcp.ServerStatus, 0, len(servers))
	for _, srv := range servers {
		srv.Env = maskValues(srv.Env)
		srv.Headers = maskValues(srv.Headers)
		out = append(out, srv)
	}
	return out
}

// maskValues copies a map, replacing every non-empty value with "***". Every
// value is masked rather than only the secret-looking ones: an MCP server's env
// is arbitrary operator-supplied configuration, so there is no reliable way to
// tell a credential from a setting, and guessing wrong leaks the credential.
func maskValues(m map[string]string) map[string]string {
	if len(m) == 0 {
		return m
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		if strings.TrimSpace(v) == "" {
			out[k] = v
			continue
		}
		out[k] = "***"
	}
	return out
}

// mcpServerBody is the shape the GUI POSTs/PATCHes to add or edit an MCP
// server. Mirrors config.MCPServerConfig with JSON tags so the same payload
// can be re-marshalled back into YAML cleanly.
type mcpServerBody struct {
	ID            string            `json:"id"`
	Transport     string            `json:"transport"`
	Command       string            `json:"command"`
	Args          []string          `json:"args"`
	Env           map[string]string `json:"env"`
	EnvSecretRefs map[string]string `json:"env_secret_refs"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	Query         map[string]string `json:"query"`
	Auth          mcpAuthBody       `json:"auth"`
	AuthSecret    string            `json:"auth_secret"` // write-only; moved to the encrypted vault
	Timeout       string            `json:"timeout"`
	PublicOnly    bool              `json:"-"`
	ManagedOnly   bool              `json:"-"`
	// KeepsProcesses exempts the server from the per-call process janitor.
	// Set it for a server whose child process is its state — a browser server
	// loses its page to the janitor otherwise.
	KeepsProcesses bool `json:"keeps_processes"`
}

type mcpAuthBody struct {
	Type            string   `json:"type"`
	Header          string   `json:"header"`
	Scheme          string   `json:"scheme"`
	SecretRef       string   `json:"secret_ref"`
	TokenURL        string   `json:"token_url"`
	ClientID        string   `json:"client_id"`
	ClientSecretRef string   `json:"client_secret_ref"`
	Scopes          []string `json:"scopes"`
	Audience        string   `json:"audience"`
	Resource        string   `json:"resource"`
}

func (a mcpAuthBody) toMCP() mcp.AuthConfig {
	return mcp.AuthConfig{
		Type: a.Type, Header: a.Header, Scheme: a.Scheme, SecretRef: a.SecretRef,
		TokenURL: a.TokenURL, ClientID: a.ClientID, ClientSecretRef: a.ClientSecretRef,
		Scopes: a.Scopes, Audience: a.Audience,
		Resource: a.Resource,
	}
}

func parseMCPTimeout(raw string) (time.Duration, error) {
	if strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < time.Second || d > 10*time.Minute {
		return 0, fmt.Errorf("timeout must be a duration between 1s and 10m (for example, 60s)")
	}
	return d, nil
}

// validateMCPServer enforces the per-transport invariants. Returns "" on success
// or a user-facing error string on failure (so the GUI can surface it inline).
func validateMCPServer(body mcpServerBody) string {
	t := strings.ToLower(strings.TrimSpace(body.Transport))
	switch t {
	case "", "stdio":
		if strings.TrimSpace(body.Command) == "" {
			return "stdio transport requires a `command` (e.g. 'npx' or '/usr/local/bin/server')"
		}
		for envName, secretRef := range body.EnvSecretRefs {
			if !mcpEnvironmentNamePattern.MatchString(envName) {
				return fmt.Sprintf("invalid environment variable name %q", envName)
			}
			if strings.TrimSpace(secretRef) == "" {
				return fmt.Sprintf("environment variable %q requires a vault secret reference", envName)
			}
		}
	case "http", "https":
		if strings.TrimSpace(body.URL) == "" {
			return "http transport requires a `url`"
		}
		u, err := url.ParseRequestURI(body.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return "http transport requires a valid http:// or https:// URL"
		}
		if u.User != nil {
			return "credentials must not be embedded in the URL; use Authentication"
		}
		for key := range body.Query {
			if redact.SecretKeyName(key) {
				return fmt.Sprintf("query parameter %q looks sensitive; use Authentication or Headers instead", key)
			}
		}
		kind := strings.ToLower(strings.TrimSpace(body.Auth.Type))
		switch kind {
		case "", "none":
		case "bearer", "api_key":
			if body.Auth.SecretRef == "" && body.AuthSecret == "" {
				return "authentication requires a saved secret or a new credential"
			}
		case "oauth_client_credentials":
			if body.Auth.TokenURL == "" || body.Auth.ClientID == "" {
				return "OAuth client credentials requires a token URL and client ID"
			}
			tokenURL, err := url.ParseRequestURI(body.Auth.TokenURL)
			if err != nil || (tokenURL.Scheme != "http" && tokenURL.Scheme != "https") || tokenURL.Host == "" || tokenURL.User != nil {
				return "OAuth token URL must be a valid http:// or https:// URL without embedded credentials"
			}
			if body.Auth.ClientSecretRef == "" && body.AuthSecret == "" {
				return "OAuth client credentials requires a saved client secret or a new client secret"
			}
		case "oauth_authorization_code":
			if body.Auth.TokenURL == "" || body.Auth.ClientID == "" || body.Auth.SecretRef == "" {
				return "OAuth authorization requires a completed browser sign-in"
			}
			tokenURL, err := url.ParseRequestURI(body.Auth.TokenURL)
			if err != nil || tokenURL.Scheme != "https" || tokenURL.Host == "" || tokenURL.User != nil {
				return "OAuth token URL must be a valid HTTPS URL without embedded credentials"
			}
		default:
			return fmt.Sprintf("unknown authentication type %q", body.Auth.Type)
		}
		if _, err := parseMCPTimeout(body.Timeout); err != nil {
			return err.Error()
		}
	default:
		return fmt.Sprintf("unknown transport %q — expected stdio or http", body.Transport)
	}
	return ""
}

// mcpBodyToServerConfig converts an mcpServerBody to an mcp.ServerConfig for
// hot-adding to the live client.
func mcpBodyToServerConfig(body mcpServerBody) mcp.ServerConfig {
	timeout, _ := parseMCPTimeout(body.Timeout)
	return mcp.ServerConfig{
		Transport:      body.Transport,
		Command:        body.Command,
		Args:           body.Args,
		Env:            body.Env,
		EnvSecretRefs:  body.EnvSecretRefs,
		URL:            body.URL,
		Headers:        body.Headers,
		Query:          body.Query,
		Auth:           body.Auth.toMCP(),
		Timeout:        timeout,
		PublicOnly:     body.PublicOnly,
		KeepsProcesses: body.KeepsProcesses,
	}
}

func (s *Server) saveMCPAuthSecret(c *fiber.Ctx, body *mcpServerBody) error {
	if body == nil || body.AuthSecret == "" {
		return nil
	}
	mgr := secrets.New(s.CredentialVault())
	if !mgr.Enabled() {
		return fmt.Errorf("encrypted secret store is unavailable")
	}
	ref := body.Auth.SecretRef
	if strings.EqualFold(body.Auth.Type, "oauth_client_credentials") {
		ref = body.Auth.ClientSecretRef
		if ref == "" {
			ref = "mcp." + body.ID + ".client_secret"
		}
		body.Auth.ClientSecretRef = ref
	} else {
		if ref == "" {
			ref = "mcp." + body.ID + ".credential"
		}
		body.Auth.SecretRef = ref
	}
	if err := mgr.Set(c.Context(), ref, body.AuthSecret); err != nil {
		return err
	}
	body.AuthSecret = ""
	return nil
}

func (s *Server) mcpSecretResolver(overrideRef, overrideValue string) func(context.Context, string) (string, error) {
	return func(ctx context.Context, ref string) (string, error) {
		if overrideValue != "" && ref == overrideRef {
			return overrideValue, nil
		}
		if value, ok := secrets.New(s.CredentialVault()).Get(ctx, ref); ok {
			return value, nil
		}
		return "", fmt.Errorf("MCP secret %q is not set", ref)
	}
}

func (s *Server) restoreMaskedMCPBody(body *mcpServerBody) {
	if body == nil || body.ID == "" || s.cfgPath == "" {
		return
	}
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return
	}
	mcpMap, _ := raw["mcp"].(map[string]any)
	servers, _ := mcpMap["servers"].(map[string]any)
	old, _ := servers[body.ID].(map[string]any)
	if old == nil {
		return
	}
	body.Env = preserveMaskedMCPValues(body.Env, old["env"])
	body.Headers = preserveMaskedMCPValues(body.Headers, old["headers"])
}

// handleCreateMCPServer adds a new MCP server to config.yaml and hot-connects
// it immediately — no gateway restart required.
func (s *Server) handleCreateMCPServer(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	var body mcpServerBody
	if err := c.BodyParser(&body); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	id := strings.TrimSpace(body.ID)
	if id == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "id is required")
	}
	if !validMCPID(id) {
		return s.errMsg(c, fiber.StatusBadRequest, "id may contain only letters, digits, '-' and '_'")
	}
	body.ID = id
	if msg := validateMCPServer(body); msg != "" {
		return s.errMsg(c, fiber.StatusBadRequest, msg)
	}
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	mcpMap := getOrCreateMap(raw, "mcp")
	serversMap := getOrCreateMap(mcpMap, "servers")
	if _, exists := serversMap[id]; exists {
		return s.errMsg(c, fiber.StatusConflict, fmt.Sprintf("server %q already exists; use PATCH to edit", id))
	}
	if err := s.saveMCPAuthSecret(c, &body); err != nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, err.Error())
	}
	serversMap[id] = mcpServerToYAML(body)

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.log.Info("mcp server created", zap.String("server", id))

	// Hot-connect: start the server live without a restart.
	connectErr := ""
	if s.mcp != nil {
		if err := s.mcp.AddServer(id, mcpBodyToServerConfig(body)); err != nil {
			connectErr = err.Error()
		}
	}

	resp := fiber.Map{"ok": true, "id": id, "restart_needed": false, "message": "Connected."}
	if connectErr != "" {
		resp["message"] = "Saved, but could not connect: " + connectErr
		resp["connect_error"] = connectErr
	}
	return c.Status(fiber.StatusCreated).JSON(resp)
}

// handlePutOwnedMCPServer is the idempotent CLI registration route. Personal
// mode owns a single workspace, so "own" resolves to that workspace. Shared
// editions retain the contract while applying tenant scoping in their store.
func (s *Server) handlePutOwnedMCPServer(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	id := strings.TrimSpace(c.Params("id"))
	if !validMCPID(id) {
		return s.errMsg(c, fiber.StatusBadRequest, "id may contain only letters, digits, '-' and '_'")
	}
	var body mcpServerBody
	if err := c.BodyParser(&body); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	body.ID = id
	if msg := validateMCPServer(body); msg != "" {
		return s.errMsg(c, fiber.StatusBadRequest, msg)
	}
	if s.mcpRegistrationPolicy != nil {
		if err := s.mcpRegistrationPolicy(strings.ToLower(strings.TrimSpace(body.Transport)), strings.TrimSpace(body.URL), strings.TrimSpace(body.Command)); err != nil {
			return s.errMsg(c, fiber.StatusForbidden, err.Error())
		}
	}
	if err := s.validateRemoteMCPBoundary(body); err != nil {
		return s.errMsg(c, fiber.StatusForbidden, err.Error())
	}
	if strings.EqualFold(strings.TrimSpace(body.Transport), "stdio") || strings.TrimSpace(body.Transport) == "" {
		body.ManagedOnly = true
	} else {
		body.PublicOnly = true
	}
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	mcpMap := getOrCreateMap(raw, "mcp")
	servers := getOrCreateMap(mcpMap, "servers")
	old, existed := servers[id]
	if oldMap, ok := old.(map[string]any); ok {
		body.Env = preserveMaskedMCPValues(body.Env, oldMap["env"])
		body.Headers = preserveMaskedMCPValues(body.Headers, oldMap["headers"])
	}
	if err := s.saveMCPAuthSecret(c, &body); err != nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, err.Error())
	}
	servers[id] = mcpServerToYAML(body)
	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	connectErr := ""
	if s.mcp != nil {
		hotCfg := mcpBodyToServerConfig(body)
		if body.ManagedOnly {
			hotCfg.ManagedRoot = filepath.Join(filepath.Dir(s.cfgPath), "mcp-servers")
		}
		if err := s.mcp.AddServer(id, hotCfg); err != nil {
			connectErr = err.Error()
		}
	}
	status := fiber.StatusCreated
	message := "Registered and connected."
	if existed {
		status = fiber.StatusOK
		message = "Updated and reconnected."
	}
	resp := fiber.Map{"ok": true, "id": id, "created": !existed, "restart_needed": false, "message": message}
	if connectErr != "" {
		resp["message"] = "Saved, but could not connect: " + connectErr
		resp["connect_error"] = connectErr
	}
	return c.Status(status).JSON(resp)
}

// validateRemoteMCPBoundary applies the Personal-edition baseline before an
// extension can reach config or process startup. Shared editions add stricter
// policy through SetMCPRegistrationPolicy.
func (s *Server) validateRemoteMCPBoundary(body mcpServerBody) error {
	transport := strings.ToLower(strings.TrimSpace(body.Transport))
	if transport == "http" || transport == "https" {
		u, err := url.Parse(strings.TrimSpace(body.URL))
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil {
			return fmt.Errorf("remote HTTP MCP endpoints must use HTTPS without embedded credentials")
		}
		if err := netguard.CheckPublic(body.URL); err != nil {
			return fmt.Errorf("remote HTTP MCP endpoint failed the public-network check: %w", err)
		}
		return nil
	}

	command := strings.TrimSpace(body.Command)
	if !filepath.IsAbs(command) {
		return fmt.Errorf("remote stdio MCP commands must use an absolute executable path under the managed mcp-servers directory")
	}
	if s.cfgPath == "" {
		return fmt.Errorf("remote stdio MCP registration requires a writable workspace")
	}
	managedRoot := filepath.Join(filepath.Dir(s.cfgPath), "mcp-servers")
	resolvedRoot, err := filepath.EvalSymlinks(managedRoot)
	if err != nil {
		return fmt.Errorf("resolve managed MCP directory: %w", err)
	}
	resolvedCommand, err := filepath.EvalSymlinks(command)
	if err != nil {
		return fmt.Errorf("remote stdio MCP executable cannot be resolved: %w", err)
	}
	rel, err := filepath.Rel(resolvedRoot, resolvedCommand)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("remote stdio MCP executable must remain under %s", resolvedRoot)
	}
	info, err := os.Stat(resolvedCommand)
	if err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return fmt.Errorf("remote stdio MCP command must resolve to an executable file under %s", resolvedRoot)
	}
	return nil
}

// handleUpdateMCPServer overwrites an existing MCP server config in
// config.yaml. The id in the URL is authoritative — body.id is ignored if set.
func (s *Server) handleUpdateMCPServer(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	id := c.Params("id")
	if id == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "id path parameter is required")
	}
	var body mcpServerBody
	if err := c.BodyParser(&body); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	body.ID = id // URL wins
	if msg := validateMCPServer(body); msg != "" {
		return s.errMsg(c, fiber.StatusBadRequest, msg)
	}
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	mcpMap := getOrCreateMap(raw, "mcp")
	serversMap := getOrCreateMap(mcpMap, "servers")
	if _, exists := serversMap[id]; !exists {
		return s.errMsg(c, fiber.StatusNotFound, fmt.Sprintf("server %q not found", id))
	}
	if err := s.saveMCPAuthSecret(c, &body); err != nil {
		return s.errMsg(c, fiber.StatusServiceUnavailable, err.Error())
	}
	if old, ok := serversMap[id].(map[string]any); ok {
		body.Env = preserveMaskedMCPValues(body.Env, old["env"])
		body.Headers = preserveMaskedMCPValues(body.Headers, old["headers"])
	}
	serversMap[id] = mcpServerToYAML(body)

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.log.Info("mcp server updated", zap.String("server", id))

	// Hot-reconnect: remove old process, start updated one.
	connectErr := ""
	if s.mcp != nil {
		if err := s.mcp.AddServer(id, mcpBodyToServerConfig(body)); err != nil {
			connectErr = err.Error()
		}
	}

	resp := fiber.Map{"ok": true, "id": id, "restart_needed": false, "message": "Updated and reconnected."}
	if connectErr != "" {
		resp["message"] = "Saved, but could not reconnect: " + connectErr
		resp["connect_error"] = connectErr
	}
	return c.JSON(resp)
}

// handleDeleteMCPServer removes an MCP server from config.yaml.
func (s *Server) handleDeleteMCPServer(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	id := c.Params("id")
	if id == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "id is required")
	}

	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	if mcpMap, ok := raw["mcp"].(map[string]any); ok {
		if serversMap, ok := mcpMap["servers"].(map[string]any); ok {
			delete(serversMap, id)
		}
	}
	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.log.Info("mcp server deleted", zap.String("server", id))

	// Hot-disconnect: stop the process immediately.
	if s.mcp != nil {
		_ = s.mcp.RemoveServer(id)
	}

	return c.JSON(fiber.Map{
		"ok":             true,
		"id":             id,
		"restart_needed": false,
		"message":        "Removed and disconnected.",
	})
}

// handleTestMCPServer attempts a minimal reachability check WITHOUT modifying
// any state. For stdio it confirms the executable resolves on PATH; for http
// it issues a HEAD request with a short timeout. Returns ok=true on success
// so the GUI can show a green checkmark before the user clicks Save.
func (s *Server) handleTestMCPServer(c *fiber.Ctx) error {
	var body mcpServerBody
	if err := c.BodyParser(&body); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	s.restoreMaskedMCPBody(&body)
	if msg := validateMCPServer(body); msg != "" {
		// Preserve the test endpoint's established contract for malformed remote
		// URLs: a syntactically valid test request returns 200 + ok=false so the
		// modal can render the result inline instead of treating it as API failure.
		if strings.Contains(msg, "valid http:// or https:// URL") {
			return c.JSON(fiber.Map{"ok": false, "error": msg})
		}
		return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": msg})
	}

	transport := strings.ToLower(strings.TrimSpace(body.Transport))
	switch transport {
	case "", "stdio":
		// LookPath returns the resolved path if the command exists. Doesn't run it.
		path, err := exec.LookPath(body.Command)
		if err != nil {
			return c.JSON(fiber.Map{
				"ok":      false,
				"error":   fmt.Sprintf("command %q not found in PATH", body.Command),
				"details": err.Error(),
			})
		}
		return c.JSON(fiber.Map{"ok": true, "resolved_command": path})
	case "http", "https":
		ref := body.Auth.SecretRef
		if strings.EqualFold(body.Auth.Type, "oauth_client_credentials") {
			ref = body.Auth.ClientSecretRef
		}
		probeTimeout := s.httpRequestTimeout()
		if configured := mcpBodyToServerConfig(body).Timeout; configured > 0 && configured < probeTimeout {
			probeTimeout = configured
		}
		ctx, cancel := context.WithTimeout(c.Context(), probeTimeout)
		defer cancel()
		res, err := mcp.ProbeHTTP(ctx, mcpBodyToServerConfig(body), s.mcpSecretResolver(ref, body.AuthSecret))
		if err != nil {
			return c.JSON(fiber.Map{"ok": false, "error": err.Error()})
		}
		// Say what was actually proven. Many servers accept the handshake and
		// tools/list anonymously and only check the credential on tools/call,
		// so a green tick here would otherwise vouch for a key nobody looked at.
		resp := fiber.Map{"ok": true, "tools": res.Tools}
		kind := strings.ToLower(strings.TrimSpace(body.Auth.Type))
		switch {
		case kind == "" || kind == "none":
			resp["message"] = fmt.Sprintf("MCP handshake succeeded · %d tools", res.Tools)
		case res.CredentialChecked:
			resp["credential_verified"] = true
			resp["message"] = fmt.Sprintf("MCP handshake succeeded and the credential was accepted · %d tools", res.Tools)
		default:
			resp["credential_verified"] = false
			resp["message"] = fmt.Sprintf("Reachable (%d tools), but this server accepts the handshake without a credential, so yours could not be verified — it is only checked on the first tool call. Make sure the header name is what the server expects (usually Authorization).", res.Tools)
		}
		return c.JSON(resp)
	}
	return c.Status(fiber.StatusBadRequest).JSON(fiber.Map{"ok": false, "error": "unknown transport"})
}

// mcpServerToYAML renders an mcpServerBody as the YAML-friendly map shape
// that ends up in config.yaml.
func mcpServerToYAML(body mcpServerBody) map[string]any {
	t := strings.ToLower(strings.TrimSpace(body.Transport))
	if t == "" {
		t = "stdio"
	}
	out := map[string]any{"transport": t}
	if body.PublicOnly {
		out["public_only"] = true
	}
	if body.ManagedOnly {
		out["managed_only"] = true
	}
	if body.KeepsProcesses {
		out["keeps_processes"] = true
	}
	if t == "stdio" {
		if body.Command != "" {
			out["command"] = body.Command
		}
		if len(body.Args) > 0 {
			args := make([]any, len(body.Args))
			for i, a := range body.Args {
				args[i] = a
			}
			out["args"] = args
		}
		if len(body.Env) > 0 {
			out["env"] = mapToAny(body.Env)
		}
		if len(body.EnvSecretRefs) > 0 {
			out["env_secret_refs"] = mapToAny(body.EnvSecretRefs)
		}
	} else {
		if body.URL != "" {
			out["url"] = body.URL
		}
		if len(body.Headers) > 0 {
			out["headers"] = mapToAny(body.Headers)
		}
		if len(body.Query) > 0 {
			out["query"] = mapToAny(body.Query)
		}
		if strings.TrimSpace(body.Auth.Type) != "" && !strings.EqualFold(body.Auth.Type, "none") {
			auth := map[string]any{"type": strings.ToLower(strings.TrimSpace(body.Auth.Type))}
			if body.Auth.Header != "" {
				auth["header"] = body.Auth.Header
			}
			if body.Auth.Scheme != "" {
				auth["scheme"] = body.Auth.Scheme
			}
			if body.Auth.SecretRef != "" {
				auth["secret_ref"] = body.Auth.SecretRef
			}
			if body.Auth.TokenURL != "" {
				auth["token_url"] = body.Auth.TokenURL
			}
			if body.Auth.ClientID != "" {
				auth["client_id"] = body.Auth.ClientID
			}
			if body.Auth.ClientSecretRef != "" {
				auth["client_secret_ref"] = body.Auth.ClientSecretRef
			}
			if len(body.Auth.Scopes) > 0 {
				auth["scopes"] = body.Auth.Scopes
			}
			if body.Auth.Audience != "" {
				auth["audience"] = body.Auth.Audience
			}
			if body.Auth.Resource != "" {
				auth["resource"] = body.Auth.Resource
			}
			out["auth"] = auth
		}
		if strings.TrimSpace(body.Timeout) != "" {
			out["timeout"] = body.Timeout
		}
	}
	return out
}

// mapToAny widens map[string]string → map[string]any so YAML serializes it
// as a plain map.
func mapToAny(m map[string]string) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func preserveMaskedMCPValues(in map[string]string, raw any) map[string]string {
	if len(in) == 0 || raw == nil {
		return in
	}
	old := map[string]string{}
	switch values := raw.(type) {
	case map[string]any:
		for key, value := range values {
			old[key] = fmt.Sprint(value)
		}
	case map[string]string:
		old = values
	}
	for key, value := range in {
		if value == "***" {
			if previous, ok := old[key]; ok {
				in[key] = previous
			}
		}
	}
	return in
}

// handleProvisionGlama fetches an MCP server spec from the Glama registry and
// writes it to config.yaml in one shot — no manual copy-pasting required.
//
// POST /api/v1/mcp/provision-glama
//
// Request:
//
//	{
//	  "glama_url": "https://glama.ai/mcp/servers/adamzaidi/icloud-mcp",
//	  "env": { "IMAP_USER": "you@icloud.com", "IMAP_PASSWORD": "xxxx-xxxx-xxxx-xxxx" }
//	}
//
// Response (env fields missing — returns what's required):
//
//	{ "ok": false, "spec": {...}, "env_required": ["IMAP_USER","IMAP_PASSWORD"] }
//
// Response (saved successfully):
//
//	{ "ok": true, "id": "icloud-mcp", "restart_needed": true, "message": "..." }
func (s *Server) handleProvisionGlama(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "config file path unknown — cannot persist",
		})
	}

	var body struct {
		GlamaURL string            `json:"glama_url"`
		Env      map[string]string `json:"env"`
	}
	if err := c.BodyParser(&body); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if strings.TrimSpace(body.GlamaURL) == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "glama_url is required")
	}

	// Fetch the spec from Glama (4s timeout inside FetchGlamaServer).
	spec, err := builder.FetchGlamaServer(body.GlamaURL)
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"error": "could not fetch Glama server spec: " + err.Error(),
		})
	}

	// Collect required env vars that are missing from the request.
	var missing []string
	for _, ev := range spec.EnvSchema {
		if ev.Required {
			if v := strings.TrimSpace(body.Env[ev.Name]); v == "" {
				missing = append(missing, ev.Name)
			}
		}
	}
	if len(missing) > 0 {
		return c.JSON(fiber.Map{
			"ok":           false,
			"spec":         spec,
			"env_required": missing,
		})
	}

	// All required env vars present — write to config.yaml.
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	mcpMap := getOrCreateMap(raw, "mcp")
	serversMap := getOrCreateMap(mcpMap, "servers")

	id := spec.ID
	if _, exists := serversMap[id]; exists {
		// Server already exists — update it in place.
		s.log.Info("glama provision: updating existing server", zap.String("server", id))
	}

	serverCfg := mcpServerBody{
		ID:        id,
		Transport: "stdio",
		Command:   spec.Command,
		Args:      spec.Args,
		Env:       body.Env,
	}
	serversMap[id] = mcpServerToYAML(serverCfg)

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.log.Info("glama provision: server saved",
		zap.String("server", id),
		zap.String("glama_url", body.GlamaURL),
	)

	// Hot-connect immediately.
	connectErr := ""
	if s.mcp != nil {
		hotCfg := mcp.ServerConfig{
			Transport: "stdio",
			Command:   spec.Command,
			Args:      spec.Args,
			Env:       body.Env,
		}
		if err := s.mcp.AddServer(id, hotCfg); err != nil {
			connectErr = err.Error()
		}
	}

	resp := fiber.Map{
		"ok":             true,
		"id":             id,
		"spec":           spec,
		"restart_needed": false,
		"message":        fmt.Sprintf("%q connected with %d tools.", id, 0),
	}
	if connectErr != "" {
		resp["message"] = fmt.Sprintf("Saved, but connection failed: %s", connectErr)
		resp["connect_error"] = connectErr
	}
	return c.Status(fiber.StatusCreated).JSON(resp)
}

// handleMCPRegistrySearch proxies search queries to registry.modelcontextprotocol.io.
//
// The GUI cannot call the registry directly because the registry does not set
// CORS headers that would allow browser requests from a different origin. By
// routing through this backend endpoint the browser talks only to the Soulacy
// gateway (same origin), and the gateway makes the outbound call server-side.
// This also provides a natural place to add caching or rate-limiting later
// without touching the frontend.
//
// GET /api/v1/mcp/registry/search?q=...&limit=20&cursor=...
func (s *Server) handleMCPRegistrySearch(c *fiber.Ctx) error {
	query := c.Query("q", "")
	cursor := c.Query("cursor", "")
	limit := c.QueryInt("limit", 20)

	servers, nextCursor, err := builder.SearchMCPRegistry(query, cursor, limit)
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"error": "registry search failed: " + err.Error(),
		})
	}
	return c.JSON(fiber.Map{
		"servers":    servers,
		"nextCursor": nextCursor,
	})
}

// handleProvisionMCPRegistry installs an MCP server from the official registry.
// Mirrors the two-phase flow used by handleProvisionGlama:
//
// Phase 1 — spec fetch + env-var check:
//  1. Fetch the server detail from registry.modelcontextprotocol.io via
//     builder.FetchMCPRegistryServer.
//  2. Inspect the spec's EnvSchema for required fields not present in the
//     request body's env map.
//  3. If any required env vars are missing, return
//     { "ok": false, "spec": {...}, "env_required": [...] } with HTTP 200.
//     The GUI renders a form for the missing vars and resubmits.
//
// Phase 2 — save + hot-connect:
//  4. Write the server config to config.yaml (stdio transport, command + args
//     derived from the registry package, env vars from the request).
//  5. Hot-connect via mcp.AddServer so the tools are available immediately
//     without restarting the gateway.
//
// POST /api/v1/mcp/provision-registry
//
// Request:  { "server_name": "io.modelcontextprotocol/filesystem", "env": {...} }
// Response: same shape as provision-glama (ok, spec, env_required, id, message)
func (s *Server) handleProvisionMCPRegistry(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{
			"error": "config file path unknown — cannot persist",
		})
	}

	var body struct {
		ServerName string            `json:"server_name"`
		Env        map[string]string `json:"env"`
		Preview    bool              `json:"preview"`
	}
	if err := c.BodyParser(&body); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if strings.TrimSpace(body.ServerName) == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "server_name is required")
	}

	spec, err := builder.FetchMCPRegistryServer(body.ServerName)
	if err != nil {
		return c.Status(fiber.StatusBadGateway).JSON(fiber.Map{
			"error": "could not fetch registry server spec: " + err.Error(),
		})
	}

	// Collect required env vars that are missing.
	var missing []string
	for _, ev := range spec.EnvSchema {
		if ev.Required {
			if v := strings.TrimSpace(body.Env[ev.Name]); v == "" {
				missing = append(missing, ev.Name)
			}
		}
	}
	for _, ev := range spec.URLVariables {
		if ev.Required {
			if v := strings.TrimSpace(body.Env[ev.Name]); v == "" {
				missing = append(missing, ev.Name)
			}
		}
	}
	for _, ev := range spec.HeaderSchema {
		if ev.Required {
			if v := strings.TrimSpace(body.Env[ev.Name]); v == "" {
				missing = append(missing, ev.Name)
			}
		}
	}
	if body.Preview {
		return c.JSON(fiber.Map{
			"ok":           false,
			"preview":      true,
			"spec":         spec,
			"env_required": missing,
		})
	}
	if len(missing) > 0 {
		return c.JSON(fiber.Map{
			"ok":           false,
			"spec":         spec,
			"env_required": missing,
		})
	}

	// Write to config.yaml.
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	mcpMap := getOrCreateMap(raw, "mcp")
	serversMap := getOrCreateMap(mcpMap, "servers")

	id := spec.ID
	serverBody, err := registrySpecToServerBody(id, spec, body.Env)
	if err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	serversMap[id] = mcpServerToYAML(serverBody)

	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	s.log.Info("mcp registry provision: server saved",
		zap.String("server", id),
		zap.String("registry_name", body.ServerName),
	)

	// Hot-connect immediately.
	connectErr := ""
	if s.mcp != nil {
		if err := s.mcp.AddServer(id, mcp.ServerConfig{
			Transport: serverBody.Transport,
			Command:   serverBody.Command,
			Args:      serverBody.Args,
			Env:       serverBody.Env,
			URL:       serverBody.URL,
			Headers:   serverBody.Headers,
		}); err != nil {
			connectErr = err.Error()
		}
	}

	resp := fiber.Map{
		"ok":             true,
		"id":             id,
		"spec":           spec,
		"restart_needed": false,
		"message":        fmt.Sprintf("%q connected.", id),
	}
	if connectErr != "" {
		resp["message"] = fmt.Sprintf("Saved, but connection failed: %s", connectErr)
		resp["connect_error"] = connectErr
	}
	return c.Status(fiber.StatusCreated).JSON(resp)
}

func registrySpecToServerBody(id string, spec *builder.GlamaProvisionSpec, values map[string]string) (mcpServerBody, error) {
	if spec == nil {
		return mcpServerBody{}, fmt.Errorf("registry spec is missing")
	}
	transport := strings.ToLower(strings.TrimSpace(spec.Transport))
	if transport == "" {
		transport = "stdio"
	}
	switch transport {
	case "stdio":
		if strings.TrimSpace(spec.Command) == "" {
			return mcpServerBody{}, fmt.Errorf("registry package did not provide a command")
		}
		return mcpServerBody{
			ID:        id,
			Transport: "stdio",
			Command:   spec.Command,
			Args:      spec.Args,
			Env:       values,
		}, nil
	case "http", "https":
		resolvedURL := spec.URL
		for _, ev := range spec.URLVariables {
			resolvedURL = strings.ReplaceAll(resolvedURL, "{"+ev.Name+"}", strings.TrimSpace(values[ev.Name]))
		}
		if strings.TrimSpace(resolvedURL) == "" {
			return mcpServerBody{}, fmt.Errorf("registry remote did not provide a URL")
		}
		headers := map[string]string{}
		for _, ev := range spec.HeaderSchema {
			if v := strings.TrimSpace(values[ev.Name]); v != "" {
				headers[ev.Name] = v
			}
		}
		return mcpServerBody{
			ID:        id,
			Transport: "http",
			URL:       resolvedURL,
			Headers:   headers,
		}, nil
	default:
		return mcpServerBody{}, fmt.Errorf("unsupported registry transport %q", spec.Transport)
	}
}

// validMCPID accepts the same characters the rest of the codebase uses for
// safe identifiers (filenames, table-name sanitisation, etc.).
var mcpEnvironmentNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validMCPID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '-' || r == '_':
		default:
			return false
		}
	}
	return true
}
