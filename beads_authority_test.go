package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/waitauthority"
)

// fakeDoltAuthorityServer speaks MySQL protocol 41 with real connection-scoped
// transactions (BEGIN / SELECT ... FOR UPDATE row-lock serialization / COMMIT /
// ROLLBACK) and enforces the storage-layer trg_wait_authority_guard_close
// BEFORE UPDATE trigger across all five active bead statuses.
type fakeDoltAuthorityServer struct {
	ln net.Listener

	// txLock serializes FOR UPDATE transactions just like InnoDB/Dolt row locks
	// on wait_authority_state(installation_id).
	txLock  sync.Mutex
	advLock sync.Mutex

	mu         sync.Mutex
	schemaInit map[string]bool
	states     map[string]doltStateRow
	commits    map[string]uint64
	issues     map[string]doltIssueRow
	closeGuard map[string]bool
	rollbacks  atomic.Int64
	commitsOK  atomic.Int64
}

type doltStateRow struct {
	commitPos uint64
	stateJSON string
}

type doltIssueRow struct {
	status      string
	issueType   string
	closeReason string
}

type doltTxStaging struct {
	active       bool
	holdsLock    bool
	holdsAdvLock bool
	states       map[string]doltStateRow
	commits      map[string]uint64
	issues       map[string]doltIssueRow
	closeGuard   map[string]bool
}

func startFakeDoltAuthorityServer(t *testing.T) *fakeDoltAuthorityServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeDoltAuthorityServer{
		ln:         ln,
		schemaInit: make(map[string]bool),
		states:     make(map[string]doltStateRow),
		commits:    make(map[string]uint64),
		issues:     make(map[string]doltIssueRow),
		closeGuard: make(map[string]bool),
	}
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return s
}

func (s *fakeDoltAuthorityServer) port() int {
	return s.ln.Addr().(*net.TCPAddr).Port
}

func (s *fakeDoltAuthorityServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handleConn(conn)
	}
}

func (s *fakeDoltAuthorityServer) handleConn(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	br := bufio.NewReader(conn)
	var seq byte
	writePkt := func(payload []byte) error {
		n := len(payload)
		hdr := []byte{byte(n), byte(n >> 8), byte(n >> 16), seq}
		seq++
		_, err := conn.Write(append(hdr, payload...))
		return err
	}
	readPkt := func() ([]byte, error) {
		var hdr [4]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return nil, err
		}
		seq = hdr[3] + 1
		n := int(hdr[0]) | int(hdr[1])<<8 | int(hdr[2])<<16
		buf := make([]byte, n)
		_, err := io.ReadFull(br, buf)
		return buf, err
	}

	// MySQL 41 initial handshake.
	scramble := []byte("12345678901234567890")
	caps := mysqlClientLongPassword | mysqlClientProtocol41 | mysqlClientConnectWithDB |
		mysqlClientTransactions | mysqlClientSecureConnection | mysqlClientPluginAuth |
		mysqlClientPluginAuthLenenc | mysqlClientDeprecateEOF
	plugin := "mysql_native_password"
	var hs []byte
	hs = append(hs, 10)
	hs = append(hs, "8.0.33-dolt-authority-mock"...)
	hs = append(hs, 0)
	var cid [4]byte
	binary.LittleEndian.PutUint32(cid[:], 1)
	hs = append(hs, cid[:]...)
	hs = append(hs, scramble[:8]...)
	hs = append(hs, 0)
	hs = append(hs, byte(caps), byte(caps>>8))
	hs = append(hs, mysqlCharsetUTF84)
	hs = append(hs, 0x02, 0x00)
	hs = append(hs, byte(caps>>16), byte(caps>>24))
	hs = append(hs, byte(len(scramble)+1))
	hs = append(hs, make([]byte, 10)...)
	hs = append(hs, scramble[8:]...)
	hs = append(hs, 0)
	hs = append(hs, plugin...)
	hs = append(hs, 0)
	if err := writePkt(hs); err != nil {
		return
	}
	if _, err := readPkt(); err != nil {
		return
	}
	if err := writePkt([]byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}); err != nil {
		return
	}

	var tx doltTxStaging
	releaseTx := func() {
		if tx.holdsLock {
			tx.holdsLock = false
			s.txLock.Unlock()
		}
		if tx.holdsAdvLock {
			tx.holdsAdvLock = false
			s.advLock.Unlock()
		}
		tx = doltTxStaging{}
	}
	defer releaseTx()

	for {
		pkt, err := readPkt()
		if err != nil || len(pkt) == 0 {
			return
		}
		switch pkt[0] {
		case mysqlComQuit:
			return
		case mysqlComQuery:
			sql := strings.TrimSpace(string(pkt[1:]))
			cols, rows, affected, errMsg := s.execSQL(&tx, sql)
			if errMsg != "" {
				errPkt := []byte{0xff, 0x74, 0x06, '#', '4', '5', '0', '0', '0'}
				errPkt = append(errPkt, errMsg...)
				if err := writePkt(errPkt); err != nil {
					return
				}
				continue
			}
			if len(cols) == 0 && len(rows) == 0 {
				if err := writePkt([]byte{0x00, byte(affected), 0x00, 0x02, 0x00, 0x00, 0x00}); err != nil {
					return
				}
				continue
			}
			if err := writePkt([]byte{byte(len(cols))}); err != nil {
				return
			}
			for _, c := range cols {
				if err := writePkt(mysqlColDefPkt(c)); err != nil {
					return
				}
			}
			for _, r := range rows {
				var rp []byte
				for _, f := range r {
					if !f.valid {
						rp = append(rp, 0xfb)
					} else {
						rp = appendLenEncInt(rp, uint64(len(f.val)))
						rp = append(rp, f.val...)
					}
				}
				if err := writePkt(rp); err != nil {
					return
				}
			}
			if err := writePkt([]byte{0xfe, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}); err != nil {
				return
			}
		}
	}
}

func (s *fakeDoltAuthorityServer) copyStateToTx(tx *doltTxStaging) {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx.states = make(map[string]doltStateRow, len(s.states))
	for k, v := range s.states {
		tx.states[k] = v
	}
	tx.commits = make(map[string]uint64, len(s.commits))
	for k, v := range s.commits {
		tx.commits[k] = v
	}
	tx.issues = make(map[string]doltIssueRow, len(s.issues))
	for k, v := range s.issues {
		tx.issues[k] = v
	}
	tx.closeGuard = make(map[string]bool, len(s.closeGuard))
	for k, v := range s.closeGuard {
		tx.closeGuard[k] = v
	}
}

