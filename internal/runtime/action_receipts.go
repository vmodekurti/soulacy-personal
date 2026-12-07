package runtime

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/soulacy/soulacy/internal/sqlitex"
	"github.com/soulacy/soulacy/pkg/message"
	"go.uber.org/zap"
)

// Action receipts make high-impact external tool calls safe to retry.
//
// Before an external write runs, its receipt is stored as "started". When the
// tool returns success, the receipt becomes "committed" and keeps the result.
// A later identical call in the same session returns the stored result and
// does not run the write again.
//
// A "started" receipt with no result means the outcome is unknown: the process
// may have crashed after the write landed. Such a call is refused rather than
// replayed, which matches how workflow steps treat unknown external outcomes.
// A returned error marks the receipt "failed", so a retry may run again. A
// cancelled or timed-out call stays "started", because the write may still have
// landed.
//
// Limit: the key is the agent, session, tool name and canonical arguments. Two
// deliberately identical writes in one session are treated as one. To repeat a
// write, change its arguments or use a new session.

const (
	receiptStarted   = "started"
	receiptCommitted = "committed"
	receiptFailed    = "failed"
)

// ActionReceiptStore persists receipts for high-impact external tool calls.
type ActionReceiptStore struct {
	db *sql.DB
	mu sync.Mutex // serializes claim so two calls cannot both start one key
}

// NewActionReceiptStore opens (or creates) the receipt database at path.
func NewActionReceiptStore(path string) (*ActionReceiptStore, error) {
	db, err := sqlitex.Open(path, sqlitex.DefaultOptions())
	if err != nil {
		return nil, err
	}
	if _, err := db.Exec(`
CREATE TABLE IF NOT EXISTS action_receipts (
    receipt_key TEXT PRIMARY KEY,
    agent_id    TEXT NOT NULL,
    session_id  TEXT NOT NULL,
    tool        TEXT NOT NULL,
    status      TEXT NOT NULL,
    output      TEXT NOT NULL DEFAULT '',
    error       TEXT NOT NULL DEFAULT '',
    updated_at  DATETIME NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_action_receipts_status ON action_receipts(status);
`); err != nil {
		db.Close()
		return nil, err
	}
	if err := sqlitex.RecordSchemaVersion(db, "action_receipts", 1); err != nil {
		db.Close()
		return nil, err
	}
	return &ActionReceiptStore{db: db}, nil
}

// Close releases the database handle.
func (s *ActionReceiptStore) Close() error { return s.db.Close() }

type receiptClaim int

const (
	claimNew       receiptClaim = iota // no prior attempt: run the call
	claimReplay                        // committed: return the stored output
	claimUncertain                     // started with no result: refuse
)

// receiptKey is a stable hash of who made the call, where, and with what
// arguments. encoding/json sorts map keys, so the arguments are canonical.
func receiptKey(agentID, sessionID string, call message.ToolCall) (string, error) {
	args, err := json.Marshal(call.Arguments)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	for _, part := range []string{agentID, sessionID, call.Name} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	h.Write(args)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// claim decides whether a call may run. It must be called before the write.
func (s *ActionReceiptStore) claim(ctx context.Context, key, agentID, sessionID, tool string) (receiptClaim, string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return claimNew, "", err
	}
	// Rollback after a successful Commit returns sql.ErrTxDone; that is expected.
	defer func() { _ = tx.Rollback() }()

	var status, output string
	err = tx.QueryRowContext(ctx, `SELECT status, output FROM action_receipts WHERE receipt_key = ?`, key).Scan(&status, &output)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx,
			`INSERT INTO action_receipts (receipt_key, agent_id, session_id, tool, status, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
			key, agentID, sessionID, tool, receiptStarted, time.Now().UTC())
		if err != nil {
			return claimNew, "", err
		}
		return claimNew, "", tx.Commit()
	case err != nil:
		return claimNew, "", err
	}

	switch status {
	case receiptCommitted:
		return claimReplay, output, tx.Commit()
	case receiptFailed:
		// The earlier attempt returned an error, so it is safe to run again.
		if _, err := tx.ExecContext(ctx,
			`UPDATE action_receipts SET status = ?, error = '', updated_at = ? WHERE receipt_key = ?`,
			receiptStarted, time.Now().UTC(), key); err != nil {
			return claimNew, "", err
		}
		return claimNew, "", tx.Commit()
	default: // started: the earlier attempt may have written
		return claimUncertain, "", tx.Commit()
	}
}

func (s *ActionReceiptStore) complete(ctx context.Context, key, output string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE action_receipts SET status = ?, output = ?, error = '', updated_at = ? WHERE receipt_key = ?`,
		receiptCommitted, output, time.Now().UTC(), key)
	return err
}

