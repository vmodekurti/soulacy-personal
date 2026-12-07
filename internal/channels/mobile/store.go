package mobile

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"

	"github.com/soulacy/soulacy/internal/sqlitex"
	"github.com/soulacy/soulacy/pkg/message"
)

// deliveryTimeLayout is fixed-width so that stored created_at values sort as
// text in the same order as the times they represent. RFC3339Nano trims
// trailing zeros from the fraction, which breaks that order.
const deliveryTimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

const schema = `
CREATE TABLE IF NOT EXISTS mobile_deliveries (
  workspace_id TEXT NOT NULL,
  id TEXT NOT NULL,
  destination TEXT NOT NULL,
  agent_id TEXT NOT NULL,
  session_id TEXT NOT NULL,
  title TEXT NOT NULL,
  body TEXT NOT NULL,
  parts_json TEXT NOT NULL DEFAULT '[]',
  metadata_json TEXT NOT NULL DEFAULT '{}',
  created_at TEXT NOT NULL,
  read_at TEXT,
  PRIMARY KEY (workspace_id, id)
);
CREATE INDEX IF NOT EXISTS idx_mobile_deliveries_workspace_created
  ON mobile_deliveries(workspace_id, created_at DESC, id DESC);
CREATE TABLE IF NOT EXISTS mobile_devices (
  workspace_id TEXT NOT NULL,
  id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  name TEXT NOT NULL,
  push_token TEXT NOT NULL DEFAULT '',
  push_environment TEXT NOT NULL DEFAULT 'production',
  bundle_id TEXT NOT NULL DEFAULT 'dev.soulacy.ios',
  notifications_enabled INTEGER NOT NULL DEFAULT 0,
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (workspace_id, id)
);
CREATE INDEX IF NOT EXISTS idx_mobile_devices_workspace_user
  ON mobile_devices(workspace_id, user_id);
CREATE TABLE IF NOT EXISTS mobile_delivery_receipts (
  workspace_id TEXT NOT NULL,
  delivery_id TEXT NOT NULL,
  device_id TEXT NOT NULL,
  read_at TEXT NOT NULL,
  PRIMARY KEY (workspace_id, delivery_id, device_id)
);
CREATE TABLE IF NOT EXISTS mobile_feed_state (
  workspace_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  card_id TEXT NOT NULL,
  is_read INTEGER NOT NULL DEFAULT 0,
  is_saved INTEGER NOT NULL DEFAULT 0,
  is_archived INTEGER NOT NULL DEFAULT 0,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (workspace_id, user_id, card_id)
);
CREATE INDEX IF NOT EXISTS idx_mobile_feed_state_owner_updated
  ON mobile_feed_state(workspace_id, user_id, updated_at DESC);
`

