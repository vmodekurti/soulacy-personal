// api_opennotebook.go — REST API handlers for the Open Notebook integration.
// Split from api.go; behavior unchanged.
package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"

	"github.com/soulacy/soulacy/internal/opennotebook"
	"github.com/soulacy/soulacy/internal/opennotebookmcp"
)

// handleOpenNotebookStatus reports the two independent parts of the local
// integration: whether the Open Notebook REST API is reachable, whether the
// optional standalone adapter is installed, and whether it is registered.
func (s *Server) handleOpenNotebookStatus(c *fiber.Ctx) error {
	baseURL := strings.TrimSpace(c.Query("base_url", opennotebook.DefaultBaseURL))
	audioBaseURL, audioListen := "", ""
	u, err := opennotebook.ValidateBaseURL(baseURL)
	if err != nil {
		return s.errMsg(c, fiber.StatusBadRequest, err.Error())
	}
	registered, connected, detail := false, false, ""
	if s.mcp != nil {
		for _, srv := range s.mcp.ServersSnapshot() {
			if srv.ID == openNotebookMCPID {
				registered, connected, detail = true, srv.Connected, srv.Detail
				if configured := openNotebookArgFromArgs(srv.Args, "--base-url"); configured != "" {
					u, _ = opennotebook.ValidateBaseURL(configured)
				}
				audioBaseURL = openNotebookArgFromArgs(srv.Args, "--audio-base-url")
				audioListen = openNotebookArgFromArgs(srv.Args, "--audio-listen")
				break
			}
		}
	}
	available, healthDetail := probeOpenNotebook(c.UserContext(), u.String(), s.httpRequestTimeout())
	adapterPath, adapterErr := opennotebook.FindExecutable()
	adapterDetail := ""
	if adapterErr != nil {
		adapterDetail = adapterErr.Error()
	}
	return c.JSON(fiber.Map{
		"base_url":           u.String(),
		"available":          available,
		"health_detail":      healthDetail,
		"registered":         registered,
		"connected":          connected,
		"connection_detail":  detail,
		"adapter_available":  adapterErr == nil,
		"adapter_path":       adapterPath,
		"adapter_detail":     adapterDetail,
		"same_host_required": true,
		"audio_base_url":     audioBaseURL,
		"audio_listen":       audioListen,
	})
}

type openNotebookInstallBody struct {
	BaseURL      string `json:"base_url"`
	Command      string `json:"command"`
	AudioBaseURL string `json:"audio_base_url"`
	AudioListen  string `json:"audio_listen"`
}

// handleInstallOpenNotebook persists and hot-connects the optional standalone
// adapter. Soulacy owns only its registration, not its installation or release.
func (s *Server) handleInstallOpenNotebook(c *fiber.Ctx) error {
	if s.cfgPath == "" {
		return s.errMsg(c, fiber.StatusServiceUnavailable, "config file path unknown — cannot persist")
	}
	var request openNotebookInstallBody
	if len(c.Body()) > 0 {
		if err := c.BodyParser(&request); err != nil {
			return s.errJSON(c, fiber.StatusBadRequest, err)
		}
	}
	u, err := opennotebook.ValidateBaseURL(request.BaseURL)
	if err != nil {
		return s.errMsg(c, fiber.StatusBadRequest, err.Error())
	}
	audioURL, err := opennotebookmcp.ValidateAudioBaseURL(request.AudioBaseURL)
	if err != nil {
		return s.errMsg(c, fiber.StatusBadRequest, err.Error())
	}
	audioListen := strings.TrimSpace(request.AudioListen)
	if audioListen != "" {
		if audioURL == nil {
			return s.errMsg(c, fiber.StatusBadRequest, "audio_listen requires audio_base_url")
		}
		if err := opennotebookmcp.ValidateAudioListenAddress(audioListen); err != nil {
			return s.errMsg(c, fiber.StatusBadRequest, err.Error())
		}
	}
	adapterCommand := strings.TrimSpace(request.Command)
	if adapterCommand == "" {
		adapterCommand, err = opennotebook.FindExecutable()
		if err != nil {
			return s.errMsg(c, fiber.StatusPreconditionFailed, err.Error())
		}
	} else if !filepath.IsAbs(adapterCommand) {
		adapterCommand, err = exec.LookPath(adapterCommand)
		if err != nil {
			return s.errMsg(c, fiber.StatusPreconditionFailed, "could not locate the standalone Open Notebook MCP adapter")
		}
		adapterCommand, _ = filepath.Abs(adapterCommand)
	}
	adapterArgs := []string{"--base-url", u.String()}
	if audioURL != nil {
		adapterArgs = append(adapterArgs, "--audio-base-url", audioURL.String())
	}
	if audioListen != "" {
		adapterArgs = append(adapterArgs, "--audio-listen", audioListen)
	}
	body := mcpServerBody{
		ID:        openNotebookMCPID,
		Transport: "stdio",
		Command:   adapterCommand,
		Args:      adapterArgs,
	}
	raw, err := readRawConfig(s.cfgPath)
	if err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	servers := getOrCreateMap(getOrCreateMap(raw, "mcp"), "servers")
	_, existed := servers[openNotebookMCPID]
	servers[openNotebookMCPID] = mcpServerToYAML(body)
	if err := writeRawConfig(s.cfgPath, raw); err != nil {
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}
	connectErr := ""
	if s.mcp != nil {
		if err := s.mcp.AddServer(openNotebookMCPID, mcpBodyToServerConfig(body)); err != nil {
			connectErr = err.Error()
		}
	}
	available, healthDetail := probeOpenNotebook(c.UserContext(), u.String(), s.httpRequestTimeout())
	message := "Open Notebook connected."
	if !available {
		message = "The MCP bridge was saved, but Open Notebook is not reachable yet: " + healthDetail
	}
	if connectErr != "" {
		message = "The MCP bridge was saved, but it did not connect: " + connectErr
	}
	return c.JSON(fiber.Map{
		"ok": true, "created": !existed, "id": openNotebookMCPID,
		"base_url": u.String(), "available": available, "message": message,
		"audio_base_url": request.AudioBaseURL, "audio_listen": audioListen,
		"connect_error": connectErr, "restart_needed": false,
	})
}

func openNotebookArgFromArgs(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return strings.TrimSpace(args[i+1])
		}
	}
	return ""
}

func probeOpenNotebook(ctx context.Context, baseURL string, timeout time.Duration) (bool, string) {
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/health", nil)
	if err != nil {
		return false, "invalid health-check request"
	}
	resp, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return false, "health check timed out"
		}
		return false, "connection failed"
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Sprintf("health check returned HTTP %d", resp.StatusCode)
	}
	return true, "healthy"
}