func (s *fakeDoltAuthorityServer) execSQL(tx *doltTxStaging, sql string) ([]string, [][]mysqlField, uint64, string) {
	upper := strings.ToUpper(sql)

	switch {
	case strings.HasPrefix(upper, "SELECT GET_LOCK("):
		if !tx.holdsAdvLock {
			s.advLock.Lock()
			tx.holdsAdvLock = true
		}
		return []string{"GET_LOCK"}, [][]mysqlField{{{valid: true, val: "1"}}}, 0, ""

	case strings.HasPrefix(upper, "SELECT RELEASE_LOCK("):
		if tx.holdsAdvLock {
			tx.holdsAdvLock = false
			s.advLock.Unlock()
		}
		return []string{"RELEASE_LOCK"}, [][]mysqlField{{{valid: true, val: "1"}}}, 0, ""

	case upper == "BEGIN":
		if !tx.active {
			s.txLock.Lock()
			tx.holdsLock = true
			tx.active = true
			s.copyStateToTx(tx)
		}
		return nil, nil, 0, ""

	case upper == "COMMIT":
		if tx.active {
			s.mu.Lock()
			s.states = tx.states
			s.commits = tx.commits
			s.issues = tx.issues
			s.closeGuard = tx.closeGuard
			s.mu.Unlock()
			s.commitsOK.Add(1)
			tx.active = false
			if tx.holdsLock {
				tx.holdsLock = false
				s.txLock.Unlock()
			}
		}
		return nil, nil, 0, ""

	case upper == "ROLLBACK":
		if tx.active {
			s.rollbacks.Add(1)
			tx.active = false
			if tx.holdsLock {
				tx.holdsLock = false
				s.txLock.Unlock()
			}
		}
		return nil, nil, 0, ""

	case strings.HasPrefix(upper, "DROP TRIGGER IF EXISTS "):
		s.mu.Lock()
		if strings.Contains(sql, "trg_wait_authority_guard_close") {
			delete(s.schemaInit, "trigger_update")
		}
		if strings.Contains(sql, "trg_wait_authority_guard_insert_closed") {
			delete(s.schemaInit, "trigger_insert")
		}
		s.mu.Unlock()
		return nil, nil, 0, ""

	case strings.HasPrefix(upper, "CREATE TABLE") || strings.HasPrefix(upper, "CREATE TRIGGER"):
		s.mu.Lock()
		if strings.Contains(sql, "trg_wait_authority_guard_close") {
			if s.schemaInit["trigger_update"] {
				s.mu.Unlock()
				return nil, nil, 0, "trigger trg_wait_authority_guard_close already exists"
			}
			s.schemaInit["trigger_update"] = true
		}
		if strings.Contains(sql, "trg_wait_authority_guard_insert_closed") {
			if s.schemaInit["trigger_insert"] {
				s.mu.Unlock()
				return nil, nil, 0, "trigger trg_wait_authority_guard_insert_closed already exists"
			}
			s.schemaInit["trigger_insert"] = true
		}
		s.mu.Unlock()
		return nil, nil, 0, ""

	case strings.HasPrefix(sql, "REPLACE INTO wait_authority_state "):
		lits := extractSQLStringLiterals(sql)
		ints := extractSQLUintLiteralsOutsideQuotes(sql)
		if len(lits) < 5 || len(ints) < 3 {
			return nil, nil, 0, "invalid REPLACE wait_authority_state"
		}
		instID := lits[0]
		stateJSON := lits[len(lits)-2]
		commitPos := ints[2]
		if tx.active {
			tx.states[instID] = doltStateRow{commitPos: commitPos, stateJSON: stateJSON}
		} else {
			s.mu.Lock()
			s.states[instID] = doltStateRow{commitPos: commitPos, stateJSON: stateJSON}
			s.mu.Unlock()
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "UPDATE wait_authority_state SET "):
		lits := extractSQLStringLiterals(sql)
		ints := extractSQLUintLiteralsOutsideQuotes(sql)
		if len(lits) < 5 || len(ints) < 3 {
			return nil, nil, 0, "invalid UPDATE wait_authority_state"
		}
		instID := lits[len(lits)-1]
		stateJSON := lits[len(lits)-3]
		commitPos := ints[2]
		hasCAS := len(ints) >= 4
		var expectedPos uint64
		if hasCAS {
			expectedPos = ints[3]
		}
		if tx.active {
			if cur, ok := tx.states[instID]; !ok || (hasCAS && cur.commitPos != expectedPos) {
				return nil, nil, 0, ""
			}
			tx.states[instID] = doltStateRow{commitPos: commitPos, stateJSON: stateJSON}
		} else {
			s.mu.Lock()
			if cur, ok := s.states[instID]; !ok || (hasCAS && cur.commitPos != expectedPos) {
				s.mu.Unlock()
				return nil, nil, 0, ""
			}
			s.states[instID] = doltStateRow{commitPos: commitPos, stateJSON: stateJSON}
			s.mu.Unlock()
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "REPLACE INTO wait_authority_commits "):
		lits := extractSQLStringLiterals(sql)
		ints := extractSQLUintLiteralsOutsideQuotes(sql)
		if len(lits) >= 1 && len(ints) >= 1 {
			key := fmt.Sprintf("%s:%d", lits[0], ints[0])
			if tx.active {
				tx.commits[key] = ints[0]
			} else {
				s.mu.Lock()
				s.commits[key] = ints[0]
				s.mu.Unlock()
			}
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "REPLACE INTO wait_authority_close_guard "):
		lits := extractSQLStringLiterals(sql)
		if len(lits) < 1 {
			return nil, nil, 0, "invalid close_guard insert"
		}
		if tx.active {
			tx.closeGuard[lits[0]] = true
		} else {
			s.mu.Lock()
			s.closeGuard[lits[0]] = true
			s.mu.Unlock()
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "DELETE FROM wait_authority_close_guard WHERE bead_id = "):
		lits := extractSQLStringLiterals(sql)
		if len(lits) >= 1 {
			if tx.active {
				delete(tx.closeGuard, lits[0])
			} else {
				s.mu.Lock()
				delete(s.closeGuard, lits[0])
				s.mu.Unlock()
			}
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "INSERT INTO issues "):
		lits := extractSQLStringLiterals(sql)
		// INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, issue_type, close_reason) VALUES (...)
		if len(lits) < 9 {
			return nil, nil, 0, "invalid INSERT issues"
		}
		beadID, status, issueType, closeReason := lits[0], lits[6], lits[7], lits[8]
		s.mu.Lock()
		insertTrigger := s.schemaInit["trigger_insert"]
		s.mu.Unlock()
		checkAndPut := func(issues map[string]doltIssueRow, guard map[string]bool) string {
			if insertTrigger && strings.EqualFold(strings.TrimSpace(status), "closed") && !guard[beadID] {
				return "wait_authority: direct closed insert forbidden outside ApplyWait"
			}
			issues[beadID] = doltIssueRow{status: status, issueType: issueType, closeReason: closeReason}
			return ""
		}
		if tx.active {
			if errMsg := checkAndPut(tx.issues, tx.closeGuard); errMsg != "" {
				return nil, nil, 0, errMsg
			}
		} else {
			s.mu.Lock()
			errMsg := checkAndPut(s.issues, s.closeGuard)
			s.mu.Unlock()
			if errMsg != "" {
				return nil, nil, 0, errMsg
			}
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "REPLACE INTO issues "):
		lits := extractSQLStringLiterals(sql)
		if len(lits) < 4 {
			return nil, nil, 0, "invalid REPLACE issues"
		}
		row := doltIssueRow{status: lits[1], issueType: lits[2], closeReason: lits[3]}
		if tx.active {
			tx.issues[lits[0]] = row
		} else {
			s.mu.Lock()
			s.issues[lits[0]] = row
			s.mu.Unlock()
		}
		return nil, nil, 1, ""

	case strings.HasPrefix(sql, "UPDATE issues SET "):
		cols, rows, errMsg := s.execUpdateIssue(tx, sql)
		return cols, rows, 1, errMsg

	case strings.HasPrefix(sql, "SELECT state_json FROM wait_authority_state WHERE installation_id = "):
		lits := extractSQLStringLiterals(sql)
		if len(lits) < 1 {
			return nil, nil, 0, "missing installation_id"
		}
		var row doltStateRow
		var ok bool
		if tx.active {
			row, ok = tx.states[lits[0]]
		} else {
			s.mu.Lock()
			row, ok = s.states[lits[0]]
			s.mu.Unlock()
		}
		if !ok {
			return []string{"state_json"}, nil, 0, ""
		}
		return []string{"state_json"}, [][]mysqlField{{{valid: true, val: row.stateJSON}}}, 0, ""

	case strings.HasPrefix(sql, "SELECT commit_pos FROM wait_authority_state WHERE installation_id = "):
		lits := extractSQLStringLiterals(sql)
		var row doltStateRow
		var ok bool
		if tx.active {
			row, ok = tx.states[lits[0]]
		} else {
			s.mu.Lock()
			row, ok = s.states[lits[0]]
			s.mu.Unlock()
		}
		if !ok {
			return []string{"commit_pos"}, nil, 0, ""
		}
		return []string{"commit_pos"}, [][]mysqlField{{{valid: true, val: strconv.FormatUint(row.commitPos, 10)}}}, 0, ""

	case strings.HasPrefix(sql, "SELECT status FROM issues WHERE id = "):
		lits := extractSQLStringLiterals(sql)
		var row doltIssueRow
		var ok bool
		if tx.active {
			row, ok = tx.issues[lits[0]]
		} else {
			s.mu.Lock()
			row, ok = s.issues[lits[0]]
			s.mu.Unlock()
		}
		if !ok {
			return []string{"status"}, nil, 0, ""
		}
		return []string{"status"}, [][]mysqlField{{{valid: true, val: row.status}}}, 0, ""
	}

	return nil, nil, 0, "unsupported mock SQL: " + sql
}