func (s *ActionReceiptStore) fail(ctx context.Context, key, reason string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE action_receipts SET status = ?, error = ?, updated_at = ? WHERE receipt_key = ?`,
		receiptFailed, reason, time.Now().UTC(), key)
	return err
}

// channelSendTool is the built-in an agent uses to message a channel. Each
// call sends a message the recipient can see, so a retry must not send again.
const channelSendTool = "channel.send"

// receiptedCall reports whether a call gets receipt semantics. It is wider
// than highImpactExternalCall, which also drives Genie's confirmation prompt;
// widening that set would change Genie's behavior, so the two stay separate.
func receiptedCall(call message.ToolCall) bool {
	return highImpactExternalCall(call) || call.Name == channelSendTool
}

// SetActionReceiptStore wires the receipt store. Call once at startup.
func (e *Engine) SetActionReceiptStore(s *ActionReceiptStore) { e.actionReceipts = s }

// runWithReceipt runs one tool call and applies receipt semantics when the call
// is a high-impact external write and a store is configured. run performs the
// call itself.
func (e *Engine) runWithReceipt(ctx context.Context, agentID, sessionID string, call message.ToolCall, run func() (string, error)) (string, error) {
	store := e.actionReceipts
	if store == nil || !receiptedCall(call) {
		return run()
	}
	key, err := receiptKey(agentID, sessionID, call)
	if err != nil {
		return "", fmt.Errorf("tool %q: cannot build receipt key: %w", call.Name, err)
	}
	claim, stored, err := store.claim(context.WithoutCancel(ctx), key, agentID, sessionID, call.Name)
	if err != nil {
		return "", fmt.Errorf("tool %q: cannot record receipt: %w", call.Name, err)
	}
	switch claim {
	case claimReplay:
		if e.log != nil {
			e.log.Info("external write replayed from receipt; not run again", zap.String("tool", call.Name))
		}
		return stored, nil
	case claimUncertain:
		return "", fmt.Errorf("tool %q: an earlier attempt in this session has an unknown outcome and was not run again. Check the external system, then start a new session to retry", call.Name)
	}

	out, runErr := run()
	recordCtx := context.WithoutCancel(ctx)
	switch {
	case runErr == nil:
		if err := store.complete(recordCtx, key, out); err != nil && e.log != nil {
			// The write happened but its receipt did not save. The receipt stays
			// "started", so a retry is refused rather than repeated.
			e.log.Warn("external write succeeded but receipt could not be saved", zap.String("tool", call.Name), zap.Error(err))
		}
		return out, nil
	case errors.Is(runErr, context.Canceled), errors.Is(runErr, context.DeadlineExceeded), ctx.Err() != nil:
		// The write may still have landed. Leave the receipt "started".
		return out, runErr
	default:
		if err := store.fail(recordCtx, key, runErr.Error()); err != nil && e.log != nil {
			e.log.Warn("tool failed and its receipt could not be updated", zap.String("tool", call.Name), zap.Error(err))
		}
		return out, runErr
	}
}
