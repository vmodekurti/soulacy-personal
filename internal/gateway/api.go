// api.go — REST API handlers for the Soulacy gateway.
// Every action available in the GUI is backed by one of these handlers.
// The GUI never talks directly to the filesystem — everything goes through this API.
// Domain handlers live in api_*.go; this file keeps health and restart.
package gateway

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/gofiber/fiber/v2"
	"go.uber.org/zap"

	"github.com/soulacy/soulacy/internal/buildinfo"
	"github.com/soulacy/soulacy/internal/config"
	"github.com/soulacy/soulacy/internal/platform"
	"github.com/soulacy/soulacy/internal/runtime"
	"github.com/soulacy/soulacy/internal/updates"
)

// handleHealth returns gateway status, version, and a snapshot of dependency
// health. (PRODUCTION_AUDIT → MED/Observability) Each probe is independent
// and capped at a short timeout so a single slow backend can't make the
// health check itself time out — instead we report it as `degraded`.
//
// Status semantics:
//   - "ok"        all probed deps responded successfully
//   - "degraded"  at least one dep failed but the gateway can still serve
//   - "down"      a probe that's load-bearing for ANY work failed (e.g.
//     the SQLite archive). Currently we degrade rather than
//     returning down — operators can decide via the per-dep
//     statuses returned in the body.
func (s *Server) handleHealth(c *fiber.Ctx) error {
	deps := map[string]string{}

	// Provider registry — list IDs so operators can confirm the expected
	// providers loaded. No network call here; this is just an in-memory
	// snapshot.
	deps["providers"] = strings.Join(s.llmRouter.ProviderIDs(), ",")

	// Knowledge store — quick listKBs call. Capped at 50ms.
	if knowledge := s.engine.Knowledge(); knowledge != nil && knowledge.Store != nil {
		// ListKBs is not context-aware, so we probe in a goroutine with a short
		// timeout. The in-flight guard ensures repeated probes against a blocked
		// store don't accumulate goroutines: if one is already running we report
		// "checking" instead of spawning another (PERF-5).
		if s.healthProbeInFlight.CompareAndSwap(false, true) {
			done := make(chan error, 1)
			go func() {
				_, err := knowledge.Store.ListKBs()
				s.healthProbeInFlight.Store(false)
				done <- err
			}()
			ctx, cancel := context.WithTimeout(c.UserContext(), 50*time.Millisecond)
			defer cancel()
			select {
			case err := <-done:
				if err != nil {
					deps["knowledge"] = "error: " + err.Error()
				} else {
					deps["knowledge"] = "ok"
				}
			case <-ctx.Done():
				deps["knowledge"] = "timeout"
			}
		} else {
			deps["knowledge"] = "checking"
		}
	} else {
		deps["knowledge"] = "disabled"
	}

	// S2.13 — deep health (?deep=1) probes things a shallow 200-OK hides:
	// channel adapter connection state and the hot-reload watcher. A gateway
	// that returns "ok" while Slack is disconnected and the watcher is dead is
	// a lie that bites at 2am.
	if c.QueryBool("deep", false) {
		if s.channels != nil {
			for id, st := range s.channels.Statuses() {
				if st.Connected {
					deps["channel:"+id] = "connected"
				} else {
					detail := st.Detail
					if detail == "" {
						detail = "disconnected"
					}
					deps["channel:"+id] = "error: " + detail
				}
			}
		}
		if s.agentWatcher != nil {
			if s.agentWatcher.Healthy() {
				deps["hot_reload_watcher"] = "ok"
			} else {
				deps["hot_reload_watcher"] = "error: watcher not running"
			}
		}
	}

	status := "ok"
	for _, v := range deps {
		if strings.HasPrefix(v, "error:") || v == "timeout" {
			status = "degraded"
			break
		}
	}

	return c.JSON(fiber.Map{
		"status":     status,
		"version":    config.Version,
		"build":      buildinfo.Current(),
		"timestamp":  time.Now().UTC(),
		"deps":       deps,
		"request_id": c.Locals("request_id"),
	})
}

func (s *Server) handleRestart(c *fiber.Ctx) error {
	s.log.Warn("gateway restart requested via API", zap.Any("request_id", c.Locals("request_id")))
	plan := planGatewayRestart(restartUsesSupervisor(updates.InContainer(), platform.Detect()))
	if plan.spawnChild {
		if err := startRestartChild(); err != nil {
			s.log.Error("gateway restart failed to spawn child", zap.Error(err))
			return c.Status(fiber.StatusInternalServerError).JSON(fiber.Map{
				"error": "restart failed: " + err.Error(),
			})
		}
	}
	s.recordAdminAudit(c, "restart.request", "gateway", "", "accepted", nil)
	go func() {
		time.Sleep(250 * time.Millisecond)
		os.Exit(plan.exitCode)
	}()
	return c.Status(fiber.StatusAccepted).JSON(fiber.Map{
		"ok":      true,
		"message": plan.message,
	})
}

func restartUsesSupervisor(inContainer bool, detected platform.Info) bool {
	return inContainer || detected.Kind != platform.Host
}

type gatewayRestartPlan struct {
	spawnChild bool
	exitCode   int
	message    string
}

func planGatewayRestart(inContainer bool) gatewayRestartPlan {
	if inContainer {
		// A child process cannot outlive PID 1 when a container stops. Exit with
		// a failure status so On Failure policies on Railway, Docker, Kubernetes,
		// and similar supervisors start a fresh container.
		return gatewayRestartPlan{
			exitCode: 1,
			message:  "Restart requested. The container supervisor is starting a fresh gateway instance.",
		}
	}
	return gatewayRestartPlan{
		spawnChild: true,
		exitCode:   0,
		message:    "Restart requested. A replacement gateway process is starting.",
	}
}

func startRestartChild() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	script := `sleep 0.75; exec "$@"`
	args := append([]string{"-c", script, "soulacy-restart", exe}, os.Args[1:]...)
	cmd := exec.Command("/bin/sh", args...)
	cmd.Env = os.Environ()
	if wd, err := os.Getwd(); err == nil {
		cmd.Dir = wd
	}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Start()
}

// --- Agents ---

func isProtectedSystemAgent(id string) bool {
	id = strings.TrimSpace(id)
	return id == runtime.SystemAgentID || id == runtime.GenieAgentID
}

func protectedSystemAgentResponse(c *fiber.Ctx) error {
	return c.Status(fiber.StatusForbidden).JSON(fiber.Map{
		"error": "built-in agent is protected and cannot be modified, deleted, cloned, disabled, or routed to external channels",
	})
}

func channelReferencesProtectedSystem(id string, settings map[string]any, bots []map[string]any) bool {
	if id == "http" {
		return false
	}
	if isProtectedSystemAgent(fmt.Sprint(settings["agent_id"])) {
		return true
	}
	for _, bot := range bots {
		if isProtectedSystemAgent(fmt.Sprint(bot["agent_id"])) {
			return true
		}
	}
	return false
}

func channelMapReferencesProtectedSystem(id string, chMap map[string]any) bool {
	if id == "http" || chMap == nil {
		return false
	}
	if isProtectedSystemAgent(fmt.Sprint(chMap["agent_id"])) {
		return true
	}
	switch raw := chMap["bots"].(type) {
	case []any:
		for _, item := range raw {
			if bot, ok := item.(map[string]any); ok && isProtectedSystemAgent(fmt.Sprint(bot["agent_id"])) {
				return true
			}
		}
	case []map[string]any:
		for _, bot := range raw {
			if isProtectedSystemAgent(fmt.Sprint(bot["agent_id"])) {
				return true
			}
		}
	}
	return false
}