func (s *fakeDoltAuthorityServer) execUpdateIssue(tx *doltTxStaging, sql string) ([]string, [][]mysqlField, string) {
	lits := extractSQLStringLiterals(sql)
	if len(lits) < 2 {
		return nil, nil, "invalid UPDATE issues"
	}
	var newStatus, closeReason, beadID string
	if strings.Contains(sql, "close_reason =") && len(lits) >= 3 {
		newStatus = lits[0]
		closeReason = lits[1]
		beadID = lits[2]
	} else {
		newStatus = lits[0]
		beadID = lits[len(lits)-1]
	}

	apply := func(issues map[string]doltIssueRow, guard map[string]bool, triggerActive bool) string {
		oldRow, ok := issues[beadID]
		if !ok {
			return ""
		}
		// Enforce trg_wait_authority_guard_close across ALL non-closed statuses (trimmed, case-insensitive).
		if triggerActive && strings.EqualFold(strings.TrimSpace(newStatus), "closed") && !strings.EqualFold(strings.TrimSpace(oldRow.status), "closed") {
			if !guard[beadID] {
				return "wait_authority: direct non-closed -> closed transition forbidden outside ApplyWait"
			}
		}
		oldRow.status = newStatus
		if closeReason != "" {
			oldRow.closeReason = closeReason
		}
		issues[beadID] = oldRow
		return ""
	}

	s.mu.Lock()
	triggerActive := s.schemaInit["trigger_update"]
	s.mu.Unlock()

	if tx.active {
		if errMsg := apply(tx.issues, tx.closeGuard, triggerActive); errMsg != "" {
			return nil, nil, errMsg
		}
		return nil, nil, ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if errMsg := apply(s.issues, s.closeGuard, triggerActive); errMsg != "" {
		return nil, nil, errMsg
	}
	return nil, nil, ""
}

// extractSQLStringLiterals extracts single-quoted MySQL string literals in order,
// unescaping \\, \', \n, \r, \0, \Z produced by sqlQuote.
func extractSQLStringLiterals(sql string) []string {
	var out []string
	for i := 0; i < len(sql); i++ {
		if sql[i] != '\'' {
			continue
		}
		i++
		var b strings.Builder
		for i < len(sql) {
			if sql[i] == '\\' && i+1 < len(sql) {
				i++
				switch sql[i] {
				case 'n':
					b.WriteByte('\n')
				case 'r':
					b.WriteByte('\r')
				case '0':
					b.WriteByte(0)
				case 'Z':
					b.WriteByte(0x1a)
				default:
					b.WriteByte(sql[i])
				}
				i++
				continue
			}
			if sql[i] == '\'' {
				if i+1 < len(sql) && sql[i+1] == '\'' {
					b.WriteByte('\'')
					i += 2
					continue
				}
				break
			}
			b.WriteByte(sql[i])
			i++
		}
		out = append(out, b.String())
	}
	return out
}

// extractSQLUintLiteralsOutsideQuotes extracts standalone unsigned integer tokens
// outside single-quoted literals (used to read epoch, fence_term, commit_pos).
func extractSQLUintLiteralsOutsideQuotes(sql string) []uint64 {
	var out []uint64
	inQuote := false
	for i := 0; i < len(sql); i++ {
		if inQuote {
			if sql[i] == '\\' && i+1 < len(sql) {
				i++
				continue
			}
			if sql[i] == '\'' {
				inQuote = false
			}
			continue
		}
		if sql[i] == '\'' {
			inQuote = true
			continue
		}
		if sql[i] >= '0' && sql[i] <= '9' {
			// Skip digits embedded inside identifiers (e.g. col1).
			if i > 0 && ((sql[i-1] >= 'a' && sql[i-1] <= 'z') || (sql[i-1] >= 'A' && sql[i-1] <= 'Z') || sql[i-1] == '_') {
				continue
			}
			j := i
			for j < len(sql) && sql[j] >= '0' && sql[j] <= '9' {
				j++
			}
			if n, err := strconv.ParseUint(sql[i:j], 10, 64); err == nil {
				out = append(out, n)
			}
			i = j - 1
		}
	}
	return out
}

func makeServerModeBeadsForTest(t *testing.T, port int) Beads {
	t.Helper()
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	meta := map[string]any{
		"backend":          "dolt",
		"dolt_mode":        "server",
		"dolt_server_host": "127.0.0.1",
		"dolt_server_port": port,
		"dolt_database":    "beads",
		"dolt_server_user": "root",
	}
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return Beads{dir: beadsDir}
}

func makeEmbeddedModeBeadsForTest(t *testing.T) Beads {
	t.Helper()
	dir := t.TempDir()
	beadsDir := filepath.Join(dir, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"backend":"dolt","dolt_mode":"embedded"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return Beads{dir: beadsDir}
}

func newBeadsAuthorityHarness(t *testing.T, custody waitauthority.CustodyConfig, now time.Time, beads ...*waitauthority.BeadRecord) (*BeadsAuthority, *fakeDoltAuthorityServer, *waitauthority.InMemoryWitness, *waitauthority.FixedClock) {
	t.Helper()
	ctx := context.Background()
	srv := startFakeDoltAuthorityServer(t)
	b := makeServerModeBeadsForTest(t, srv.port())
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:    "inst-auth-0000000000000001",
		HistoryLineage:    "inst-auth-0000000000000001",
		Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:        waitauthority.ProtocolVersion,
		Epoch:             1,
		FenceTerm:         1,
		Barrier:           waitauthority.BarrierActive,
		LastTimeHighWater: now.UTC(),
	})
	for _, rec := range beads {
		snap.Beads[rec.BeadID] = rec
	}
	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	clock := waitauthority.NewFixedClock(now)
	auth, perr := NewBeadsAuthority(b, "inst-auth-0000000000000001", waitauthority.EngineConfig{Custody: custody}, witness, clock)
	if perr != nil {
		t.Fatalf("NewBeadsAuthority: %v", perr)
	}
	if err := auth.Store().EnsureSchema(ctx); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	if err := auth.Store().SeedSnapshot(ctx, snap); err != nil {
		t.Fatalf("SeedSnapshot: %v", err)
	}
	return auth, srv, witness, clock
}

func TestBeadsAuthorityEmbeddedModeRefused(t *testing.T) {
	embedded := makeEmbeddedModeBeadsForTest(t)
	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID: "inst-auth-0000000000000001",
		HistoryLineage: "inst-auth-0000000000000001",
		Epoch:          1,
		FenceTerm:      1,
		Barrier:        waitauthority.BarrierActive,
	})
	witness, _ := waitauthority.NewInMemoryWitness(snap)
	_, perr := NewBeadsAuthority(embedded, "inst-auth-0000000000000001", waitauthority.EngineConfig{}, witness, waitauthority.NewFixedClock(time.Now().UTC()))
	if perr == nil || perr.Code != waitauthority.CodeUnsupportedAuthority || perr.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("embedded mode must fail closed with 503 unsupported_authority, got %v", perr)
	}
}

func TestBeadsAuthorityConcurrentRaceOnOneQ(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	bead := &waitauthority.BeadRecord{
		BeadID: "work-0142", Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusOpen,
	}
	auth, srv, _, _ := newBeadsAuthorityHarness(t, waitauthority.CustodyConfig{}, now, bead)

	opIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
	}
	exp := now.Add(time.Hour)
	if _, perr := auth.Engine().PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: opIngress, DecisionID: "dec-1234567890ab", Rev: 1,
		BeadID: "work-0142", TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	}); perr != nil {
		t.Fatalf("PublishDecision over Dolt SQL: %v", perr)
	}

	// 8 concurrent MySQL connections race on the single OPEN decision Q.
	var (
		wg      sync.WaitGroup
		winners atomic.Int32
		losers  atomic.Int32
	)
	start := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, err := auth.Engine().CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
				FenceTerm: 1, Ingress: opIngress, AgentName: fmt.Sprintf("worker-%d", idx),
				DecisionID: "dec-1234567890ab", Rev: 1, OptionID: "opt-1", StatedClass: 3, AutonomyLevel: 5,
			})
			if err == nil {
				winners.Add(1)
			} else {
				losers.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()

	if winners.Load() != 1 || losers.Load() != 7 {
		t.Fatalf("expected exactly 1 winner and 7 losers over Dolt SQL, got winners=%d losers=%d", winners.Load(), losers.Load())
	}
	pos, err := auth.Store().QueryCommitPos(ctx)
	if err != nil || pos != 2 {
		t.Fatalf("expected committed pos=2 in wait_authority_state, got pos=%d err=%v", pos, err)
	}
	if srv.rollbacks.Load() < 7 {
		t.Fatalf("expected at least 7 SQL rollbacks from losing racers, got %d", srv.rollbacks.Load())
	}
}

