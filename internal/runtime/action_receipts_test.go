package runtime

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/soulacy/soulacy/pkg/message"
)

const receiptWriteTool = "mcp__tracker__create_issue"

func openReceiptStore(t *testing.T, path string) *ActionReceiptStore {
	t.Helper()
	s, err := NewActionReceiptStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func receiptEngine(t *testing.T, path string) (*Engine, *ActionReceiptStore) {
	t.Helper()
	s := openReceiptStore(t, path)
	e := &Engine{}
	e.SetActionReceiptStore(s)
	return e, s
}

func writeCall(args map[string]any) message.ToolCall {
	return message.ToolCall{ID: "call-1", Name: receiptWriteTool, Arguments: args}
}

func TestActionReceiptReplaysCommittedWriteOnce(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	calls := 0
	run := func() (string, error) { calls++; return "created issue #1", nil }
	call := writeCall(map[string]any{"title": "ship it"})

	first, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, run)
	if err != nil || first != "created issue #1" {
		t.Fatalf("first call: out=%q err=%v", first, err)
	}
	second, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, run)
	if err != nil || second != "created issue #1" {
		t.Fatalf("retry should return stored output: out=%q err=%v", second, err)
	}
	if calls != 1 {
		t.Fatalf("external write ran %d times, want 1", calls)
	}
}

func TestActionReceiptRetriesAfterDefinitiveFailure(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	calls := 0
	run := func() (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New("tracker rejected the request")
		}
		return "created issue #2", nil
	}
	call := writeCall(map[string]any{"title": "retry me"})

	if _, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, run); err == nil {
		t.Fatal("first attempt should return its error")
	}
	out, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, run)
	if err != nil || out != "created issue #2" || calls != 2 {
		t.Fatalf("retry after failure: out=%q err=%v calls=%d", out, err, calls)
	}
}

func TestActionReceiptRefusesUnknownOutcomeAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts.db")
	call := writeCall(map[string]any{"title": "maybe landed"})

	// Simulate a crash: the intent is recorded, then the process dies before
	// any result is stored.
	s := openReceiptStore(t, path)
	key, err := receiptKey("agent-a", "session-1", call)
	if err != nil {
		t.Fatal(err)
	}
	if claim, _, err := s.claim(context.Background(), key, "agent-a", "session-1", receiptWriteTool); err != nil || claim != claimNew {
		t.Fatalf("initial claim: claim=%v err=%v", claim, err)
	}
	s.Close()

	e, s := receiptEngine(t, path)
	defer s.Close()
	called := false
	_, err = e.runWithReceipt(context.Background(), "agent-a", "session-1", call, func() (string, error) {
		called = true
		return "created", nil
	})
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") || called {
		t.Fatalf("uncertain write was replayed: err=%v called=%v", err, called)
	}
}

func TestActionReceiptCommittedResultSurvivesReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts.db")
	call := writeCall(map[string]any{"title": "durable"})

	e, s := receiptEngine(t, path)
	if _, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, func() (string, error) {
		return "created issue #9", nil
	}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	e, s = receiptEngine(t, path)
	defer s.Close()
	called := false
	out, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, func() (string, error) {
		called = true
		return "", nil
	})
	if err != nil || out != "created issue #9" || called {
		t.Fatalf("after reopen: out=%q err=%v called=%v", out, err, called)
	}
}

func TestActionReceiptCancelledCallStaysUnknown(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	call := writeCall(map[string]any{"title": "cancelled mid-write"})

	if _, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, func() (string, error) {
		return "", context.Canceled
	}); !errors.Is(err, context.Canceled) {
		t.Fatalf("want cancellation to propagate, got %v", err)
	}
	called := false
	_, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, func() (string, error) {
		called = true
		return "created", nil
	})
	if err == nil || !strings.Contains(err.Error(), "unknown outcome") || called {
		t.Fatalf("cancelled write was retried: err=%v called=%v", err, called)
	}
}

func TestActionReceiptSkipsReadOnlyTools(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	calls := 0
	call := message.ToolCall{Name: "mcp__tracker__list_issues", Arguments: map[string]any{}}
	for i := 0; i < 2; i++ {
		if _, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, func() (string, error) {
			calls++
			return "issues", nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("read-only tool was deduplicated: calls=%d", calls)
	}
}

func TestActionReceiptChangedArgumentsIsANewWrite(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	calls := 0
	run := func() (string, error) { calls++; return "created", nil }

	if _, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", writeCall(map[string]any{"title": "one"}), run); err != nil {
		t.Fatal(err)
	}
	if _, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", writeCall(map[string]any{"title": "two"}), run); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("different arguments were deduplicated: calls=%d", calls)
	}
}

func TestActionReceiptIsScopedToSession(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	calls := 0
	run := func() (string, error) { calls++; return "created", nil }
	call := writeCall(map[string]any{"title": "same"})

	for _, session := range []string{"session-1", "session-2"} {
		if _, err := e.runWithReceipt(context.Background(), "agent-a", session, call, run); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("a new session should be a new write: calls=%d", calls)
	}
}

func TestActionReceiptReplaysChannelSendOnce(t *testing.T) {
	e, s := receiptEngine(t, filepath.Join(t.TempDir(), "receipts.db"))
	defer s.Close()
	sent := 0
	run := func() (string, error) { sent++; return `{"ok":true,"delivered":true}`, nil }
	call := message.ToolCall{Name: channelSendTool, Arguments: map[string]any{"channel": "telegram", "to": "chat-1", "text": "your order shipped"}}

	for i := 0; i < 2; i++ {
		out, err := e.runWithReceipt(context.Background(), "agent-a", "session-1", call, run)
		if err != nil || !strings.Contains(out, `"delivered":true`) {
			t.Fatalf("attempt %d: out=%q err=%v", i, out, err)
		}
	}
	if sent != 1 {
		t.Fatalf("channel.send delivered %d times, want 1", sent)
	}
}

func TestReceiptedCallDoesNotWidenGenieConfirmation(t *testing.T) {
	call := message.ToolCall{Name: channelSendTool, Arguments: map[string]any{"text": "hi"}}
	if highImpactExternalCall(call) {
		t.Fatal("channel.send must not become a Genie high-impact confirmation")
	}
	if !receiptedCall(call) {
		t.Fatal("channel.send must get a receipt")
	}
}