type Delivery struct {
	ID          string            `json:"id"`
	Destination string            `json:"destination"`
	AgentID     string            `json:"agent_id"`
	SessionID   string            `json:"session_id"`
	Title       string            `json:"title"`
	Body        string            `json:"body"`
	Parts       []message.Part    `json:"parts,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
	CreatedAt   time.Time         `json:"created_at"`
	ReadAt      *time.Time        `json:"read_at,omitempty"`
}

// Device platforms. Existing rows predate Android and are iOS.
const (
	PlatformIOS     = "ios"
	PlatformAndroid = "android"

	// BundleIOS and BundleAndroid are the only app identifiers a Personal
	// gateway pushes to.
	BundleIOS     = "dev.soulacy.ios"
	BundleAndroid = "dev.soulacy.android"
)

type Device struct {
	ID                   string `json:"id"`
	UserID               string `json:"user_id"`
	Name                 string `json:"name"`
	PushToken            string `json:"push_token,omitempty"`
	PushEnvironment      string `json:"push_environment"`
	BundleID             string `json:"bundle_id"`
	NotificationsEnabled bool   `json:"notifications_enabled"`
	// Platform is PlatformIOS (APNs) or PlatformAndroid (FCM).
	Platform string `json:"platform"`
	// LiveStartToken lets the gateway start a Live Activity while the app is closed.
	LiveStartToken string    `json:"live_start_token,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// FeedCardState is the person's durable organization of a result card. Card
// content remains in its source ledger or delivery table; this stores only
// the small, user-scoped view state shared by web and companion clients.
type FeedCardState struct {
	CardID    string    `json:"card_id"`
	Read      bool      `json:"read"`
	Saved     bool      `json:"saved"`
	Archived  bool      `json:"archived"`
	UpdatedAt time.Time `json:"updated_at"`
}

type Store struct{ db *sql.DB }

func Open(path string) (*Store, error) {
	db, err := sqlitex.Open(path, sqlitex.DefaultOptions())
	if err != nil {
		return nil, fmt.Errorf("mobile delivery: open: %w", err)
	}
	if _, err := db.Exec(schema + nodeSchema + liveSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("mobile delivery: schema: %w", err)
	}
	if err := sqlitex.RecordSchemaVersion(db, "mobile_deliveries", 1); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := sqlitex.RecordSchemaVersion(db, "mobile_nodes", 1); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := sqlitex.RecordSchemaVersion(db, "mobile_feed_state", 1); err != nil {
		_ = db.Close()
		return nil, err
	}
	store := &Store{db: db}
	if err := store.ensureLiveColumns(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("mobile delivery: live activity schema: %w", err)
	}
	if err := store.ensurePlatformColumn(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("mobile delivery: device platform schema: %w", err)
	}
	if err := sqlitex.RecordSchemaVersion(db, "mobile_deliveries", 2); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Add(ctx context.Context, workspaceID string, d Delivery) error {
	workspaceID = normalizeWorkspaceID(workspaceID)
	if strings.TrimSpace(d.ID) == "" || strings.TrimSpace(d.AgentID) == "" {
		return errors.New("mobile delivery requires id and agent_id")
	}
	if d.CreatedAt.IsZero() {
		d.CreatedAt = time.Now().UTC()
	}
	parts, _ := json.Marshal(d.Parts)
	metadata, _ := json.Marshal(d.Metadata)
	_, err := s.db.ExecContext(ctx, `INSERT INTO mobile_deliveries
    (workspace_id,id,destination,agent_id,session_id,title,body,parts_json,metadata_json,created_at)
    VALUES(?,?,?,?,?,?,?,?,?,?)
    ON CONFLICT(workspace_id,id) DO NOTHING`, workspaceID, d.ID, normalizeDestination(d.Destination),
		d.AgentID, d.SessionID, d.Title, d.Body, string(parts), string(metadata), d.CreatedAt.UTC().Format(deliveryTimeLayout))
	return err
}

func (s *Store) List(ctx context.Context, workspaceID, deviceID, userID string, limit int) ([]Delivery, error) {
	workspaceID = normalizeWorkspaceID(workspaceID)
	if err := s.requireDeviceOwner(ctx, workspaceID, deviceID, userID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.id,d.destination,d.agent_id,d.session_id,d.title,d.body,d.parts_json,d.metadata_json,d.created_at,
      (SELECT read_at FROM mobile_delivery_receipts r WHERE r.workspace_id=d.workspace_id AND r.delivery_id=d.id AND r.device_id=?)
    FROM mobile_deliveries d WHERE d.workspace_id=? AND
      (destination='all' OR destination=? OR destination=? OR
       (destination NOT LIKE 'device:%' AND destination NOT LIKE 'user:%'))
	ORDER BY created_at DESC,d.id DESC LIMIT ?`, strings.TrimSpace(deviceID), workspaceID, "device:"+strings.TrimSpace(deviceID),
		"user:"+strings.TrimSpace(userID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ListForUser is List without a device: the owner's view. It returns what
// went to everyone, to this user, to any device the user registered, or to
// no device in particular, and counts a delivery read once any of the
// user's devices read it. The web feed has no device id (#209).
func (s *Store) ListForUser(ctx context.Context, workspaceID, userID string, limit int) ([]Delivery, error) {
	workspaceID = normalizeWorkspaceID(workspaceID)
	userID = strings.TrimSpace(userID)
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `SELECT d.id,d.destination,d.agent_id,d.session_id,d.title,d.body,d.parts_json,d.metadata_json,d.created_at,
      (SELECT MAX(r.read_at) FROM mobile_delivery_receipts r
         JOIN mobile_devices v ON v.workspace_id=r.workspace_id AND v.id=r.device_id
         WHERE r.workspace_id=d.workspace_id AND r.delivery_id=d.id AND v.user_id=?)
    FROM mobile_deliveries d WHERE d.workspace_id=? AND
      (destination='all' OR destination=? OR
       destination IN (SELECT 'device:'||id FROM mobile_devices WHERE workspace_id=d.workspace_id AND user_id=?) OR
       (destination NOT LIKE 'device:%' AND destination NOT LIKE 'user:%'))
	ORDER BY created_at DESC,d.id DESC LIMIT ?`, userID, workspaceID, "user:"+userID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Delivery
	for rows.Next() {
		d, err := scanDelivery(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) Get(ctx context.Context, workspaceID, deliveryID, deviceID, userID string) (Delivery, error) {
	if err := s.requireDeviceOwner(ctx, normalizeWorkspaceID(workspaceID), deviceID, userID); err != nil {
		return Delivery{}, err
	}
	row := s.db.QueryRowContext(ctx, `SELECT d.id,d.destination,d.agent_id,d.session_id,d.title,d.body,d.parts_json,d.metadata_json,d.created_at,
      (SELECT read_at FROM mobile_delivery_receipts r WHERE r.workspace_id=d.workspace_id AND r.delivery_id=d.id AND r.device_id=?)
    FROM mobile_deliveries d WHERE d.workspace_id=? AND d.id=? AND
      (destination='all' OR destination=? OR destination=? OR
       (destination NOT LIKE 'device:%' AND destination NOT LIKE 'user:%'))`, strings.TrimSpace(deviceID), normalizeWorkspaceID(workspaceID), deliveryID,
		"device:"+strings.TrimSpace(deviceID), "user:"+strings.TrimSpace(userID))
	return scanDelivery(row)
}

func (s *Store) MarkRead(ctx context.Context, workspaceID, deliveryID, deviceID, userID string) error {
	if strings.TrimSpace(deviceID) == "" {
		return errors.New("device_id is required")
	}
	if err := s.requireDeviceOwner(ctx, normalizeWorkspaceID(workspaceID), deviceID, userID); err != nil {
		return err
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO mobile_delivery_receipts(workspace_id,delivery_id,device_id,read_at)
    SELECT workspace_id,id,?,? FROM mobile_deliveries WHERE workspace_id=? AND id=? AND
      (destination='all' OR destination=? OR destination=? OR
       (destination NOT LIKE 'device:%' AND destination NOT LIKE 'user:%'))
    ON CONFLICT(workspace_id,delivery_id,device_id) DO UPDATE SET read_at=excluded.read_at`, strings.TrimSpace(deviceID),
		time.Now().UTC().Format(time.RFC3339Nano), normalizeWorkspaceID(workspaceID), deliveryID,
		"device:"+strings.TrimSpace(deviceID), "user:"+strings.TrimSpace(userID))
	if err != nil {
		return err
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ListFeedState returns one person's card organization across every client.
func (s *Store) ListFeedState(ctx context.Context, workspaceID, userID string) ([]FeedCardState, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT card_id,is_read,is_saved,is_archived,updated_at
    FROM mobile_feed_state WHERE workspace_id=? AND user_id=? ORDER BY updated_at DESC`,
		normalizeWorkspaceID(workspaceID), strings.TrimSpace(userID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FeedCardState
	for rows.Next() {
		var state FeedCardState
		var read, saved, archived int
		var updated string
		if err := rows.Scan(&state.CardID, &read, &saved, &archived, &updated); err != nil {
			return nil, err
		}
		state.Read, state.Saved, state.Archived = read == 1, saved == 1, archived == 1
		state.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		out = append(out, state)
	}
	return out, rows.Err()
}

// PutFeedState replaces the complete view state for one card. Replacing all
// booleans in one write prevents racing read and archive updates from leaving
// a card in an impossible intermediate state.
func (s *Store) PutFeedState(ctx context.Context, workspaceID, userID string, state FeedCardState) error {
	state.CardID = strings.TrimSpace(state.CardID)
	userID = strings.TrimSpace(userID)
	if state.CardID == "" || userID == "" {
		return errors.New("feed state requires card_id and authenticated user")
	}
	state.UpdatedAt = time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `INSERT INTO mobile_feed_state
    (workspace_id,user_id,card_id,is_read,is_saved,is_archived,updated_at)
    VALUES(?,?,?,?,?,?,?)
    ON CONFLICT(workspace_id,user_id,card_id) DO UPDATE SET
      is_read=excluded.is_read,is_saved=excluded.is_saved,is_archived=excluded.is_archived,
      updated_at=excluded.updated_at`, normalizeWorkspaceID(workspaceID), userID, state.CardID,
		state.Read, state.Saved, state.Archived, state.UpdatedAt.Format(time.RFC3339Nano))
	return err
}

type scanner interface{ Scan(...any) error }

func scanDelivery(row scanner) (Delivery, error) {
	var d Delivery
	var parts, metadata, created string
	var read sql.NullString
	if err := row.Scan(&d.ID, &d.Destination, &d.AgentID, &d.SessionID, &d.Title, &d.Body,
		&parts, &metadata, &created, &read); err != nil {
		return Delivery{}, err
	}
	_ = json.Unmarshal([]byte(parts), &d.Parts)
	_ = json.Unmarshal([]byte(metadata), &d.Metadata)
	d.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
	if read.Valid {
		v, err := time.Parse(time.RFC3339Nano, read.String)
		if err == nil {
			d.ReadAt = &v
		}
	}
	return d, nil
}

func (s *Store) UpsertDevice(ctx context.Context, workspaceID, userID string, d Device) error {
	now := time.Now().UTC()
	if strings.TrimSpace(d.ID) == "" || strings.TrimSpace(userID) == "" {
		return errors.New("mobile device requires id and authenticated user")
	}
	d.Platform = normalizePlatform(d.Platform)
	if d.Platform == PlatformAndroid {
		// APNs environments and ActivityKit tokens have no Android meaning.
		if d.Name == "" {
			d.Name = "Android phone"
		}
		d.PushEnvironment, d.LiveStartToken = "", ""
		if d.BundleID == "" {
			d.BundleID = BundleAndroid
		}
	} else {
		if d.Name == "" {
			d.Name = "iPhone"
		}
		if d.PushEnvironment != "development" {
			d.PushEnvironment = "production"
		}
		if d.BundleID == "" {
			d.BundleID = BundleIOS
		}
		d.LiveStartToken = strings.ToLower(strings.TrimSpace(d.LiveStartToken))
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO mobile_devices
    (workspace_id,id,user_id,name,push_token,push_environment,bundle_id,notifications_enabled,live_start_token,platform,created_at,updated_at)
    VALUES(?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(workspace_id,id) DO UPDATE SET
      user_id=excluded.user_id,name=excluded.name,push_token=excluded.push_token,
      push_environment=excluded.push_environment,bundle_id=excluded.bundle_id,
      notifications_enabled=excluded.notifications_enabled,
      live_start_token=CASE WHEN excluded.platform='android' THEN ''
        ELSE COALESCE(NULLIF(excluded.live_start_token,''),mobile_devices.live_start_token) END,
      platform=excluded.platform,
      updated_at=excluded.updated_at
    WHERE mobile_devices.user_id=excluded.user_id`,
		normalizeWorkspaceID(workspaceID), d.ID, userID, d.Name, d.PushToken, d.PushEnvironment, d.BundleID,
		d.NotificationsEnabled, d.LiveStartToken, d.Platform, now.Format(time.RFC3339Nano), now.Format(time.RFC3339Nano))
	if err != nil {
		return err
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return ErrDeviceOwnership
	}
	return nil
}

// DevicesForUser lists the devices a person registered, newest first.
func (s *Store) DevicesForUser(ctx context.Context, workspaceID, userID string) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,user_id,name,push_token,push_environment,bundle_id,notifications_enabled,platform,created_at,updated_at
    FROM mobile_devices WHERE workspace_id=? AND user_id=? ORDER BY updated_at DESC`, normalizeWorkspaceID(workspaceID), strings.TrimSpace(userID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var enabled int
		var created, updated string
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.PushToken, &d.PushEnvironment, &d.BundleID, &enabled, &d.Platform, &created, &updated); err != nil {
			return nil, err
		}
		d.NotificationsEnabled = enabled == 1
		d.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		d.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClearDevicesForUser forgets every device a person registered: unpairing.
func (s *Store) ClearDevicesForUser(ctx context.Context, workspaceID, userID string) (int, error) {
	devices, err := s.DevicesForUser(ctx, workspaceID, userID)
	if err != nil {
		return 0, err
	}
	for _, d := range devices {
		if err := s.DeleteDevice(ctx, workspaceID, userID, d.ID); err != nil {
			return 0, err
		}
	}
	return len(devices), nil
}

func (s *Store) DeleteDevice(ctx context.Context, workspaceID, userID, deviceID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // No-op after commit; preserve the operation's error.
	for _, table := range []string{"mobile_devices", "mobile_nodes"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE workspace_id=? AND user_id=? AND id=?`, normalizeWorkspaceID(workspaceID), userID, deviceID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE mobile_node_commands SET status='expired',error='device registration removed' WHERE workspace_id=? AND user_id=? AND device_id=? AND status='queued'`, normalizeWorkspaceID(workspaceID), userID, deviceID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) requireDeviceOwner(ctx context.Context, workspaceID, deviceID, userID string) error {
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM mobile_devices WHERE workspace_id=? AND id=? AND user_id=?`,
		workspaceID, strings.TrimSpace(deviceID), strings.TrimSpace(userID)).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrDeviceOwnership
	}
	return err
}