func TestBeadsAuthorityDirectCloseExclusionsAllFiveStatuses(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 2, 32, 0, 0, time.UTC)

	// Deterministic Mechanism A human_eval key.
	seed := sha256.Sum256([]byte("beads-authority-eval-key"))
	evalPriv := ed25519.NewKeyFromSeed(seed[:])
	evalPub := evalPriv.Public().(ed25519.PublicKey)
	custody := waitauthority.CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]waitauthority.PinnedOperatorKey{
			"op-eval-signer-key-1": {
				OperatorChannelID: "op-eval-signer-key-1",
				Scope:             waitauthority.ScopeHumanEval,
				Algorithm:         "ed25519",
				PublicKey:         evalPub,
				OperatorName:      "operator",
			},
		},
	}

	criteriaDigest := "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a"
	delivDigest := "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d"
	bundleDigest := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDigest := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"

	var beads []*waitauthority.BeadRecord
	for _, st := range waitauthority.ActiveBeadStatuses {
		beads = append(beads, &waitauthority.BeadRecord{
			BeadID: "work-" + string(st), Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: st,
			CriteriaRev: 1, CriteriaDigest: criteriaDigest, DeliverableDigest: delivDigest,
			EvidenceBundleDigest: bundleDigest, VerifierContextHash: ctxDigest, MaxVerifierRounds: 2,
			RequestedCriteria: []waitauthority.CriterionSpec{
				{CriterionID: "c1", CriterionText: "tests pass", CriterionDigest: "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e"},
			},
		})
	}
	auth, srv, _, clock := newBeadsAuthorityHarness(t, custody, now, beads...)

	// EnsureSchema must be idempotent when called a second time.
	if err := auth.Store().EnsureSchema(ctx); err != nil {
		t.Fatalf("second EnsureSchema call must be idempotent: %v", err)
	}

	// Raw SQL UPDATE issues SET status='closed' outside ApplyWait MUST fail on ALL 5 active statuses,
	// and raw SQL INSERT INTO issues (..., status='closed') MUST also fail!
	for _, st := range waitauthority.ActiveBeadStatuses {
		bid := "work-" + string(st)
		if err := auth.Store().AttemptRawSQLClose(ctx, bid); err == nil {
			t.Fatalf("AttemptRawSQLClose(%s) succeeded, expected SQL trigger refusal", bid)
		}
		gotStatus, err := auth.Store().QueryIssueStatus(ctx, bid)
		if err != nil || gotStatus != string(st) {
			t.Fatalf("after refused raw SQL close, %s status=%q err=%v, want %q", bid, gotStatus, err, st)
		}
	}
	if err := auth.Store().AttemptRawSQLInsertClosed(ctx, "work-direct-insert-closed"); err == nil {
		t.Fatalf("AttemptRawSQLInsertClosed succeeded, expected BEFORE INSERT trigger refusal")
	}

	opIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "operator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
		IngressMechanism: waitauthority.MechOperatorSigner, OperatorChannelID: "op-eval-signer-key-1",
	}

	// Valid Path 2 standalone verifier PASS closes work-open and updates issues.status='closed' via guard!
	_, perrP2 := auth.Engine().CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: opIngress, Mode: waitauthority.CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: "work-open", AutonomyLevel: 5,
		CandidateVerdict: &waitauthority.CandidateVerdictInput{
			VerdictID: "vrd-p2-01", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
			EvaluatedCriteria: []waitauthority.EvaluatedCriterion{{
				CriterionID: "c1", CriterionDigest: "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e",
				Pass: true, Status: "pass", EvidenceRef: "evid:1",
				EvidenceDigest:   "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
				BoundCriteriaRev: 1, BoundEvidenceBundleDigest: bundleDigest, BoundVerifierContextDigest: ctxDigest,
			}},
			EvaluatedDeliverableDigest: delivDigest, EvaluatedEvidenceBundleDigest: bundleDigest,
			VerifierContextDigest: ctxDigest, EvaluatedAt: now, FreshnessUntil: now.Add(time.Hour),
		},
	})
	if perrP2 != nil {
		t.Fatalf("Path 2 close over Dolt SQL failed: %v", perrP2)
	}
	if st, err := auth.Store().QueryIssueStatus(ctx, "work-open"); err != nil || st != "closed" {
		t.Fatalf("Path 2 close did not update issues.status=closed: status=%q err=%v", st, err)
	}
	// Single-use close_guard row MUST already be deleted before COMMIT so external reopens can never bypass!
	srv.mu.Lock()
	guardLeft := len(srv.closeGuard)
	srv.mu.Unlock()
	if guardLeft != 0 {
		t.Fatalf("expected wait_authority_close_guard empty after COMMIT, got %d leftover rows", guardLeft)
	}
	// Simulate an EXTERNAL raw SQL reopen (bypassing ApplyWait): subsequent raw SQL close MUST STILL be blocked!
	rawConn, err := dialMySQL(ctx, auth.Store().cfg)
	if err != nil {
		t.Fatalf("dial raw sql reopen: %v", err)
	}
	if _, err := rawConn.exec("UPDATE issues SET status = 'open' WHERE id = 'work-open'"); err != nil {
		rawConn.Close()
		t.Fatalf("external raw sql reopen failed: %v", err)
	}
	rawConn.Close()
	if err := auth.Store().AttemptRawSQLClose(ctx, "work-open"); err == nil {
		t.Fatalf("raw SQL close after external reopen must be blocked by single-use close guard")
	}

	// Valid Path 1 signed human_eval closes work-paused cleanly over Dolt SQL!
	chg, perrChg := auth.Engine().IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
		FenceTerm: 1, Ingress: opIngress, Scope: waitauthority.ScopeHumanEval, BeadID: "work-paused",
	})
	if perrChg != nil {
		t.Fatalf("IssueChallenge(human_eval): %v", perrChg)
	}
	priorDig, _, _ := waitauthority.ComputePriorFailuresAcknowledgedDigest(nil)
	pre, perrPre := (waitauthority.HumanEvalSigningInput{
		BeadID: "work-paused", BeadIncarnation: 1, CriteriaDigest: criteriaDigest, CriteriaRev: 1,
		EvalChallengeID: chg.ChallengeID, EvalNonce: chg.Nonce,
		EvaluatedDeliverableDigest: delivDigest, EvaluatedEvidenceBundleDigest: bundleDigest,
		ExpiresAt: chg.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: "inst-auth-0000000000000001",
		InstallationID: "inst-auth-0000000000000001", IssuedAt: chg.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-eval-signer-key-1", PriorFailuresAcknowledgedDigest: priorDig,
	}).ValidateAndBuildPreimage()
	if perrPre != nil {
		t.Fatalf("human_eval preimage: %v", perrPre)
	}
	clock.Set(now.Add(time.Minute))
	_, perrP1 := auth.Engine().CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: opIngress, Mode: waitauthority.CloseModeDirectHumanEval, BeadID: "work-paused",
		EvalChallengeID: chg.ChallengeID, EvalNonce: chg.Nonce,
		EvaluatedDeliverableDigest: delivDigest, EvaluatedEvidenceBundleDigest: bundleDigest,
		OperatorProof: &waitauthority.OperatorProof{
			OperatorChannelID: "op-eval-signer-key-1", Algorithm: "ed25519", Signature: ed25519.Sign(evalPriv, pre),
		},
	})
	if perrP1 != nil {
		t.Fatalf("Path 1 human_eval close over Dolt SQL failed: %v", perrP1)
	}
	if st, err := auth.Store().QueryIssueStatus(ctx, "work-paused"); err != nil || st != "closed" {
		t.Fatalf("Path 1 close did not update issues.status=closed: status=%q err=%v", st, err)
	}
}

