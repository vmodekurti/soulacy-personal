// api_chat.go — REST API handlers for chat: streaming, cancel and model overrides.
// Split from api.go; behavior unchanged.
package gateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gofiber/fiber/v2"
	"github.com/google/uuid"
	"github.com/valyala/fasthttp"

	"github.com/soulacy/soulacy/internal/auth"
	"github.com/soulacy/soulacy/internal/autopilot"
	"github.com/soulacy/soulacy/internal/costs"
	"github.com/soulacy/soulacy/internal/llm"
	"github.com/soulacy/soulacy/internal/runtime"
	"github.com/soulacy/soulacy/pkg/message"
)

// handleChat is the synchronous HTTP channel: POST a message, get a reply.
// This is what the GUI's built-in chat tester and `sy chat` use.
// We call engine.Handle() directly so we never touch the async inbox path.
func (s *Server) handleChat(c *fiber.Ctx) error {
	var req struct {
		AgentID       string   `json:"agent_id"`
		SessionID     string   `json:"session_id"`
		UserID        string   `json:"user_id"`
		Username      string   `json:"username"`
		Text          string   `json:"text"`
		ResponseMode  string   `json:"response_mode"`
		AttachmentIDs []string `json:"attachment_ids"`
		ConfirmCost   bool     `json:"confirm_cost"`
		Overrides     struct {
			Provider         string   `json:"provider"`
			Model            string   `json:"model"`
			Temperature      *float64 `json:"temperature"`
			TopP             *float64 `json:"top_p"`
			MaxTokens        *int     `json:"max_tokens"`
			MaxTurns         *int     `json:"max_turns"`
			ResponseFormat   string   `json:"response_format"`
			ReasoningEffort  string   `json:"reasoning_effort"`
			PresencePenalty  *float64 `json:"presence_penalty"`
			FrequencyPenalty *float64 `json:"frequency_penalty"`
			ToolChoice       string   `json:"tool_choice"`
			LLM              struct {
				Provider         string   `json:"provider"`
				Model            string   `json:"model"`
				Temperature      *float64 `json:"temperature"`
				TopP             *float64 `json:"top_p"`
				MaxTokens        *int     `json:"max_tokens"`
				ResponseFormat   string   `json:"response_format"`
				ReasoningEffort  string   `json:"reasoning_effort"`
				PresencePenalty  *float64 `json:"presence_penalty"`
				FrequencyPenalty *float64 `json:"frequency_penalty"`
				ToolChoice       string   `json:"tool_choice"`
			} `json:"llm"`
		} `json:"overrides"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if req.AgentID == "" || req.Text == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "agent_id and text are required")
	}
	responseMode := strings.ToLower(strings.TrimSpace(req.ResponseMode))
	if responseMode != "" && responseMode != "text" && responseMode != "voice" {
		return s.errMsg(c, fiber.StatusBadRequest, "response_mode must be text or voice")
	}
	claims := auth.ClaimsFromCtx(c)
	// Billing identity comes from authenticated claims. A body-supplied user_id
	// is only accepted in open mode, where no trusted subject exists.
	if claims != nil && claims.Subject != "" {
		req.UserID = claims.Subject
	} else if req.UserID == "" {
		req.UserID = "api-user"
	}
	if req.Username == "" {
		req.Username = req.UserID
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = "http-" + uuid.NewString()
	}
	if err := s.claimSession(c, req.AgentID, sessionID); err != nil {
		return err
	}
	text := req.Text
	if len(req.AttachmentIDs) > 0 {
		expanded, err := s.expandChatAttachments(c.UserContext(), req.AgentID, sessionID, req.Text, req.AttachmentIDs)
		if err != nil {
			return s.errJSON(c, fiber.StatusBadRequest, err)
		}
		text = expanded
	}
	def := s.loader.Get(req.AgentID)

	ovProvider, ovModel, ovTemp, ovTopP, ovMaxTokens := req.Overrides.Provider, req.Overrides.Model, req.Overrides.Temperature, req.Overrides.TopP, req.Overrides.MaxTokens
	ovResponseFormat, ovReasoningEffort := req.Overrides.ResponseFormat, req.Overrides.ReasoningEffort
	ovPresencePenalty, ovFrequencyPenalty, ovToolChoice := req.Overrides.PresencePenalty, req.Overrides.FrequencyPenalty, req.Overrides.ToolChoice
	if strings.TrimSpace(req.Overrides.LLM.Provider) != "" {
		ovProvider = req.Overrides.LLM.Provider
	}
	if strings.TrimSpace(req.Overrides.LLM.Model) != "" {
		ovModel = req.Overrides.LLM.Model
	}
	if req.Overrides.LLM.Temperature != nil {
		ovTemp = req.Overrides.LLM.Temperature
	}
	if req.Overrides.LLM.TopP != nil {
		ovTopP = req.Overrides.LLM.TopP
	}
	if req.Overrides.LLM.MaxTokens != nil {
		ovMaxTokens = req.Overrides.LLM.MaxTokens
	}
	if strings.TrimSpace(req.Overrides.LLM.ResponseFormat) != "" {
		ovResponseFormat = req.Overrides.LLM.ResponseFormat
	}
	if strings.TrimSpace(req.Overrides.LLM.ReasoningEffort) != "" {
		ovReasoningEffort = req.Overrides.LLM.ReasoningEffort
	}
	if req.Overrides.LLM.PresencePenalty != nil {
		ovPresencePenalty = req.Overrides.LLM.PresencePenalty
	}
	if req.Overrides.LLM.FrequencyPenalty != nil {
		ovFrequencyPenalty = req.Overrides.LLM.FrequencyPenalty
	}
	if strings.TrimSpace(req.Overrides.LLM.ToolChoice) != "" {
		ovToolChoice = req.Overrides.LLM.ToolChoice
	}
	if (strings.TrimSpace(ovProvider) != "" || strings.TrimSpace(ovModel) != "") && !canOverrideModel(claims) {
		return s.errMsg(c, fiber.StatusForbidden, "provider/model overrides require the admin or operator role")
	}
	chatMeta := chatOverrideMetadata(ovProvider, ovModel, ovTemp, ovTopP, ovMaxTokens, req.Overrides.MaxTurns, ovToolChoice, ovResponseFormat, ovReasoningEffort, ovPresencePenalty, ovFrequencyPenalty)
	if responseMode == "voice" {
		if chatMeta == nil {
			chatMeta = map[string]string{}
		}
		chatMeta["response.mode"] = "voice"
	}

	msg := message.Message{
		ID:        uuid.New().String(),
		SessionID: sessionID,
		AgentID:   req.AgentID,
		Channel:   "http",
		ThreadID:  req.UserID,
		UserID:    req.UserID,
		Username:  req.Username,
		Role:      message.RoleUser,
		Parts:     message.Text(text),
		Metadata:  chatMeta,
		CreatedAt: time.Now().UTC(),
	}
	if key := strings.TrimSpace(c.Get("Idempotency-Key")); key != "" {
		if len(key) > 128 {
			return s.errMsg(c, 400, "Idempotency-Key must be at most 128 bytes")
		}
		if s.autopilotStore == nil {
			return s.errMsg(c, 503, "durable chat admission is unavailable")
		}
		msg.ID = "chat:" + key
	}

	// Decouple client connection drop from background execution. Use the
	// agent's declared run_timeout if set, otherwise the gateway default.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), s.resolveRunTimeout(def))
	defer cancel()
	if principal, ok := requestPrincipal(c); ok {
		ctx = runtime.WithPrincipal(ctx, principal)
		ctx = s.withPortalAccess(c, ctx, def.ID)
	}

	// Register the run under its session id so a client can cancel a slow
	// (local-model) run via POST /chat/cancel {run_id: <session_id>} (Story #22).
	if s.runReg != nil {
		done := s.runReg.Register(sessionID, cancel)
		defer done()
	}

	// Per-request dry-run: header lets a client preview an agent without side
	// effects even if the agent isn't configured for dry-run.
	if isTruthy(c.Get("X-Soulacy-Dry-Run")) {
		ctx = runtime.WithDryRun(ctx, true)
	}
	ctx = llm.WithCallMetadata(ctx, llm.CallMetadata{
		Subject: req.UserID, AgentID: req.AgentID, SessionID: sessionID,
		RunID: msg.ID, Source: "http", CostConfirmed: req.ConfirmCost || isTruthy(c.Get("X-Soulacy-Cost-Confirmed")),
		OverrideAuthorized: canOverrideModel(claims),
	})

	// Inject confirm sender so synchronous GUI chats can still receive tool confirmation
	// requests over the global WebSocket event stream.
	approvalPrincipal, _, _ := authenticatedPrincipal(c)
	ctx = runtime.WithConfirmSender(ctx, func(req runtime.ConfirmRequest) <-chan bool {
		resultCh := s.engine.Broker().RegisterRequestForPrincipal(req, msg.AgentID, msg.SessionID, approvalPrincipal)
		s.hub.Emit(message.Event{
			Type:      "tool_confirm",
			AgentID:   msg.AgentID,
			SessionID: msg.SessionID,
			Payload:   req,
			Timestamp: time.Now().UTC(),
		})
		return resultCh
	})

	reply, err := s.engine.Handle(ctx, msg)
	if err != nil {
		if errors.Is(err, autopilot.ErrConflict) || errors.Is(err, autopilot.ErrFrozen) {
			return s.errMsg(c, 409, err.Error())
		}
		var confirm *costs.ConfirmationRequiredError
		if errors.As(err, &confirm) {
			return c.Status(fiber.StatusConflict).JSON(fiber.Map{"error": confirm.Error(), "confirmation_required": true,
				"estimate": confirm})
		}
		return s.errJSON(c, fiber.StatusInternalServerError, err)
	}

	replyText := ""
	for _, p := range reply.Parts {
		if p.Type == message.ContentText && p.Text != "" {
			replyText = p.Text
			break
		}
	}
	// Return the full typed parts (text/image/audio/file) so the UI can render
	// rich results — images, charts, audio (podcasts), files — not just text
	// (Stories #26/#27/#28). `reply` stays for backward compatibility.
	responseID := strings.TrimSpace(reply.ID)
	if responseID == "" {
		responseID = uuid.NewString()
	}
	payload := fiber.Map{"reply": replyText, "parts": reply.Parts, "session_id": sessionID, "run_id": msg.ID, "response_id": responseID, "metadata": reply.Metadata}
	if spoken := strings.TrimSpace(reply.Metadata["response.spoken"]); spoken != "" {
		payload["spoken_reply"] = spoken
	}
	return c.JSON(payload)
}

func canOverrideModel(claims *auth.Claims) bool {
	if claims == nil { // explicitly open development mode
		return true
	}
	return strings.EqualFold(claims.Role, "admin") || strings.EqualFold(claims.Role, "operator")
}

func chatOverrideMetadata(provider, model string, temperature, topP *float64, maxTokens, maxTurns *int, toolChoice, responseFormat, reasoningEffort string, presencePenalty, frequencyPenalty *float64) map[string]string {
	meta := map[string]string{}
	if provider = strings.TrimSpace(provider); provider != "" {
		meta["playground.llm.provider"] = provider
	}
	if model = strings.TrimSpace(model); model != "" {
		meta["playground.llm.model"] = model
	}
	if temperature != nil {
		meta["playground.llm.temperature"] = fmt.Sprintf("%g", *temperature)
	}
	if topP != nil && *topP > 0 {
		meta["playground.llm.top_p"] = fmt.Sprintf("%g", *topP)
	}
	if maxTokens != nil && *maxTokens > 0 {
		meta["playground.llm.max_tokens"] = fmt.Sprintf("%d", *maxTokens)
	}
	if maxTurns != nil && *maxTurns > 0 {
		meta["playground.max_turns"] = fmt.Sprintf("%d", *maxTurns)
	}
	if toolChoice = strings.TrimSpace(toolChoice); toolChoice != "" {
		meta["playground.llm.tool_choice"] = toolChoice
	}
	if responseFormat = strings.TrimSpace(responseFormat); responseFormat != "" {
		meta["playground.llm.response_format"] = responseFormat
	}
	if reasoningEffort = strings.TrimSpace(reasoningEffort); reasoningEffort != "" {
		meta["playground.llm.reasoning_effort"] = reasoningEffort
	}
	if presencePenalty != nil {
		meta["playground.llm.presence_penalty"] = fmt.Sprintf("%g", *presencePenalty)
	}
	if frequencyPenalty != nil {
		meta["playground.llm.frequency_penalty"] = fmt.Sprintf("%g", *frequencyPenalty)
	}
	if len(meta) == 0 {
		return nil
	}
	return meta
}

// handleChatStream is the SSE (Server-Sent Events) variant of handleChat.
// The response is a text/event-stream where each token from the LLM is sent
// as a `data: <token>\n\n` frame. The stream ends with `data: [DONE]\n\n`.
// If the agent has no streaming-capable LLM reply (tool calls are present),
// it falls back to a single data frame containing the full reply text.
//
// Client usage:
//
//	const es = new EventSource('/api/v1/chat/stream?agent_id=X&text=Hello');
//	es.onmessage = e => { if(e.data==='[DONE]') es.close(); else buf+=e.data; };
//
// The endpoint also accepts POST with the same JSON body as /chat. A GET form
// is also supported for EventSource compatibility (query params mapped to fields).
func (s *Server) handleChatStream(c *fiber.Ctx) error {
	// Accept both POST (JSON body) and GET (query params) for EventSource compat.
	var req struct {
		AgentID     string `json:"agent_id"`
		SessionID   string `json:"session_id"`
		UserID      string `json:"user_id"`
		Username    string `json:"username"`
		Text        string `json:"text"`
		ConfirmCost bool   `json:"confirm_cost"`
	}
	if c.Method() == "POST" {
		if err := c.BodyParser(&req); err != nil {
			return s.errJSON(c, fiber.StatusBadRequest, err)
		}
	} else {
		req.AgentID = c.Query("agent_id")
		req.SessionID = c.Query("session_id")
		req.UserID = c.Query("user_id")
		req.Username = c.Query("username")
		req.Text = c.Query("text")
		req.ConfirmCost = isTruthy(c.Query("confirm_cost"))
	}
	if req.AgentID == "" || req.Text == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "agent_id and text are required")
	}
	if claims := auth.ClaimsFromCtx(c); claims != nil && claims.Subject != "" {
		req.UserID = claims.Subject
	} else if req.UserID == "" {
		req.UserID = "api-user"
	}
	if req.Username == "" {
		req.Username = req.UserID
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = "http-" + uuid.NewString()
	}
	if err := s.claimSession(c, req.AgentID, sessionID); err != nil {
		return err
	}
	def := s.loader.Get(req.AgentID)

	msg := message.Message{
		ID:        uuid.New().String(),
		SessionID: sessionID,
		AgentID:   req.AgentID,
		Channel:   "http",
		ThreadID:  req.UserID,
		UserID:    req.UserID,
		Username:  req.Username,
		Role:      message.RoleUser,
		Parts:     message.Text(req.Text),
		CreatedAt: time.Now().UTC(),
	}

	// Decouple the client connection lifetime from background execution.
	//
	// NOTE: no `defer cancel()` and no `defer s.runReg.Done()` here. Fiber hands
	// the connection to the stream writer below and this handler RETURNS
	// IMMEDIATELY — a handler-scoped defer therefore fired before the writer, and
	// before the engine goroutine's first LLM call, had got anywhere. Every
	// streamed chat died a few hundred microseconds in with nothing on the wire
	// but the opening `run` event, and POST /chat/cancel could never find the run
	// because it had already been deregistered.
	//
	// This is the same bug, and the same fix, as studioDesignGraph's generate
	// stream (see studio.go). Ownership belongs to the two places that actually
	// know the run is over: the producer goroutine (work finished) and the stream
	// writer (client went away).
	runCtx, cancel := context.WithTimeout(context.WithoutCancel(c.Context()), s.resolveRunTimeout(def))
	if principal, ok := requestPrincipal(c); ok {
		runCtx = runtime.WithPrincipal(runCtx, principal)
		runCtx = s.withPortalAccess(c, runCtx, req.AgentID)
	}

	// Register this run so it can be cancelled mid-flight (Story #22). The id is
	// emitted to the client below as a "run" event; POST /chat/cancel cancels it.
	runID := msg.ID
	if err := s.claimSession(c, req.AgentID, runID); err != nil {
		cancel()
		return err
	}
	if s.runReg != nil {
		s.runReg.Register(runID, cancel)
	}

	// sseEvent is the unified event type for the SSE stream.
	// Event == "" → default "message" frame (token).
	// Event != "" → named SSE event frame (tool_confirm, error).
	type sseEvent struct {
		Event string // SSE event name (omit for default "message")
		Data  string // SSE data payload
	}

	// Single channel for all SSE events: tokens, confirms, errors, done.
	// Buffered so the engine goroutine doesn't block on slow writers.
	events := make(chan sseEvent, 256)

	var streamed atomic.Bool
	// Stream callback delivers LLM tokens as default SSE message events.
	streamCtx := runtime.WithStreamCallback(runCtx, func(token string) {
		if token != "" {
			streamed.Store(true)
		}
		select {
		case events <- sseEvent{Data: strings.ReplaceAll(token, "\n", "\\n")}:
		case <-runCtx.Done():
		}
	})
	streamCtx = llm.WithCallMetadata(streamCtx, llm.CallMetadata{
		Subject: req.UserID, AgentID: req.AgentID, SessionID: msg.SessionID,
		RunID: runID, Source: "http", CostConfirmed: req.ConfirmCost || isTruthy(c.Get("X-Soulacy-Cost-Confirmed")),
	})

	// Confirm sender emits a tool_confirm event and registers a result channel
	// in the broker. The engine blocks on the result channel until the user
	// approves or denies via POST /api/v1/chat/confirm.
	approvalPrincipal, _, _ := authenticatedPrincipal(c)
	streamCtx = runtime.WithConfirmSender(streamCtx, func(req runtime.ConfirmRequest) <-chan bool {
		resultCh := s.engine.Broker().RegisterRequestForPrincipal(req, msg.AgentID, msg.SessionID, approvalPrincipal)
		data, _ := json.Marshal(req)
		select {
		case events <- sseEvent{Event: "tool_confirm", Data: string(data)}:
		case <-runCtx.Done():
		}
		return resultCh
	})

	go func() {
		// The run is over when this goroutine returns, whatever happened — so
		// this is where the registry entry is released and the run context torn
		// down. Deferred LIFO: the final frame is queued by the body below, then
		// the channel closes so the writer's range terminates, then the context
		// is released.
		defer func() {
			cancel()
			if s.runReg != nil {
				s.runReg.Done(runID)
			}
		}()
		defer close(events)
		reply, err := s.engine.Handle(streamCtx, msg)
		if err != nil {
			select {
			case events <- sseEvent{Event: "error", Data: err.Error()}:
			case <-runCtx.Done():
			}
		} else {
			var replyText string
			for _, part := range reply.Parts {
				if part.Type == message.ContentText {
					replyText += part.Text
				}
			}
			// Workflow and non-streaming providers still have a final answer.
			// The named result also carries authoritative status for all clients.
			if !streamed.Load() {
				select {
				case events <- sseEvent{Data: strings.ReplaceAll(replyText, "\n", "\\n")}:
				case <-runCtx.Done():
				}
			}
			result, _ := json.Marshal(fiber.Map{"reply": replyText, "parts": reply.Parts, "metadata": reply.Metadata, "session_id": sessionID, "run_id": runID})
			select {
			case events <- sseEvent{Event: "result", Data: string(result)}:
			case <-runCtx.Done():
			}
			select {
			case events <- sseEvent{Data: "[DONE]"}:
			case <-runCtx.Done():
			}
		}
	}()

	// Switch to SSE mode. SetBodyStreamWriter takes ownership of the connection.
	c.Set("Content-Type", "text/event-stream")
	c.Set("Cache-Control", "no-cache")
	c.Set("Connection", "keep-alive")
	c.Set("X-Accel-Buffering", "no") // disable nginx/proxy buffering

	c.Context().SetBodyStreamWriter(fasthttp.StreamWriter(func(w *bufio.Writer) {
		// Tell the client the run id up front so it can cancel this run (#22).
		// A failed flush is the ONLY signal that the client went away once the
		// connection has been handed to the stream writer. Cancelling the run then
		// stops work nobody is waiting for, instead of burning model tokens for a
		// closed tab.
		defer cancel()
		fmt.Fprintf(w, "event: run\ndata: {\"run_id\":%q}\n\n", runID) //nolint:errcheck
		w.Flush()                                                      //nolint:errcheck
		for ev := range events {
			if ev.Event != "" {
				fmt.Fprintf(w, "event: %s\n", ev.Event) //nolint:errcheck
			}
			fmt.Fprintf(w, "data: %s\n\n", ev.Data) //nolint:errcheck
			if err := w.Flush(); err != nil {
				cancel()
				// Keep draining: the producer's sends must not block on a channel
				// nobody is reading, or its goroutine leaks holding a session lock.
				for range events {
				}
				return
			}
		}
	}))

	return nil
}

// handleChatCancel cancels an in-flight run by its run id (Story #22), so a user
// can stop a slow local-model run. Returns 404 if the run already finished.
//
//	POST /api/v1/chat/cancel  {"run_id": "<id>"}
func (s *Server) handleChatCancel(c *fiber.Ctx) error {
	var req struct {
		RunID string `json:"run_id"`
	}
	if err := c.BodyParser(&req); err != nil {
		return s.errJSON(c, fiber.StatusBadRequest, err)
	}
	if req.RunID == "" {
		return s.errMsg(c, fiber.StatusBadRequest, "run_id is required")
	}
	if err := s.requireSession(c, "", req.RunID); err != nil {
		return err
	}
	if s.runReg == nil || !s.runReg.Cancel(req.RunID) {
		return c.Status(fiber.StatusNotFound).JSON(fiber.Map{
			"error": "run not found — it may have already finished",
		})
	}
	return c.JSON(fiber.Map{"ok": true, "cancelled": req.RunID})
}