func (s *Store) TargetDevices(ctx context.Context, workspaceID, destination string) ([]Device, error) {
	workspaceID, destination = normalizeWorkspaceID(workspaceID), normalizeDestination(destination)
	query := `SELECT id,user_id,name,push_token,push_environment,bundle_id,notifications_enabled,platform,created_at,updated_at
    FROM mobile_devices WHERE workspace_id=? AND notifications_enabled=1 AND push_token<>''`
	args := []any{workspaceID}
	if strings.HasPrefix(destination, "device:") {
		query += " AND id=?"
		args = append(args, strings.TrimPrefix(destination, "device:"))
	} else if strings.HasPrefix(destination, "user:") {
		query += " AND user_id=?"
		args = append(args, strings.TrimPrefix(destination, "user:"))
	}
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var created, updated string
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.PushToken, &d.PushEnvironment, &d.BundleID,
			&d.NotificationsEnabled, &d.Platform, &created, &updated); err != nil {
			return nil, err
		}
		d.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		d.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updated)
		out = append(out, d)
	}
	return out, rows.Err()
}

// ClearPushToken forgets a push token the push service reported as no longer
// registered. It only clears the row while it still holds that token, so a
// phone that re-registered in the meantime keeps its fresh token.
func (s *Store) ClearPushToken(ctx context.Context, workspaceID, deviceID, token string) error {
	if strings.TrimSpace(deviceID) == "" || token == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE mobile_devices SET push_token='', updated_at=?
    WHERE workspace_id=? AND id=? AND push_token=?`, time.Now().UTC().Format(time.RFC3339Nano),
		normalizeWorkspaceID(workspaceID), strings.TrimSpace(deviceID), token)
	return err
}

// ensurePlatformColumn adds the platform column to devices registered before
// Android existed. Every such row is an iOS device.
func (s *Store) ensurePlatformColumn() error {
	return s.ensureDeviceColumn("platform", `ALTER TABLE mobile_devices ADD COLUMN platform TEXT NOT NULL DEFAULT 'ios'`)
}

// ensureDeviceColumn runs ddl unless mobile_devices already has column.
// SQLite has no ADD COLUMN IF NOT EXISTS.
func (s *Store) ensureDeviceColumn(column, ddl string) error {
	rows, err := s.db.Query(`PRAGMA table_info(mobile_devices)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			return err
		}
		if name == column {
			return rows.Err()
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	_ = rows.Close()
	_, err = s.db.Exec(ddl)
	return err
}

func normalizePlatform(v string) string {
	if strings.EqualFold(strings.TrimSpace(v), PlatformAndroid) {
		return PlatformAndroid
	}
	return PlatformIOS
}

func normalizeDestination(v string) string {
	v = strings.TrimSpace(v)
	if strings.HasPrefix(v, "device:") || strings.HasPrefix(v, "user:") {
		return v
	}
	// The mobile adapter historically treated any unqualified destination as a
	// broadcast when selecting APNs devices. Store it with the same semantics so
	// a phone that receives the push can also fetch and acknowledge the result.
	return "all"
}

func normalizeWorkspaceID(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return "personal"
	}
	return v
}

var defaultStore struct {
	sync.RWMutex
	store *Store
}

var ErrDeviceOwnership = errors.New("mobile device belongs to another user")

func SetDefaultStore(store *Store) {
	defaultStore.Lock()
	defaultStore.store = store
	defaultStore.Unlock()
}

func DefaultStore() *Store {
	defaultStore.RLock()
	defer defaultStore.RUnlock()
	return defaultStore.store
}