func TestBeadsAuthorityRestoreBarriersAndWitnessRollback(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	bead := &waitauthority.BeadRecord{
		BeadID: "work-0142", Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusOpen,
	}
	auth, srv, witness, clock := newBeadsAuthorityHarness(t, waitauthority.CustodyConfig{}, now, bead)
	opIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
	}

	// Commit 1 (snapshot point), then commits 2 & 3.
	if _, perr := auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: opIngress, IdempotencyKey: "k-sql-1", RunKind: "goal", BeadID: "work-0142",
	}); perr != nil {
		t.Fatalf("commit 1: %v", perr)
	}
	snap1 := auth.Store().Snapshot()
	clock.Set(now.Add(time.Minute))
	_, _ = auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: opIngress, IdempotencyKey: "k-sql-2", RunKind: "goal", BeadID: "work-0142",
	})
	clock.Set(now.Add(2 * time.Minute))
	_, _ = auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: opIngress, IdempotencyKey: "k-sql-3", RunKind: "goal", BeadID: "work-0142",
	})

	// H2/S1 certified restore over Dolt SQL: roll DB back to snap1, verify continuity replays to pos 3, release at term=2!
	if err := auth.Store().SeedSnapshot(ctx, snap1); err != nil {
		t.Fatalf("simulate SQL snapshot restore: %v", err)
	}
	if err := auth.Engine().EnterStoppedBarrier(ctx, waitauthority.UncertaintyHistoryUnproven, "sql_restore"); err != nil {
		t.Fatalf("EnterStoppedBarrier: %v", err)
	}
	frontier, perr := auth.Engine().VerifyRestoreContinuity(ctx)
	if perr != nil || frontier.FrontierPos != 3 {
		t.Fatalf("H2/S1 over Dolt SQL failed: frontier=%+v err=%v", frontier, perr)
	}
	if perrRel := auth.Engine().ReleaseFromStopped(ctx, waitauthority.ReleaseRequest{
		NewFenceTerm: 2, IsolationConfirmed: true, ValidClockAndConfig: true,
		IndeterminateDispositionsOwned: true, OperatorPrincipal: "operator",
	}); perrRel != nil {
		t.Fatalf("ReleaseFromStopped over Dolt SQL: %v", perrRel)
	}
	// Term=2 write succeeds; term=1 stale write fails closed.
	if _, perrStale := auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: opIngress, IdempotencyKey: "k-sql-stale", RunKind: "goal", BeadID: "work-0142",
	}); perrStale == nil {
		t.Fatalf("stale term=1 write must fail closed over Dolt SQL")
	}
	if _, perrNew := auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 2, Ingress: opIngress, IdempotencyKey: "k-sql-term2", RunKind: "goal", BeadID: "work-0142",
	}); perrNew != nil {
		t.Fatalf("term=2 write over Dolt SQL failed: %v", perrNew)
	}

	// Witness quorum loss triggers SQL ROLLBACK and flips barrier to STOPPED!
	beforeRollbacks := srv.rollbacks.Load()
	posBefore, _ := auth.Store().QueryCommitPos(ctx)
	witness.SetFaults(waitauthority.WitnessFaults{LoseQuorum: true})
	_, perrLoss := auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 2, Ingress: opIngress, IdempotencyKey: "k-sql-loss", RunKind: "goal", BeadID: "work-0142",
	})
	if perrLoss == nil || perrLoss.Code != waitauthority.CodeUnavailable {
		t.Fatalf("witness loss over Dolt SQL: expected 503 unavailable, got %v", perrLoss)
	}
	if srv.rollbacks.Load() <= beforeRollbacks {
		t.Fatalf("witness loss must trigger SQL ROLLBACK")
	}
	posAfter, _ := auth.Store().QueryCommitPos(ctx)
	if posAfter != posBefore || auth.Store().Snapshot().Meta.Barrier != waitauthority.BarrierStopped {
		t.Fatalf("witness loss must keep commit_pos=%d (got %d) and flip barrier to STOPPED (got %s)", posBefore, posAfter, auth.Store().Snapshot().Meta.Barrier)
	}
}

