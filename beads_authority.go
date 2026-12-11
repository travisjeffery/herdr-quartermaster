package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// Server-mode Beads single-authority storage integration over Dolt SQL.
//
// Embedded Dolt mode is refused fail-closed (503 unsupported_authority) because
// single-authority transactions require a serialized server-mode storage owner
// with row-level locking (SELECT ... FOR UPDATE), atomic BEGIN/COMMIT/ROLLBACK,
// synchronous witness sealing, and a storage-layer non-closed -> closed guard
// across all five active statuses (open, in_progress, blocked, needs_me, paused).

// DoltAuthoritySchemaStatements defines the single-authority storage tables and
// the storage-owner BEFORE UPDATE and BEFORE INSERT close guards on issues.
// DROP TRIGGER IF EXISTS makes EnsureSchema idempotent across repeated runs.
var DoltAuthoritySchemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS wait_authority_state (
		installation_id VARCHAR(128) NOT NULL PRIMARY KEY,
		history_lineage VARCHAR(128) NOT NULL,
		epoch BIGINT UNSIGNED NOT NULL,
		fence_term BIGINT UNSIGNED NOT NULL,
		commit_pos BIGINT UNSIGNED NOT NULL,
		barrier_state VARCHAR(32) NOT NULL,
		state_root VARCHAR(80) NOT NULL,
		state_json LONGTEXT NOT NULL,
		updated_at VARCHAR(64) NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS wait_authority_commits (
		installation_id VARCHAR(128) NOT NULL,
		commit_pos BIGINT UNSIGNED NOT NULL,
		fence_term BIGINT UNSIGNED NOT NULL,
		state_root VARCHAR(80) NOT NULL,
		committed_at VARCHAR(64) NOT NULL,
		PRIMARY KEY (installation_id, commit_pos)
	)`,
	`CREATE TABLE IF NOT EXISTS wait_authority_close_guard (
		bead_id VARCHAR(128) NOT NULL PRIMARY KEY,
		incarnation INT NOT NULL,
		fence_term BIGINT UNSIGNED NOT NULL,
		commit_pos BIGINT UNSIGNED NOT NULL,
		eval_state VARCHAR(32) NOT NULL,
		write_stamp VARCHAR(128) NOT NULL
	)`,
	`DROP TRIGGER IF EXISTS trg_wait_authority_guard_close`,
	`CREATE TRIGGER trg_wait_authority_guard_close BEFORE UPDATE ON issues FOR EACH ROW BEGIN
		IF TRIM(LOWER(NEW.status)) = 'closed' AND (OLD.status IS NULL OR TRIM(LOWER(OLD.status)) <> 'closed') THEN
			IF NOT EXISTS (SELECT 1 FROM wait_authority_close_guard g WHERE g.bead_id = NEW.id) THEN
				SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'wait_authority: direct non-closed -> closed transition forbidden outside ApplyWait';
			END IF;
		END IF;
	END`,
	`DROP TRIGGER IF EXISTS trg_wait_authority_guard_insert_closed`,
	`CREATE TRIGGER trg_wait_authority_guard_insert_closed BEFORE INSERT ON issues FOR EACH ROW BEGIN
		IF TRIM(LOWER(NEW.status)) = 'closed' THEN
			IF NOT EXISTS (SELECT 1 FROM wait_authority_close_guard g WHERE g.bead_id = NEW.id) THEN
				SIGNAL SQLSTATE '45000' SET MESSAGE_TEXT = 'wait_authority: direct closed insert forbidden outside ApplyWait';
			END IF;
		END IF;
	END`,
}

// DoltAuthorityStore implements waitauthority.StorageBackend over a server-mode
// Dolt SQL database using pure-Go MySQL protocol 41 transactions serialized via
// an in-process mutex, SQL advisory locking (GET_LOCK/RELEASE_LOCK), and
// commit_pos compare-and-swap validation.
type DoltAuthorityStore struct {
	cfg                   mysqlConnConfig
	installationID        string
	txMu                  sync.Mutex
	totalProtectedLookups atomic.Int64
}

func (s *DoltAuthorityStore) advisoryLockName() string {
	sum := sha256.Sum256([]byte(s.installationID))
	return "wa:" + hex.EncodeToString(sum[:16])
}

func advisoryLockTimeoutSeconds(ctx context.Context) int {
	const defaultTimeout = 10
	if dl, ok := ctx.Deadline(); ok {
		rem := int(time.Until(dl).Seconds())
		if rem < 1 {
			return 1
		}
		if rem > 30 {
			return 30
		}
		return rem
	}
	return defaultTimeout
}

func (s *DoltAuthorityStore) acquireAdvisoryLock(ctx context.Context, conn *mysqlConn) (func(), error) {
	lockName := s.advisoryLockName()
	timeoutSec := advisoryLockTimeoutSeconds(ctx)
	rows, err := conn.query(fmt.Sprintf("SELECT GET_LOCK(%s, %d)", sqlQuote(lockName), timeoutSec))
	if err != nil {
		return nil, fmt.Errorf("acquire dolt authority advisory lock: %w", err)
	}
	if len(rows) == 0 || len(rows[0]) == 0 || !rows[0][0].valid || rows[0][0].val != "1" {
		return nil, fmt.Errorf("acquire dolt authority advisory lock %q timed out or refused", lockName)
	}
	return func() {
		_, _ = conn.query("SELECT RELEASE_LOCK(" + sqlQuote(lockName) + ")")
	}, nil
}

// NewDoltAuthorityStore constructs a server-mode DoltAuthorityStore.
func NewDoltAuthorityStore(cfg mysqlConnConfig, installationID string) (*DoltAuthorityStore, error) {
	if !waitauthority.ValidateIdentifier(installationID) {
		return nil, fmt.Errorf("beads authority: invalid installation_id %q", installationID)
	}
	return &DoltAuthorityStore{
		cfg:            cfg,
		installationID: installationID,
	}, nil
}

// TotalProtectedLookups reports cumulative protected state lookups performed
// across RunTx calls for auth-before-lookup assertions.
func (s *DoltAuthorityStore) TotalProtectedLookups() int64 {
	return s.totalProtectedLookups.Load()
}

// ResetProtectedLookups resets the cumulative lookup counter.
func (s *DoltAuthorityStore) ResetProtectedLookups() {
	s.totalProtectedLookups.Store(0)
}

// EnsureSchema installs the single-authority tables and storage-owner close
// guard trigger inside the server-mode Dolt database.
func (s *DoltAuthorityStore) EnsureSchema(ctx context.Context) error {
	conn, err := dialMySQL(ctx, s.cfg)
	if err != nil {
		return fmt.Errorf("dial dolt authority server: %w", err)
	}
	defer conn.Close()
	for _, stmt := range DoltAuthoritySchemaStatements {
		if _, err := conn.exec(stmt); err != nil {
			return fmt.Errorf("apply authority schema: %w", err)
		}
	}
	return nil
}

// SeedSnapshot initializes the installation's wait_authority_state row and
// synchronizes active bead rows in issues inside one SQL transaction.
func (s *DoltAuthorityStore) SeedSnapshot(ctx context.Context, snap *waitauthority.StateSnapshot) error {
	if snap == nil {
		return errors.New("nil snapshot")
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	root := waitauthority.ComputeStateRoot(snap)

	s.txMu.Lock()
	defer s.txMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	dialCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}
	conn, err := dialMySQL(dialCtx, s.cfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	releaseLock, err := s.acquireAdvisoryLock(dialCtx, conn)
	if err != nil {
		return err
	}
	defer releaseLock()
	return conn.withTx(func() error {
		q := fmt.Sprintf(
			"REPLACE INTO wait_authority_state (installation_id, history_lineage, epoch, fence_term, commit_pos, barrier_state, state_root, state_json, updated_at) VALUES (%s, %s, %d, %d, %d, %s, %s, %s, %s)",
			sqlQuote(snap.Meta.InstallationID),
			sqlQuote(snap.Meta.HistoryLineage),
			snap.Meta.Epoch,
			snap.Meta.FenceTerm,
			snap.Meta.CommitPos,
			sqlQuote(string(snap.Meta.Barrier)),
			sqlQuote(root),
			sqlQuote(string(raw)),
			sqlQuote(snap.Meta.LastTimeHighWater.UTC().Format(time.RFC3339)),
		)
		if _, err := conn.exec(q); err != nil {
			return err
		}
		for _, b := range snap.Beads {
			existingRows, err := conn.query("SELECT status FROM issues WHERE id = " + sqlQuote(b.BeadID) + " LIMIT 1")
			if err != nil {
				return err
			}
			needsGuard := strings.EqualFold(strings.TrimSpace(string(b.Status)), string(waitauthority.BeadStatusClosed))
			if needsGuard {
				stamp := fmt.Sprintf("aw-seed:%s:%d:%d", snap.Meta.InstallationID, snap.Meta.FenceTerm, snap.Meta.CommitPos)
				guardSQL := fmt.Sprintf(
					"REPLACE INTO wait_authority_close_guard (bead_id, incarnation, fence_term, commit_pos, eval_state, write_stamp) VALUES (%s, %d, %d, %d, %s, %s)",
					sqlQuote(b.BeadID),
					b.Incarnation,
					snap.Meta.FenceTerm,
					snap.Meta.CommitPos,
					sqlQuote(string(b.LastCloseEvalState)),
					sqlQuote(stamp),
				)
				if _, err := conn.exec(guardSQL); err != nil {
					return err
				}
			}
			if len(existingRows) > 0 {
				// Preserve all existing Beads issue columns (title, description,
				// design, acceptance_criteria, notes, assignee, priority, etc.).
				updSQL := fmt.Sprintf(
					"UPDATE issues SET status = %s, close_reason = %s WHERE id = %s",
					sqlQuote(string(b.Status)),
					sqlQuote(b.CloseReason),
					sqlQuote(b.BeadID),
				)
				if _, err := conn.exec(updSQL); err != nil {
					return err
				}
			} else {
				// Populate all NOT NULL non-defaulted columns of real Beads issues tables.
				insSQL := fmt.Sprintf(
					"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, issue_type, close_reason) VALUES (%s, %s, '', '', '', '', %s, %s, %s)",
					sqlQuote(b.BeadID),
					sqlQuote(b.BeadID),
					sqlQuote(string(b.Status)),
					sqlQuote(string(b.Kind)),
					sqlQuote(b.CloseReason),
				)
				if _, err := conn.exec(insSQL); err != nil {
					return err
				}
			}
			if needsGuard {
				delSQL := "DELETE FROM wait_authority_close_guard WHERE bead_id = " + sqlQuote(b.BeadID)
				if _, err := conn.exec(delSQL); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// Snapshot reads the current committed StateSnapshot from Dolt SQL.
func (s *DoltAuthorityStore) Snapshot() *waitauthority.StateSnapshot {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, s.cfg)
	if err != nil {
		return nil
	}
	defer conn.Close()
	rows, err := conn.query("SELECT state_json FROM wait_authority_state WHERE installation_id = " + sqlQuote(s.installationID) + " LIMIT 1")
	if err != nil || len(rows) == 0 || len(rows[0]) == 0 || !rows[0][0].valid {
		return nil
	}
	var snap waitauthority.StateSnapshot
	if err := json.Unmarshal([]byte(rows[0][0].val), &snap); err != nil {
		return nil
	}
	return snap.Clone()
}

// RunTx executes fn inside a single serialized server-mode Dolt SQL transaction
// (in-process mutex + SQL GET_LOCK -> BEGIN -> SELECT ... FOR UPDATE -> fn ->
// guarded issues/state CAS updates -> COMMIT/ROLLBACK -> RELEASE_LOCK).
func (s *DoltAuthorityStore) RunTx(ctx context.Context, fn func(tx waitauthority.StoreTx) error) error {
	s.txMu.Lock()
	defer s.txMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	dialCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		dialCtx, cancel = context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
	}
	conn, err := dialMySQL(dialCtx, s.cfg)
	if err != nil {
		return fmt.Errorf("dial dolt authority server: %w", err)
	}
	defer conn.Close()

	releaseLock, err := s.acquireAdvisoryLock(dialCtx, conn)
	if err != nil {
		return err
	}
	defer releaseLock()

	if err := conn.begin(); err != nil {
		return err
	}

	rows, err := conn.query("SELECT state_json FROM wait_authority_state WHERE installation_id = " + sqlQuote(s.installationID) + " FOR UPDATE")
	if err != nil {
		_ = conn.rollback()
		return err
	}
	if len(rows) == 0 || len(rows[0]) == 0 || !rows[0][0].valid {
		_ = conn.rollback()
		return fmt.Errorf("installation %q not initialized in wait_authority_state", s.installationID)
	}

	var before waitauthority.StateSnapshot
	if err := json.Unmarshal([]byte(rows[0][0].val), &before); err != nil {
		_ = conn.rollback()
		return fmt.Errorf("decode wait_authority_state: %w", err)
	}
	working := before.Clone()
	tx := waitauthority.NewMemTx(working)

	fnErr := fn(tx)
	s.totalProtectedLookups.Add(tx.ProtectedLookups())
	if fnErr != nil {
		_ = conn.rollback()
		return fnErr
	}

	after := tx.Snapshot()
	if after.Equal(&before) {
		return conn.commit()
	}

	// For any bead transitioning non-closed -> closed inside this ApplyWait tx,
	// register a single-use fenced close-guard token BEFORE updating issues.status
	// and DELETE it immediately after the authorized UPDATE inside the same tx
	// before COMMIT so external reopens can never inherit a stale bypass token.
	for id, afterBead := range after.Beads {
		prevBead := before.Beads[id]
		afterClosed := strings.EqualFold(strings.TrimSpace(string(afterBead.Status)), string(waitauthority.BeadStatusClosed))
		prevClosed := prevBead != nil && strings.EqualFold(strings.TrimSpace(string(prevBead.Status)), string(waitauthority.BeadStatusClosed))
		prevCloseAdmissions := 0
		if prevBead != nil {
			prevCloseAdmissions = prevBead.CloseAdmissions
		}
		if afterClosed && !prevClosed {
			if afterBead.CloseAdmissions <= prevCloseAdmissions {
				_ = conn.rollback()
				return fmt.Errorf("wait_authority: refusing unauthorized closed transition for %s without close admission", afterBead.BeadID)
			}
			stamp := fmt.Sprintf("aw:%s:%d:%d", s.installationID, after.Meta.FenceTerm, after.Meta.CommitPos)
			guardSQL := fmt.Sprintf(
				"REPLACE INTO wait_authority_close_guard (bead_id, incarnation, fence_term, commit_pos, eval_state, write_stamp) VALUES (%s, %d, %d, %d, %s, %s)",
				sqlQuote(afterBead.BeadID),
				afterBead.Incarnation,
				after.Meta.FenceTerm,
				after.Meta.CommitPos,
				sqlQuote(string(afterBead.LastCloseEvalState)),
				sqlQuote(stamp),
			)
			if _, err := conn.exec(guardSQL); err != nil {
				_ = conn.rollback()
				return err
			}
			updSQL := fmt.Sprintf(
				"UPDATE issues SET status = 'closed', close_reason = %s WHERE id = %s",
				sqlQuote(afterBead.CloseReason),
				sqlQuote(afterBead.BeadID),
			)
			if _, err := conn.exec(updSQL); err != nil {
				_ = conn.rollback()
				return err
			}
			delSQL := "DELETE FROM wait_authority_close_guard WHERE bead_id = " + sqlQuote(afterBead.BeadID)
			if _, err := conn.exec(delSQL); err != nil {
				_ = conn.rollback()
				return err
			}
		} else if prevBead != nil && prevBead.Status != afterBead.Status {
			updSQL := fmt.Sprintf(
				"UPDATE issues SET status = %s WHERE id = %s",
				sqlQuote(string(afterBead.Status)),
				sqlQuote(afterBead.BeadID),
			)
			if _, err := conn.exec(updSQL); err != nil {
				_ = conn.rollback()
				return err
			}
		}
	}

	afterJSON, err := json.Marshal(after)
	if err != nil {
		_ = conn.rollback()
		return err
	}
	afterRoot := waitauthority.ComputeStateRoot(after)
	updateStateSQL := fmt.Sprintf(
		"UPDATE wait_authority_state SET history_lineage = %s, epoch = %d, fence_term = %d, commit_pos = %d, barrier_state = %s, state_root = %s, state_json = %s, updated_at = %s WHERE installation_id = %s AND commit_pos = %d",
		sqlQuote(after.Meta.HistoryLineage),
		after.Meta.Epoch,
		after.Meta.FenceTerm,
		after.Meta.CommitPos,
		sqlQuote(string(after.Meta.Barrier)),
		sqlQuote(afterRoot),
		sqlQuote(string(afterJSON)),
		sqlQuote(after.Meta.LastTimeHighWater.UTC().Format(time.RFC3339)),
		sqlQuote(s.installationID),
		before.Meta.CommitPos,
	)
	updRes, err := conn.exec(updateStateSQL)
	if err != nil {
		_ = conn.rollback()
		return err
	}
	if updRes.AffectedRows != 1 {
		_ = conn.rollback()
		return fmt.Errorf("wait_authority_state CAS conflict: expected commit_pos=%d (affected=%d)", before.Meta.CommitPos, updRes.AffectedRows)
	}

	if after.Meta.CommitPos > before.Meta.CommitPos {
		commitLogSQL := fmt.Sprintf(
			"REPLACE INTO wait_authority_commits (installation_id, commit_pos, fence_term, state_root, committed_at) VALUES (%s, %d, %d, %s, %s)",
			sqlQuote(s.installationID),
			after.Meta.CommitPos,
			after.Meta.FenceTerm,
			sqlQuote(afterRoot),
			sqlQuote(after.Meta.LastTimeHighWater.UTC().Format(time.RFC3339)),
		)
		if _, err := conn.exec(commitLogSQL); err != nil {
			_ = conn.rollback()
			return err
		}
	}

	if err := conn.commit(); err != nil {
		_ = conn.rollback()
		return err
	}
	return nil
}

// AttemptRawSQLClose executes a raw UPDATE issues SET status = 'closed' outside
// ApplyWait (with zero close_guard stamp) to verify that the storage-owner
// close guard rejects direct SQL / raw bd close / maintenance writes across
// every non-closed active status.
func (s *DoltAuthorityStore) AttemptRawSQLClose(ctx context.Context, beadID string) error {
	conn, err := dialMySQL(ctx, s.cfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.exec("UPDATE issues SET status = 'closed', close_reason = 'raw bypass' WHERE id = " + sqlQuote(beadID))
	return err
}

// AttemptRawSQLInsertClosed executes a raw INSERT INTO issues with status='closed'
// outside ApplyWait to verify that trg_wait_authority_guard_insert_closed blocks
// direct closed-row insertion bypasses.
func (s *DoltAuthorityStore) AttemptRawSQLInsertClosed(ctx context.Context, beadID string) error {
	conn, err := dialMySQL(ctx, s.cfg)
	if err != nil {
		return err
	}
	defer conn.Close()
	_, err = conn.exec(fmt.Sprintf(
		"INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, issue_type, close_reason) VALUES (%s, %s, '', '', '', '', 'closed', 'task', 'raw insert bypass')",
		sqlQuote(beadID),
		sqlQuote(beadID),
	))
	return err
}

// QueryIssueStatus queries issues.status directly via Dolt SQL.
func (s *DoltAuthorityStore) QueryIssueStatus(ctx context.Context, beadID string) (string, error) {
	conn, err := dialMySQL(ctx, s.cfg)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	rows, err := conn.query("SELECT status FROM issues WHERE id = " + sqlQuote(beadID) + " LIMIT 1")
	if err != nil {
		return "", err
	}
	if len(rows) == 0 || len(rows[0]) == 0 || !rows[0][0].valid {
		return "", fmt.Errorf("issue %q not found", beadID)
	}
	return rows[0][0].val, nil
}

// QueryCommitPos queries the committed position directly from wait_authority_state.
func (s *DoltAuthorityStore) QueryCommitPos(ctx context.Context) (uint64, error) {
	conn, err := dialMySQL(ctx, s.cfg)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	rows, err := conn.query("SELECT commit_pos FROM wait_authority_state WHERE installation_id = " + sqlQuote(s.installationID) + " LIMIT 1")
	if err != nil {
		return 0, err
	}
	if len(rows) == 0 || len(rows[0]) == 0 || !rows[0][0].valid {
		return 0, errors.New("wait_authority_state row not found")
	}
	return strconv.ParseUint(rows[0][0].val, 10, 64)
}

// BeadsAuthority binds a server-mode Beads handle to a single-authority
// waitauthority.Engine backed by DoltAuthorityStore.
type BeadsAuthority struct {
	beads   Beads
	store   *DoltAuthorityStore
	backend waitauthority.StorageBackend
	engine  *waitauthority.Engine
}

// NewBeadsAuthority opens a single-authority handle for the active backend:
// PostgresAuthorityStore (as qm_authority) when [store] backend = "postgres",
// or server-mode DoltAuthorityStore under legacy. Embedded Dolt mode fails
// closed with 503 unsupported_authority (server_mode_required).
func NewBeadsAuthority(
	b Beads,
	installationID string,
	cfg waitauthority.EngineConfig,
	witness waitauthority.Witness,
	clock waitauthority.Clock,
) (*BeadsAuthority, *waitauthority.ProtocolError) {
	if rt, ok, err := openRuntimePG(context.Background()); err != nil {
		return nil, waitauthority.NewError(waitauthority.CodeUnavailable, nil, "%v", err)
	} else if ok {
		a, aerr := rt.authority(context.Background())
		if aerr != nil {
			return nil, waitauthority.NewError(waitauthority.CodeUnavailable, nil, "%v", aerr)
		}
		if installationID != a.store.InstallationID() || witness != nil || clock != nil {
			return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, nil, "Postgres authority requires the enrolled installation, configured witness and system clock.")
		}
		cfg.RequireWitnessEnrollment = true
		eng, eerr := waitauthority.NewEngine(cfg, a.store, a.witness, nil)
		if eerr != nil {
			return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, nil, "%v", eerr)
		}
		return &BeadsAuthority{
			beads:   b,
			backend: a.store,
			engine:  eng,
		}, nil
	}
	mysqlCfg, ok := beadsServerConfig(b)
	if !ok {
		return nil, waitauthority.NewError(
			waitauthority.CodeUnsupportedAuthority,
			map[string]any{
				"reason":        "server_mode_required",
				"required_mode": "server",
			},
			"Single-authority ApplyWait requires server-mode Beads storage; embedded mode is refused fail-closed.",
		)
	}
	store, err := NewDoltAuthorityStore(mysqlCfg, installationID)
	if err != nil {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, nil, "%v", err)
	}
	eng, err := waitauthority.NewEngine(cfg, store, witness, clock)
	if err != nil {
		return nil, waitauthority.NewError(waitauthority.CodeInvalidRequest, nil, "%v", err)
	}
	return &BeadsAuthority{
		beads:   b,
		store:   store,
		backend: store,
		engine:  eng,
	}, nil
}

func (a *BeadsAuthority) Engine() *waitauthority.Engine         { return a.engine }
func (a *BeadsAuthority) Store() *DoltAuthorityStore            { return a.store }
func (a *BeadsAuthority) Backend() waitauthority.StorageBackend { return a.backend }