func TestBeadsAuthorityLiveDoltServer(t *testing.T) {
	doltBin := strings.TrimSpace(os.Getenv("BEADS_DOLT_BIN"))
	if doltBin == "" {
		var err error
		doltBin, err = exec.LookPath("dolt")
		if err != nil {
			t.Skip("dolt binary not found on PATH (set BEADS_DOLT_BIN to run live Dolt authority test)")
		}
	}
	bdBin, err := exec.LookPath("bd")
	if err != nil {
		t.Skip("bd binary not found on PATH")
	}

	root := t.TempDir()
	beadsDir := filepath.Join(root, ".beads")
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(root, "state"))
	t.Setenv("BEADS_DIR", beadsDir)

	runCmd := func(name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "BEADS_DIR="+beadsDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
		return string(out)
	}

	runCmd("git", "init", "-q")
	runCmd(bdBin, "init", "--prefix", "demo", "--stealth", "-q")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvCmd := exec.CommandContext(srvCtx, doltBin, "sql-server",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--data-dir", filepath.Join(beadsDir, "embeddeddolt"),
	)
	var srvStderr bytes.Buffer
	srvCmd.Stderr = &srvStderr
	if err := srvCmd.Start(); err != nil {
		srvCancel()
		t.Fatalf("start dolt sql-server: %v", err)
	}
	t.Cleanup(func() {
		srvCancel()
		_ = srvCmd.Wait()
	})

	readyCtx, readyCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer readyCancel()
	for {
		c, derr := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 100*time.Millisecond)
		if derr == nil {
			_ = c.Close()
			break
		}
		if readyCtx.Err() != nil {
			t.Fatalf("dolt sql-server failed to listen on :%d: %s", port, srvStderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

	meta := fmt.Sprintf(`{"backend":"dolt","dolt_mode":"server","dolt_database":"demo","dolt_server_host":"127.0.0.1","dolt_server_port":%d,"dolt_server_user":"root"}`, port)
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}

	b := Beads{dir: beadsDir}
	created, err := b.Create(BeadCreateOpts{
		Title:       "Preserve existing issue title",
		Type:        "task",
		Priority:    1,
		Description: "Preserve existing issue description",
	})
	if err != nil {
		t.Fatalf("create live bead: %v", err)
	}
	if err := b.Note(created.ID, "preserve existing note"); err != nil {
		t.Fatalf("note live bead: %v", err)
	}

	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	criteriaDigest := "sha256:bca679b4e902049d4d5fdcf6b722e7326a9241cae365dbf7ba2c5be404595b2a"
	delivDigest := "sha256:e021f3a85dc4d703a35b2fcbc08ab30023ebe10ca11262bccd663f31d0e3e63d"
	bundleDigest := "sha256:b9caae967a5c6eb8ee1df0a695204f3686b15950dc6da4bb4314f441e375d25e"
	ctxDigest := "sha256:ec43f8c5c199024004fe5bd6c456653d76171b8d13f9a6178b062159c26565c1"

	snap := waitauthority.NewStateSnapshot(waitauthority.InstallationMeta{
		InstallationID:    "inst-auth-0000000000000001",
		HistoryLineage:    "inst-auth-0000000000000001",
		Mode:              waitauthority.AuthorityGradeAuthoritativeV2,
		MinVersion:        waitauthority.ProtocolVersion,
		Epoch:             1,
		FenceTerm:         1,
		Barrier:           waitauthority.BarrierActive,
		LastTimeHighWater: now,
	})
	snap.Beads[created.ID] = &waitauthority.BeadRecord{
		BeadID: created.ID, Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusOpen,
		CriteriaRev: 1, CriteriaDigest: criteriaDigest, DeliverableDigest: delivDigest,
		EvidenceBundleDigest: bundleDigest, VerifierContextHash: ctxDigest, MaxVerifierRounds: 2,
		RequestedCriteria: []waitauthority.CriterionSpec{
			{CriterionID: "c1", CriterionText: "tests pass", CriterionDigest: "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e"},
		},
	}
	// Also seed one synthetic bead not yet in issues to verify INSERT populates real NOT NULL columns cleanly.
	snap.Beads["demo-seeded-new"] = &waitauthority.BeadRecord{
		BeadID: "demo-seeded-new", Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusPaused,
	}

	witness, err := waitauthority.NewInMemoryWitness(snap)
	if err != nil {
		t.Fatalf("NewInMemoryWitness: %v", err)
	}
	auth, perr := NewBeadsAuthority(b, "inst-auth-0000000000000001", waitauthority.EngineConfig{}, witness, waitauthority.NewFixedClock(now))
	if perr != nil {
		t.Fatalf("NewBeadsAuthority live: %v", perr)
	}

	// 1. EnsureSchema MUST be idempotent on live Dolt 2.7.3!
	if err := auth.Store().EnsureSchema(ctx); err != nil {
		t.Fatalf("first EnsureSchema on live Dolt failed: %v", err)
	}
	if err := auth.Store().EnsureSchema(ctx); err != nil {
		t.Fatalf("second EnsureSchema on live Dolt must be idempotent: %v", err)
	}

	// 2. SeedSnapshot MUST work against real bd init schema AND preserve existing title/description/notes!
	if err := auth.Store().SeedSnapshot(ctx, snap); err != nil {
		t.Fatalf("SeedSnapshot on live Dolt failed: %v", err)
	}
	shown, err := b.Show(created.ID)
	if err != nil {
		t.Fatalf("Show after SeedSnapshot: %v", err)
	}
	if shown.Title != "Preserve existing issue title" || shown.Description != "Preserve existing issue description" || !strings.Contains(shown.Notes, "preserve existing note") {
		t.Fatalf("SeedSnapshot wiped existing issue columns: %+v", shown)
	}

	// 3. Raw SQL UPDATE -> closed AND raw SQL INSERT -> closed MUST both be blocked on live Dolt!
	if err := auth.Store().AttemptRawSQLClose(ctx, created.ID); err == nil {
		t.Fatalf("live Dolt raw SQL UPDATE closed must fail closed")
	}
	if err := auth.Store().AttemptRawSQLClose(ctx, "demo-seeded-new"); err == nil {
		t.Fatalf("live Dolt raw SQL UPDATE paused->closed must fail closed")
	}
	if err := auth.Store().AttemptRawSQLInsertClosed(ctx, "demo-raw-insert-closed"); err == nil {
		t.Fatalf("live Dolt raw SQL INSERT closed must fail closed")
	}

	// 4. Authorized ApplyWait close commits cleanly, updates issues.status='closed', AND leaves wait_authority_close_guard empty!
	opIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "operator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
	}
	if _, perr := auth.Engine().CloseBead(ctx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: opIngress, Mode: waitauthority.CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: created.ID, AutonomyLevel: 5,
		CandidateVerdict: &waitauthority.CandidateVerdictInput{
			VerdictID: "vrd-live-01", Backend: "agy", Mode: "live-readonly", Verdict: "pass",
			EvaluatedCriteria: []waitauthority.EvaluatedCriterion{{
				CriterionID: "c1", CriterionDigest: "sha256:2fe686779ef763ec5ec489ddd687eb044404895b69fb87efa0621d4bbcf8a50e",
				Pass: true, Status: "pass", EvidenceRef: "evid:live-1",
				EvidenceDigest:   "sha256:4f83e46b154c44871aed0f2804a0197eab3692367f36b7555c6df0bc8b10b92e",
				BoundCriteriaRev: 1, BoundEvidenceBundleDigest: bundleDigest, BoundVerifierContextDigest: ctxDigest,
			}},
			EvaluatedDeliverableDigest: delivDigest, EvaluatedEvidenceBundleDigest: bundleDigest,
			VerifierContextDigest: ctxDigest, EvaluatedAt: now, FreshnessUntil: now.Add(time.Hour),
		},
	}); perr != nil {
		t.Fatalf("authorized ApplyWait close on live Dolt failed: %v", perr)
	}
	if st, err := auth.Store().QueryIssueStatus(ctx, created.ID); err != nil || st != "closed" {
		t.Fatalf("live Dolt status after authorized close: got %q err=%v, want closed", st, err)
	}

	// Verify wait_authority_close_guard has 0 rows after COMMIT!
	conn, err := dialMySQL(ctx, auth.Store().cfg)
	if err != nil {
		t.Fatalf("dial live Dolt for guard check: %v", err)
	}
	defer conn.Close()
	rows, err := conn.query("SELECT COUNT(*) FROM wait_authority_close_guard")
	if err != nil || len(rows) == 0 || rows[0][0].val != "0" {
		t.Fatalf("expected wait_authority_close_guard count=0 after COMMIT on live Dolt, got rows=%+v err=%v", rows, err)
	}

	// 5. External reopen via raw SQL (or bd update --status open) MUST NOT allow subsequent raw SQL or bd close bypass!
	if _, err := conn.exec("UPDATE issues SET status = 'open' WHERE id = " + sqlQuote(created.ID)); err != nil {
		t.Fatalf("live Dolt external raw SQL reopen failed: %v", err)
	}
	if err := auth.Store().AttemptRawSQLClose(ctx, created.ID); err == nil {
		t.Fatalf("live Dolt raw SQL close after external reopen bypassed trigger!")
	}
	bdCloseCmd := exec.Command(bdBin, "close", created.ID, "--reason", "bypass attempt")
	bdCloseCmd.Dir = root
	bdCloseCmd.Env = append(os.Environ(), "BEADS_DIR="+beadsDir)
	if out, err := bdCloseCmd.CombinedOutput(); err == nil {
		t.Fatalf("live Dolt bd close after external reopen bypassed trigger! output:\n%s", string(out))
	}

	// 6. Standard bd update --status deferred -> bd close AND uppercase 'CLOSED' UPDATE/INSERT MUST all be blocked on live Dolt!
	runCmd(bdBin, "update", created.ID, "--status", "deferred")
	if st, err := auth.Store().QueryIssueStatus(ctx, created.ID); err != nil || st != "deferred" {
		t.Fatalf("expected status=deferred after bd update, got %q err=%v", st, err)
	}
	bdCloseDefCmd := exec.Command(bdBin, "close", created.ID, "--reason", "deferred bypass attempt")
	bdCloseDefCmd.Dir = root
	bdCloseDefCmd.Env = append(os.Environ(), "BEADS_DIR="+beadsDir)
	if out, err := bdCloseDefCmd.CombinedOutput(); err == nil {
		t.Fatalf("live Dolt bd close from deferred bypassed trigger! output:\n%s", string(out))
	}
	if st, err := auth.Store().QueryIssueStatus(ctx, created.ID); err != nil || st != "deferred" {
		t.Fatalf("deferred issue status must stay deferred after blocked bd close, got %q err=%v", st, err)
	}
	if _, err := conn.exec("UPDATE issues SET status = 'CLOSED' WHERE id = " + sqlQuote(created.ID)); err == nil {
		t.Fatalf("live Dolt uppercase UPDATE status='CLOSED' bypassed trigger!")
	}
	if _, err := conn.exec("UPDATE issues SET status = ' closed ' WHERE id = " + sqlQuote(created.ID)); err == nil {
		t.Fatalf("live Dolt whitespace-padded UPDATE status=' closed ' bypassed trigger!")
	}
	if _, err := conn.exec("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, issue_type, close_reason) VALUES ('demo-upper-closed', 'upper', '', '', '', '', 'CLOSED', 'task', 'bypass')"); err == nil {
		t.Fatalf("live Dolt uppercase INSERT status='CLOSED' bypassed trigger!")
	}
	if _, err := conn.exec("INSERT INTO issues (id, title, description, design, acceptance_criteria, notes, status, issue_type, close_reason) VALUES ('demo-ws-closed', 'ws', '', '', '', '', ' closed ', 'task', 'bypass')"); err == nil {
		t.Fatalf("live Dolt whitespace-padded INSERT status=' closed ' bypassed trigger!")
	}

	// 7. Live Dolt 2.7.3 concurrent transaction serialization across TWO independent
	// DoltAuthorityStore instances (proving SQL GET_LOCK/RELEASE_LOCK serializes
	// across independent connections/processes, not just in-process mutex)!
	authPeer, perr := NewBeadsAuthority(b, "inst-auth-0000000000000001", waitauthority.EngineConfig{}, witness, waitauthority.NewFixedClock(now))
	if perr != nil {
		t.Fatalf("NewBeadsAuthority peer: %v", perr)
	}
	posBeforeRaces, err := auth.Store().QueryCommitPos(ctx)
	if err != nil {
		t.Fatalf("QueryCommitPos before races: %v", err)
	}
	var (
		wgSub      sync.WaitGroup
		subSuccess atomic.Int32
		subErrs    sync.Mutex
		subErrList []string
	)
	startSub := make(chan struct{})
	for i := 0; i < 8; i++ {
		wgSub.Add(1)
		go func(idx int) {
			defer wgSub.Done()
			<-startSub
			eng := auth.Engine()
			if idx%2 == 1 {
				eng = authPeer.Engine()
			}
			_, perr := eng.SubmitRun(ctx, waitauthority.SubmitRunRequest{
				FenceTerm: 1, Ingress: opIngress,
				IdempotencyKey: fmt.Sprintf("live-concurrent-sub-%d", idx),
				RunKind:        "goal", BeadID: "demo-seeded-new",
			})
			if perr != nil {
				subErrs.Lock()
				subErrList = append(subErrList, fmt.Sprintf("idx=%d err=%v", idx, perr))
				subErrs.Unlock()
				return
			}
			subSuccess.Add(1)
		}(i)
	}
	close(startSub)
	wgSub.Wait()
	if subSuccess.Load() != 8 || len(subErrList) > 0 {
		t.Fatalf("live Dolt concurrent SubmitRun across two stores failed: success=%d errs=%v", subSuccess.Load(), subErrList)
	}
	posAfterSub, err := auth.Store().QueryCommitPos(ctx)
	if err != nil || posAfterSub != posBeforeRaces+8 {
		t.Fatalf("live Dolt commit_pos after 8 concurrent SubmitRuns: got %d (err=%v), want %d", posAfterSub, err, posBeforeRaces+8)
	}
	if auth.Store().Snapshot().Meta.Barrier != waitauthority.BarrierActive {
		t.Fatalf("live Dolt barrier unexpectedly entered %s after concurrent SubmitRuns", auth.Store().Snapshot().Meta.Barrier)
	}

	// 8. Live Dolt 2.7.3 concurrent CommitAgentChoice race on ONE OPEN decision Q
	// across TWO independent DoltAuthorityStore instances -> exactly 1 winner,
	// 7 losers with 409 already_answered, ZERO 503 unavailable, barrier stays active!
	decExp := now.Add(time.Hour)
	if _, perr := auth.Engine().PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: opIngress, DecisionID: "dec-778899aabbcc", Rev: 1,
		BeadID: "demo-seeded-new", TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &decExp, AbsoluteUseUntilCap: &decExp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	}); perr != nil {
		t.Fatalf("PublishDecision for live Dolt race: %v", perr)
	}
	var (
		wgRace    sync.WaitGroup
		winners   atomic.Int32
		losers    atomic.Int32
		unavail   atomic.Int32
		otherErrs sync.Mutex
		otherList []string
	)
	startRace := make(chan struct{})
	for i := 0; i < 8; i++ {
		wgRace.Add(1)
		go func(idx int) {
			defer wgRace.Done()
			<-startRace
			eng := auth.Engine()
			if idx%2 == 1 {
				eng = authPeer.Engine()
			}
			_, perr := eng.CommitAgentChoice(ctx, waitauthority.CommitAgentChoiceRequest{
				FenceTerm: 1, Ingress: opIngress,
				DecisionID: "dec-778899aabbcc", Rev: 1, OptionID: "opt-1",
				AutonomyLevel: 5, AgentName: fmt.Sprintf("coord-%d", idx),
			})
			if perr == nil {
				winners.Add(1)
			} else if perr.Code == waitauthority.CodeAlreadyAnswered {
				losers.Add(1)
			} else if perr.Code == waitauthority.CodeUnavailable {
				unavail.Add(1)
			} else {
				otherErrs.Lock()
				otherList = append(otherList, fmt.Sprintf("idx=%d err=%v", idx, perr))
				otherErrs.Unlock()
			}
		}(i)
	}
	close(startRace)
	wgRace.Wait()
	if winners.Load() != 1 || losers.Load() != 7 || unavail.Load() != 0 || len(otherList) > 0 {
		t.Fatalf("live Dolt concurrent race on Q: winners=%d losers=%d unavail=%d other=%v (want 1/7/0/none)",
			winners.Load(), losers.Load(), unavail.Load(), otherList)
	}
	if auth.Store().Snapshot().Meta.Barrier != waitauthority.BarrierActive {
		t.Fatalf("live Dolt barrier unexpectedly entered %s after concurrent race on Q", auth.Store().Snapshot().Meta.Barrier)
	}

	// 9. Live Dolt 2.7.3 concurrent CommitHumanChoice race on ONE OPEN decision Q
	// with Mechanism A witness sealing across TWO independent DoltAuthorityStore
	// instances -> exactly 1 winner, 7 losers (409 nonce_spent/already_answered),
	// ZERO 503 unavailable, barrier stays active!
	pubKey, privKey, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	humCust := waitauthority.CustodyConfig{
		MechanismAConfigured: true,
		MechanismAKeys: map[string]waitauthority.PinnedOperatorKey{
			"op-live-signer-1": {
				OperatorChannelID: "op-live-signer-1",
				Scope:             waitauthority.ScopeHumanChoice,
				Algorithm:         "ed25519",
				PublicKey:         pubKey,
				OperatorName:      "operator",
			},
		},
	}
	authHum1, perr := NewBeadsAuthority(b, "inst-auth-0000000000000001", waitauthority.EngineConfig{Custody: humCust}, witness, waitauthority.NewFixedClock(now))
	if perr != nil {
		t.Fatalf("NewBeadsAuthority hum1: %v", perr)
	}
	authHum2, perr := NewBeadsAuthority(b, "inst-auth-0000000000000001", waitauthority.EngineConfig{Custody: humCust}, witness, waitauthority.NewFixedClock(now))
	if perr != nil {
		t.Fatalf("NewBeadsAuthority hum2: %v", perr)
	}
	humIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "operator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
		IngressMechanism: waitauthority.MechOperatorSigner, OperatorChannelID: "op-live-signer-1",
	}
	authDig := "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037"
	tRef := "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d"
	if _, perr := authHum1.Engine().PublishDecision(ctx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: humIngress, DecisionID: "dec-8899aabbccdd", Rev: 1,
		BeadID: "demo-seeded-new", TargetRef: tRef, AuthDigest: authDig,
		ExpiresAt: &decExp, AbsoluteUseUntilCap: &decExp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: true, Class: 5,
	}); perr != nil {
		t.Fatalf("PublishDecision human race: %v", perr)
	}
	opt1 := "opt-1"
	chgHum, perr := authHum1.Engine().IssueChallenge(ctx, waitauthority.IssueChallengeRequest{
		FenceTerm: 1, Ingress: humIngress, Scope: waitauthority.ScopeHumanChoice,
		DecisionID: "dec-8899aabbccdd", Rev: 1, Disposition: "answer",
		ChoiceTag: "option", OptionIDOrTextDigest: &opt1,
	})
	if perr != nil {
		t.Fatalf("IssueChallenge human race: %v", perr)
	}
	preHum, perr := (waitauthority.HumanChoiceSigningInput{
		AuthDigest: authDig, BeadID: "demo-seeded-new", BeadIncarnation: 1,
		ChallengeID: chgHum.ChallengeID, ChoiceTag: "option", ConfirmNonce: chgHum.Nonce,
		DecisionID: "dec-8899aabbccdd", Disposition: "answer",
		ExpiresAt: chgHum.ExpiresAt.UTC().Format(time.RFC3339), HistoryLineage: "inst-auth-0000000000000001",
		InstallationID: "inst-auth-0000000000000001", IssuedAt: chgHum.IssuedAt.UTC().Format(time.RFC3339),
		OperatorChannelID: "op-live-signer-1", OptionIDOrTextDigest: &opt1, Rev: 1, TargetRef: tRef,
	}).ValidateAndBuildPreimage()
	if perr != nil {
		t.Fatalf("preimage human race: %v", perr)
	}
	sigHum := ed25519.Sign(privKey, preHum)
	var (
		wgHum      sync.WaitGroup
		humWinners atomic.Int32
		humLosers  atomic.Int32
		humUnavail atomic.Int32
		humErrsMu  sync.Mutex
		humErrList []string
	)
	startHum := make(chan struct{})
	for i := 0; i < 8; i++ {
		wgHum.Add(1)
		go func(idx int) {
			defer wgHum.Done()
			<-startHum
			eng := authHum1.Engine()
			if idx%2 == 1 {
				eng = authHum2.Engine()
			}
			_, perr := eng.CommitHumanChoice(ctx, waitauthority.CommitHumanChoiceRequest{
				FenceTerm: 1, Ingress: humIngress,
				DecisionID: "dec-8899aabbccdd", Rev: 1, ChallengeID: chgHum.ChallengeID, ConfirmNonce: chgHum.Nonce,
				Disposition: "answer", ChoiceTag: "option", OptionID: &opt1,
				OperatorProof: &waitauthority.OperatorProof{
					OperatorChannelID: "op-live-signer-1", Algorithm: "ed25519", Signature: sigHum,
				},
			})
			if perr == nil {
				humWinners.Add(1)
			} else if perr.Code == waitauthority.CodeNonceSpent || perr.Code == waitauthority.CodeAlreadyAnswered {
				humLosers.Add(1)
			} else if perr.Code == waitauthority.CodeUnavailable {
				humUnavail.Add(1)
			} else {
				humErrsMu.Lock()
				humErrList = append(humErrList, fmt.Sprintf("idx=%d err=%v", idx, perr))
				humErrsMu.Unlock()
			}
		}(i)
	}
	close(startHum)
	wgHum.Wait()
	if humWinners.Load() != 1 || humLosers.Load() != 7 || humUnavail.Load() != 0 || len(humErrList) > 0 {
		t.Fatalf("live Dolt concurrent CommitHumanChoice race: winners=%d losers=%d unavail=%d other=%v (want 1/7/0/none)",
			humWinners.Load(), humLosers.Load(), humUnavail.Load(), humErrList)
	}
	if authHum1.Store().Snapshot().Meta.Barrier != waitauthority.BarrierActive {
		t.Fatalf("live Dolt barrier unexpectedly entered %s after concurrent CommitHumanChoice race", authHum1.Store().Snapshot().Meta.Barrier)
	}

	// 10. Live Dolt 2.7.3 ReopenBead close-gate bypass prevention:
	// NewStatus="CLOSED" / "closed" / " closed " / "deferred" MUST all refuse 400 invalid_request
	// without minting a wait_authority_close_guard row or closing the issue!
	for _, badStatus := range []waitauthority.BeadStatus{"CLOSED", "closed", " closed ", "deferred", "custom"} {
		if _, errReopen := auth.Engine().ReopenBead(ctx, waitauthority.ReopenBeadRequest{
			FenceTerm: 1, Ingress: opIngress, BeadID: "demo-seeded-new",
			NewStatus: badStatus, Reason: "attempted close bypass",
		}); errReopen == nil || errReopen.Code != waitauthority.CodeInvalidRequest {
			t.Fatalf("live Dolt ReopenBead(NewStatus=%q) must fail 400 invalid_request, got %v", badStatus, errReopen)
		}
	}
	if st, err := auth.Store().QueryIssueStatus(ctx, "demo-seeded-new"); err != nil || st == "closed" || strings.EqualFold(strings.TrimSpace(st), "closed") {
		t.Fatalf("live Dolt demo-seeded-new must stay non-closed after rejected ReopenBead attempts, got %q err=%v", st, err)
	}
	if rows, err := conn.query("SELECT COUNT(*) FROM wait_authority_close_guard"); err != nil || len(rows) == 0 || rows[0][0].val != "0" {
		t.Fatalf("live Dolt wait_authority_close_guard must remain empty, got rows=%+v err=%v", rows, err)
	}
}

func TestBeadsAuthorityPreWitnessCanceledCtxDoesNotBrickStopped(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	bead := &waitauthority.BeadRecord{
		BeadID: "work-0142", Kind: waitauthority.BeadKindTask, Incarnation: 1, Status: waitauthority.BeadStatusOpen,
	}
	auth, _, _, _ := newBeadsAuthorityHarness(t, waitauthority.CustodyConfig{}, now, bead)

	opIngress := waitauthority.IngressContext{
		Authenticated: true, PrincipalID: "coordinator", LookupEntitled: true, OperatorDiagnosticEntitled: true,
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	// Pre-witness canceled context across PublishDecision, SubmitRun, CancelObject,
	// AdmitEffectSlot, CommitAgentChoice, and CloseBead MUST return retryable 503
	// unavailable WITHOUT latching STOPPED barrier!
	exp := now.Add(time.Hour)
	if _, perr := auth.Engine().PublishDecision(canceledCtx, waitauthority.PublishDecisionRequest{
		FenceTerm: 1, Ingress: opIngress, DecisionID: "dec-1234567890ab", Rev: 1,
		BeadID: "work-0142", TargetRef: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		AuthDigest: "sha256:5affd47d2443606359f3fc290df3e7d35e4dc1d0d9abb024b5ceb191ee64d037",
		ExpiresAt:  &exp, AbsoluteUseUntilCap: &exp,
		OwnerActor: "coordinator", AllowedTextMode: "none", HumanOnly: false, Class: 3,
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("PublishDecision canceled ctx: expected 503 unavailable, got %v", perr)
	}
	if _, perr := auth.Engine().SubmitRun(canceledCtx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: opIngress, IdempotencyKey: "k-canceled-1", RunKind: "goal", BeadID: "work-0142",
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("SubmitRun canceled ctx: expected 503 unavailable, got %v", perr)
	}
	if _, perr := auth.Engine().CancelObject(canceledCtx, waitauthority.CancelObjectRequest{
		FenceTerm: 1, Ingress: opIngress, TargetKind: waitauthority.ObjectRun,
		TargetID: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d", BeadID: "work-0142", IdempotencyKey: "k-cnl-canceled", Reason: "test",
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("CancelObject canceled ctx: expected 503 unavailable, got %v", perr)
	}
	if _, perr := auth.Engine().AdmitEffectSlot(canceledCtx, waitauthority.AdmitEffectSlotRequest{
		FenceTerm: 1, Ingress: opIngress, TargetID: "run-a-2a7b3c8d4e9f5a0b6c1d7e2f8a3b9c4d",
		SlotID: "slot-1", ReceiptID: "rcpt-000000000001", Attempt: 1, Kind: "github.pr.merge", SinkFenceable: true,
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("AdmitEffectSlot canceled ctx: expected 503 unavailable, got %v", perr)
	}
	if _, perr := auth.Engine().CommitAgentChoice(canceledCtx, waitauthority.CommitAgentChoiceRequest{
		FenceTerm: 1, Ingress: opIngress, DecisionID: "dec-1234567890ab", Rev: 1, OptionID: "opt-1", AutonomyLevel: 5,
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("CommitAgentChoice canceled ctx: expected 503 unavailable, got %v", perr)
	}
	if _, perr := auth.Engine().CloseBead(canceledCtx, waitauthority.CloseBeadRequest{
		FenceTerm: 1, Ingress: opIngress, Mode: waitauthority.CloseModeStandaloneVerifier,
		WriterKind: "worker", BeadID: "work-0142", AutonomyLevel: 5,
	}); perr == nil || perr.Code != waitauthority.CodeUnavailable {
		t.Fatalf("CloseBead canceled ctx: expected 503 unavailable, got %v", perr)
	}

	// Installation MUST still be BarrierActive and healthy callers succeed immediately!
	if snap := auth.Store().Snapshot(); snap.Meta.Barrier != waitauthority.BarrierActive || snap.Meta.CommitPos != 0 {
		t.Fatalf("pre-witness canceled ctx bricked store: barrier=%s commit_pos=%d", snap.Meta.Barrier, snap.Meta.CommitPos)
	}
	if _, perr := auth.Engine().SubmitRun(ctx, waitauthority.SubmitRunRequest{
		FenceTerm: 1, Ingress: opIngress, IdempotencyKey: "k-healthy-after-cancel", RunKind: "goal", BeadID: "work-0142",
	}); perr != nil {
		t.Fatalf("healthy caller after pre-witness canceled ctx failed: %v", perr)
	}
}
