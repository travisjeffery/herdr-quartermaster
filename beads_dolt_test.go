package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeMySQLServer speaks enough of the MySQL protocol 41 wire format to test
// handshake auth, COM_QUERY text resultsets, NULLs, errors, and fallback paths
// deterministically without needing an external server binary.
type fakeMySQLServer struct {
	ln           net.Listener
	plugin       string
	password     string
	deprecateEOF bool
	onQuery      func(sql string) (cols []string, rows [][]mysqlField, errMsg string)

	mu      sync.Mutex
	queries []string
	conns   int
	dbSeen  string
	user    string
}

func startFakeMySQLServer(t *testing.T, plugin, password string, deprecateEOF bool, onQuery func(string) ([]string, [][]mysqlField, string)) *fakeMySQLServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeMySQLServer{
		ln:           ln,
		plugin:       plugin,
		password:     password,
		deprecateEOF: deprecateEOF,
		onQuery:      onQuery,
	}
	t.Cleanup(func() { _ = ln.Close() })
	go s.serve()
	return s
}

func (s *fakeMySQLServer) port() int {
	return s.ln.Addr().(*net.TCPAddr).Port
}

func (s *fakeMySQLServer) serve() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.handle(conn)
	}
}

func (s *fakeMySQLServer) handle(conn net.Conn) {
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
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

	scramble := []byte("12345678901234567890")
	caps := mysqlClientLongPassword | mysqlClientProtocol41 | mysqlClientConnectWithDB |
		mysqlClientTransactions | mysqlClientSecureConnection | mysqlClientPluginAuth |
		mysqlClientPluginAuthLenenc
	if s.deprecateEOF {
		caps |= mysqlClientDeprecateEOF
	}
	plugin := s.plugin
	if plugin == "" {
		plugin = "mysql_native_password"
	}

	var hs []byte
	hs = append(hs, 10)
	hs = append(hs, "8.0.33-dolt-mock"...)
	hs = append(hs, 0)
	var cid [4]byte
	binary.LittleEndian.PutUint32(cid[:], 1)
	hs = append(hs, cid[:]...)
	hs = append(hs, scramble[:8]...)
	hs = append(hs, 0)
	hs = append(hs, byte(caps), byte(caps>>8))
	hs = append(hs, mysqlCharsetUTF84)
	hs = append(hs, 0x02, 0x00) // status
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

	resp, err := readPkt()
	if err != nil || len(resp) < 32 {
		return
	}
	clientCaps := binary.LittleEndian.Uint32(resp[0:4])
	pos := 32
	nul := bytes.IndexByte(resp[pos:], 0)
	if nul < 0 {
		return
	}
	user := string(resp[pos : pos+nul])
	pos += nul + 1
	var authResp []byte
	if clientCaps&mysqlClientPluginAuthLenenc != 0 {
		n, c, err := readLenEncInt(resp[pos:])
		if err != nil {
			return
		}
		pos += c
		authResp = resp[pos : pos+int(n)]
		pos += int(n)
	} else {
		n := int(resp[pos])
		pos++
		authResp = resp[pos : pos+n]
		pos += n
	}
	db := ""
	if clientCaps&mysqlClientConnectWithDB != 0 && pos < len(resp) {
		if dn := bytes.IndexByte(resp[pos:], 0); dn >= 0 {
			db = string(resp[pos : pos+dn])
		}
	}

	wantAuth, _ := mysqlAuthResponse(plugin, s.password, scramble)
	if !bytes.Equal(authResp, wantAuth) {
		_ = writePkt(mysqlErrPkt(1045, "Access denied for user"))
		return
	}
	if plugin == "caching_sha2_password" && s.password != "" {
		if err := writePkt([]byte{0x01, 0x03}); err != nil {
			return
		}
	}
	if err := writePkt([]byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}); err != nil {
		return
	}

	s.mu.Lock()
	s.conns++
	s.user = user
	s.dbSeen = db
	s.mu.Unlock()

	for {
		cmd, err := readPkt()
		if err != nil || len(cmd) == 0 {
			return
		}
		switch cmd[0] {
		case mysqlComQuit:
			return
		case mysqlComQuery:
			sql := string(cmd[1:])
			s.mu.Lock()
			s.queries = append(s.queries, sql)
			s.mu.Unlock()
			cols, rows, errMsg := s.onQuery(sql)
			if errMsg != "" {
				_ = writePkt(mysqlErrPkt(1064, errMsg))
				continue
			}
			if len(cols) == 0 && len(rows) == 0 {
				if err := writePkt([]byte{0x00, 0x01, 0x00, 0x02, 0x00, 0x00, 0x00}); err != nil {
					return
				}
				continue
			}
			if err := writePkt(appendLenEncInt(nil, uint64(len(cols)))); err != nil {
				return
			}
			for _, name := range cols {
				if err := writePkt(mysqlColDefPkt(name)); err != nil {
					return
				}
			}
			if !s.deprecateEOF {
				if err := writePkt([]byte{0xfe, 0x00, 0x00, 0x02, 0x00}); err != nil {
					return
				}
			}
			for _, row := range rows {
				var rp []byte
				for _, f := range row {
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
			if s.deprecateEOF {
				if err := writePkt([]byte{0xfe, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}); err != nil {
					return
				}
			} else {
				if err := writePkt([]byte{0xfe, 0x00, 0x00, 0x02, 0x00}); err != nil {
					return
				}
			}
		}
	}
}

func mysqlErrPkt(code uint16, msg string) []byte {
	var b []byte
	b = append(b, 0xff, byte(code), byte(code>>8))
	b = append(b, "#HY000"...)
	b = append(b, msg...)
	return b
}

func mysqlColDefPkt(name string) []byte {
	var b []byte
	for _, s := range []string{"def", "demo", "issues", "issues", name, name} {
		b = appendLenEncInt(b, uint64(len(s)))
		b = append(b, s...)
	}
	b = append(b, 0x0c, 0x2d, 0x00, 0x00, 0x01, 0x00, 0x00, 0xfd, 0x00, 0x00, 0x00, 0x00, 0x00)
	return b
}

func fVal(s string) mysqlField { return mysqlField{valid: true, val: s} }
func fNull() mysqlField        { return mysqlField{} }

func TestResolveDoltServerConfigPrecedence(t *testing.T) {
	root := t.TempDir()
	beadsDir := filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Embedded mode returns ok=false with zero overhead.
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{"dolt_mode":"embedded","dolt_database":"demo"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := resolveDoltServerConfig(beadsDir, true); ok {
		t.Fatal("embedded mode should not enable Dolt server config")
	}

	// Server mode resolves metadata.json + dolt-server.port + credentials file.
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(`{
		"dolt_mode": "server",
		"dolt_database": "projdb",
		"dolt_server_host": "127.0.0.1",
		"dolt_server_port": 3308,
		"dolt_server_user": "reader"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(beadsDir, "dolt-server.port"), []byte("3399\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	credFile := filepath.Join(root, "credentials")
	if err := os.WriteFile(credFile, []byte("# comment\n[127.0.0.1:3399]\npassword = from-creds\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_CREDENTIALS_FILE", credFile)

	cfg, ok := resolveDoltServerConfig(beadsDir, true)
	if !ok {
		t.Fatal("expected server mode enabled")
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 3399 || cfg.User != "reader" || cfg.Database != "projdb" || cfg.Password != "from-creds" || cfg.TLS {
		t.Fatalf("unexpected resolved config: %+v", cfg)
	}

	// Env overrides take precedence over port file / metadata / credentials.
	t.Setenv("BEADS_DOLT_SERVER_HOST", "10.0.0.5")
	t.Setenv("BEADS_DOLT_SERVER_PORT", "4400")
	t.Setenv("BEADS_DOLT_SERVER_USER", "envuser")
	t.Setenv("BEADS_DOLT_SERVER_DATABASE", "envdb")
	t.Setenv("BEADS_DOLT_PASSWORD", "from-env")
	t.Setenv("BEADS_DOLT_SERVER_TLS", "true")
	cfgEnv, ok := resolveDoltServerConfig(beadsDir, true)
	if !ok {
		t.Fatal("expected server mode enabled")
	}
	if cfgEnv.Host != "10.0.0.5" || cfgEnv.Port != 4400 || cfgEnv.User != "envuser" || cfgEnv.Database != "envdb" || cfgEnv.Password != "from-env" || !cfgEnv.TLS {
		t.Fatalf("env overrides failed: %+v", cfgEnv)
	}

	// Pinned Beads{dir} (allowAmbientEnv=false) ignores ambient BEADS_DOLT_* overrides.
	cfgPinned, ok := resolveDoltServerConfig(beadsDir, false)
	if !ok {
		t.Fatal("expected server mode enabled for pinned dir")
	}
	if cfgPinned.Host != "127.0.0.1" || cfgPinned.Port != 3399 || cfgPinned.User != "reader" || cfgPinned.Database != "projdb" || cfgPinned.Password != "" || cfgPinned.TLS {
		t.Fatalf("pinned config leaked ambient env: %+v", cfgPinned)
	}
}

func TestBeadsDoltServerDirectReadsAndFallback(t *testing.T) {
	issueCols := []string{"id", "title", "notes", "description", "created_at", "status", "priority", "issue_type", "assignee", "updated_at", "closed_at", "close_reason"}
	srv := startFakeMySQLServer(t, "mysql_native_password", "s3cret", true, func(sql string) ([]string, [][]mysqlField, string) {
		switch {
		case strings.Contains(sql, "FROM labels"):
			return []string{"issue_id", "label"}, [][]mysqlField{
				{fVal("task-1"), fVal("alpha")},
				{fVal("task-2"), fVal("next")},
			}, ""
		case strings.Contains(sql, "FROM dependencies"):
			return []string{"issue_id", "type", "target"}, [][]mysqlField{
				{fVal("task-2"), fVal("parent-child"), fVal("epic-1")},
				{fVal("task-2"), fVal("blocks"), fVal("task-1")},
			}, ""
		case strings.Contains(sql, "FROM config"):
			if strings.Contains(sql, "kv.memory.prefs") {
				return []string{"value"}, [][]mysqlField{{fVal("always-verify")}}, ""
			}
			return []string{"value"}, nil, ""
		case strings.Contains(sql, "FROM ready_issues"):
			return issueCols, [][]mysqlField{
				{fVal("task-2"), fVal("Ready task"), fVal("n2"), fVal("d2"), fVal("2026-11-28 10:00:00"), fVal("open"), fVal("1"), fVal("task"), fNull(), fVal("2026-11-28 11:00:00"), fNull(), fVal("")},
			}, ""
		case strings.Contains(sql, "WHERE id = 'task-1'"):
			return issueCols, [][]mysqlField{
				{fVal("task-1"), fVal("Active task"), fVal("note 1"), fVal("desc 1"), fVal("2026-11-28 09:00:00"), fVal("in_progress"), fVal("1"), fVal("task"), fVal("worker"), fVal("2026-11-28 12:00:00"), fNull(), fVal("")},
			}, ""
		case strings.Contains(sql, "WHERE id = 'missing-1'"):
			return issueCols, nil, ""
		case strings.Contains(sql, "FROM issues"):
			return issueCols, [][]mysqlField{
				{fVal("task-1"), fVal("Active task"), fVal("note 1"), fVal("desc 1"), fVal("2026-11-28 09:00:00"), fVal("in_progress"), fVal("1"), fVal("task"), fVal("worker"), fVal("2026-11-28 12:00:00"), fNull(), fVal("")},
				{fVal("task-2"), fVal("Next task"), fVal("note 2"), fVal("desc 2"), fVal("2026-11-28 10:00:00"), fVal("open"), fVal("2"), fVal("task"), fNull(), fVal("2026-11-28 11:00:00"), fNull(), fVal("")},
			}, ""
		default:
			return nil, nil, "unexpected query: " + sql
		}
	})

	root := t.TempDir()
	t.Setenv("QUARTERMASTER_STATE_DIR", filepath.Join(root, "state"))
	beadsDir := filepath.Join(root, ".beads")
	if err := os.MkdirAll(beadsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta := fmt.Sprintf(`{"dolt_mode":"server","dolt_database":"demo","dolt_server_host":"127.0.0.1","dolt_server_port":%d,"dolt_server_user":"root"}`, srv.port())
	if err := os.WriteFile(filepath.Join(beadsDir, "metadata.json"), []byte(meta), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("BEADS_DIR", beadsDir)
	t.Setenv("BEADS_DOLT_PASSWORD", "s3cret")

	// Install a fake bd stub that records calls so we prove reads make zero bd
	// spawns while writes and not-found fallbacks still use bd CLI.
	binDir := filepath.Join(root, "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	countFile := filepath.Join(root, "bd.calls")
	bdScript := `#!/bin/sh
echo "$*" >> ` + shellQuote(countFile) + `
case "$1" in
  show) echo '{"error":"issue not found"}'; exit 1 ;;
  recall) echo '{"found":false,"key":"missing"}'; exit 0 ;;
  note) exit 0 ;;
  list) echo '[{"id":"cli-fallback","status":"open","title":"From CLI"}]' ;;
  *) echo '[]' ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(bdScript), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	bd := Beads{}
	// 1. NonClosed served via Dolt SQL with labels, dependencies, and Parent hydrated.
	beads, err := bd.NonClosed()
	if err != nil {
		t.Fatalf("NonClosed: %v", err)
	}
	if len(beads) != 2 || beads[0].ID != "task-1" || beads[0].Assignee != "worker" || !beads[0].HasLabel("alpha") {
		t.Fatalf("unexpected NonClosed beads[0]: %+v", beads)
	}
	if beads[1].Parent != "epic-1" || len(beads[1].Dependencies) != 2 || !beads[1].HasLabel("next") {
		t.Fatalf("unexpected NonClosed beads[1]: %+v", beads[1])
	}

	// 2. Ready served via Dolt SQL.
	ready, err := bd.Ready()
	if err != nil || len(ready) != 1 || ready[0].ID != "task-2" {
		t.Fatalf("Ready = %+v, err=%v", ready, err)
	}

	// 3. Show found served via Dolt SQL.
	shown, err := bd.Show("task-1")
	if err != nil || shown.ID != "task-1" || shown.Description != "desc 1" || !shown.HasLabel("alpha") {
		t.Fatalf("Show = %+v, err=%v", shown, err)
	}

	// 4. Recall found served via Dolt SQL.
	val, err := bd.Recall("prefs")
	if err != nil || val != "always-verify" {
		t.Fatalf("Recall = %q, err=%v", val, err)
	}

	// Zero bd spawns so far!
	if n := readCallCount(countFile); n != 0 {
		t.Fatalf("expected 0 bd spawns for Dolt SQL reads, got %d", n)
	}

	// 5. Writes ALWAYS go through bd CLI.
	if err := bd.Note("task-1", "a note"); err != nil {
		t.Fatalf("Note: %v", err)
	}
	if n := readCallCount(countFile); n != 1 {
		t.Fatalf("expected Note to spawn bd CLI, calls = %d", n)
	}

	// 6. Show not-found falls back to bd CLI so errBeadNotFound semantics stay exact.
	if _, err := bd.Show("missing-1"); err == nil || !strings.Contains(err.Error(), "bead not found") {
		t.Fatalf("Show(missing-1) err = %v, want errBeadNotFound", err)
	}
	if n := readCallCount(countFile); n != 2 {
		t.Fatalf("expected Show fallback to spawn bd CLI, calls = %d", n)
	}

	// 7. When Dolt server is unreachable, fall back to last-touched cache, then bd CLI.
	_ = srv.ln.Close()
	if err := os.WriteFile(filepath.Join(beadsDir, "last-touched"), []byte("task-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// First call after server closes misses cache -> falls back to bd CLI and warms cache.
	fb1, err := bd.NonClosed()
	if err != nil || len(fb1) != 1 || fb1[0].ID != "cli-fallback" {
		t.Fatalf("CLI fallback = %+v, err=%v", fb1, err)
	}
	if n := readCallCount(countFile); n != 3 {
		t.Fatalf("expected 3 bd calls after CLI fallback, got %d", n)
	}
	// Second call while server is still down serves from the warm last-touched cache!
	fb2, err := bd.NonClosed()
	if err != nil || len(fb2) != 1 || fb2[0].ID != "cli-fallback" {
		t.Fatalf("cache fallback = %+v, err=%v", fb2, err)
	}
	if n := readCallCount(countFile); n != 3 {
		t.Fatalf("expected cache hit on second fallback call (3 bd calls), got %d", n)
	}
}

func TestMySQLCachingSHA2AndLegacyEOF(t *testing.T) {
	t.Parallel()
	srv := startFakeMySQLServer(t, "caching_sha2_password", "top-secret", false, func(sql string) ([]string, [][]mysqlField, string) {
		return []string{"v"}, [][]mysqlField{{fVal("ok-val")}}, ""
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, mysqlConnConfig{
		Host:     "127.0.0.1",
		Port:     srv.port(),
		User:     "root",
		Password: "top-secret",
		Database: "demo",
	})
	if err != nil {
		t.Fatalf("dialMySQL caching_sha2_password: %v", err)
	}
	defer conn.Close()
	rows, err := conn.query("SELECT 'ok-val'")
	if err != nil || len(rows) != 1 || len(rows[0]) != 1 || rows[0][0].val != "ok-val" {
		t.Fatalf("query = %+v, err=%v", rows, err)
	}

	// TLS requested against a server without CLIENT_SSL fails closed.
	if _, err := dialMySQL(ctx, mysqlConnConfig{
		Host:     "127.0.0.1",
		Port:     srv.port(),
		User:     "root",
		Password: "top-secret",
		Database: "demo",
		TLS:      true,
	}); err == nil || !strings.Contains(err.Error(), "TLS") {
		t.Fatalf("expected TLS fail-closed error, got %v", err)
	}

	// Wrong password returns MySQL auth error.
	if _, err := dialMySQL(ctx, mysqlConnConfig{
		Host:     "127.0.0.1",
		Port:     srv.port(),
		User:     "root",
		Password: "wrong",
		Database: "demo",
	}); err == nil || !strings.Contains(err.Error(), "1045") {
		t.Fatalf("expected auth error 1045, got %v", err)
	}
}

func TestSQLQuoteEscaping(t *testing.T) {
	t.Parallel()
	got := sqlQuote("a'b\\c\nd\re\x00f\x1ag")
	want := `'a\'b\\c\nd\re\0f\Zg'`
	if got != want {
		t.Fatalf("sqlQuote = %s, want %s", got, want)
	}
}

func TestParseDoltListArgs(t *testing.T) {
	t.Parallel()
	f, err := parseDoltListArgs([]string{"--status", "open,in_progress", "--label", "next", "--brief", "--closed-after", "2026-11-01T00:00:00Z"})
	if err != nil {
		t.Fatalf("parseDoltListArgs: %v", err)
	}
	if len(f.statuses) != 2 || len(f.labels) != 1 || !f.brief || f.closedAfter.IsZero() {
		t.Fatalf("unexpected filter: %+v", f)
	}
	if _, err := parseDoltListArgs([]string{"--assignee", "alice"}); err != errDoltUnsupported {
		t.Fatalf("unsupported flag err = %v, want errDoltUnsupported", err)
	}
	_ = strconv.Itoa(0)
}

func TestBeadsDoltLiveServerParity(t *testing.T) {
	doltBin := strings.TrimSpace(os.Getenv("BEADS_DOLT_BIN"))
	if doltBin == "" {
		var err error
		doltBin, err = exec.LookPath("dolt")
		if err != nil {
			t.Skip("dolt binary not found on PATH (set BEADS_DOLT_BIN to run live Dolt parity test)")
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

	runCmd := func(dir string, name string, args ...string) string {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "BEADS_DIR="+beadsDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %v failed: %v\n%s", name, args, err, string(out))
		}
		return string(out)
	}

	runCmd(root, "git", "init", "-q")
	runCmd(root, bdBin, "init", "--prefix", "demo", "--stealth", "-q")

	// Start real `dolt sql-server` immediately after `bd init` so subsequent bd
	// CLI setup and ground-truth queries share one warm server instead of
	// cold-opening embedded Dolt 14 times.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	srvCmd := exec.CommandContext(ctx, doltBin, "sql-server",
		"--host", "127.0.0.1",
		"--port", strconv.Itoa(port),
		"--data-dir", filepath.Join(beadsDir, "embeddeddolt"),
	)
	var srvStderr bytes.Buffer
	srvCmd.Stderr = &srvStderr
	if err := srvCmd.Start(); err != nil {
		cancel()
		t.Fatalf("start dolt sql-server: %v", err)
	}
	t.Cleanup(func() {
		cancel()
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

	runCmd(root, bdBin, "config", "set", "status.custom", "needs_me")

	parent, err := (Beads{dir: beadsDir}).Create(BeadCreateOpts{Title: "Parent epic", Type: "epic", Priority: 1})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	child, err := (Beads{dir: beadsDir}).Create(BeadCreateOpts{
		Title:       "Ready child",
		Type:        "task",
		Priority:    2,
		Description: "Detailed description",
		Parent:      parent.ID,
		Labels:      []string{"next", "alpha"},
	})
	if err != nil {
		t.Fatalf("create child: %v", err)
	}
	blocked, err := (Beads{dir: beadsDir}).Create(BeadCreateOpts{
		Title:     "Blocked task",
		Type:      "task",
		Priority:  1,
		BlockedBy: []string{child.ID},
	})
	if err != nil {
		t.Fatalf("create blocked: %v", err)
	}
	if err := (Beads{dir: beadsDir}).Note(child.ID, "progress note"); err != nil {
		t.Fatalf("note child: %v", err)
	}
	if err := (Beads{dir: beadsDir}).SetStatus(blocked.ID, StatusInProgress); err != nil {
		t.Fatalf("set status: %v", err)
	}
	runCmd(root, bdBin, "remember", "verified value", "--key", "live-key")

	// Capture real bd CLI ground truth concurrently against the running Dolt server.
	runBDJSON := func(args ...string) ([]byte, error) {
		cmd := exec.Command(bdBin, args...)
		cmd.Dir = root
		cmd.Env = beadsEnv(os.Environ(), beadsDir, "")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("bd %v failed: %v\n%s", args, err, strings.TrimSpace(stderr.String()))
		}
		return stdout.Bytes(), nil
	}
	cliList := func(args ...string) ([]Bead, error) {
		out, err := runBDJSON(append([]string{"list", "--json", "--limit", "0"}, args...)...)
		if err != nil {
			return nil, err
		}
		var list []Bead
		if len(bytes.TrimSpace(out)) > 0 {
			if err := json.Unmarshal(out, &list); err != nil {
				return nil, fmt.Errorf("CLI list %v unmarshal: %v\n%s", args, err, string(out))
			}
		}
		return list, nil
	}
	var (
		cliNonClosed, cliActive, cliNext, cliReady []Bead
		cliShow                                    Bead
		cliRecall                                  string
		cliErrs                                    [6]error
		cliWG                                      sync.WaitGroup
	)
	cliWG.Add(6)
	go func() {
		defer cliWG.Done()
		cliNonClosed, cliErrs[0] = cliList("--status", strings.Join(boardStatuses, ","))
	}()
	go func() {
		defer cliWG.Done()
		cliActive, cliErrs[1] = cliList("--status", strings.Join([]string{StatusInProgress, StatusNeedsMe, StatusBlocked}, ","))
	}()
	go func() {
		defer cliWG.Done()
		cliNext, cliErrs[2] = cliList("--status", StatusOpen, "--label", LabelNext)
	}()
	go func() {
		defer cliWG.Done()
		out, err := runBDJSON("ready", "--json", "--limit", "30")
		if err != nil {
			cliErrs[3] = err
			return
		}
		if len(bytes.TrimSpace(out)) > 0 {
			if err := json.Unmarshal(out, &cliReady); err != nil {
				cliErrs[3] = fmt.Errorf("CLI ready unmarshal: %v\n%s", err, string(out))
			}
		}
	}()
	go func() {
		defer cliWG.Done()
		out, err := runBDJSON("show", child.ID, "--json")
		if err != nil {
			cliErrs[4] = err
			return
		}
		var list []Bead
		if err := json.Unmarshal(out, &list); err != nil || len(list) == 0 {
			cliErrs[4] = fmt.Errorf("CLI show unmarshal: %v\n%s", err, string(out))
			return
		}
		cliShow = list[0]
	}()
	go func() {
		defer cliWG.Done()
		out, err := runBDJSON("recall", "live-key", "--json")
		if err != nil {
			cliErrs[5] = err
			return
		}
		var recallPayload struct {
			Found bool   `json:"found"`
			Value string `json:"value"`
		}
		if err := json.Unmarshal(out, &recallPayload); err != nil || !recallPayload.Found {
			cliErrs[5] = fmt.Errorf("CLI recall unmarshal: %v\n%s", err, string(out))
			return
		}
		cliRecall = recallPayload.Value
	}()
	cliWG.Wait()
	for _, cerr := range cliErrs {
		if cerr != nil {
			t.Fatal(cerr)
		}
	}

	// Replace PATH with a failing `bd` to prove every read goes directly over
	// the pure-Go MySQL wire client.
	failBin := filepath.Join(root, "fail-bin")
	if err := os.MkdirAll(failBin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(failBin, "bd"), []byte("#!/bin/sh\necho 'bd CLI should not be called' >&2\nexit 99\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", failBin)

	idsOf := func(list []Bead) []string {
		out := make([]string, len(list))
		for i, b := range list {
			out[i] = b.ID
		}
		return out
	}

	sqlNonClosed, err := (Beads{dir: beadsDir}).NonClosed()
	if err != nil {
		t.Fatalf("Dolt SQL NonClosed: %v", err)
	}
	if !slices.Equal(idsOf(sqlNonClosed), idsOf(cliNonClosed)) {
		t.Fatalf("NonClosed IDs mismatch:\nSQL: %v\nCLI: %v", idsOf(sqlNonClosed), idsOf(cliNonClosed))
	}

	sqlActive, err := (Beads{dir: beadsDir}).Active()
	if err != nil {
		t.Fatalf("Dolt SQL Active: %v", err)
	}
	if !slices.Equal(idsOf(sqlActive), idsOf(cliActive)) {
		t.Fatalf("Active IDs mismatch:\nSQL: %v\nCLI: %v", idsOf(sqlActive), idsOf(cliActive))
	}

	sqlNext, err := (Beads{dir: beadsDir}).Next()
	if err != nil {
		t.Fatalf("Dolt SQL Next: %v", err)
	}
	if !slices.Equal(idsOf(sqlNext), idsOf(cliNext)) {
		t.Fatalf("Next IDs mismatch:\nSQL: %v\nCLI: %v", idsOf(sqlNext), idsOf(cliNext))
	}

	sqlReady, err := (Beads{dir: beadsDir}).Ready()
	if err != nil {
		t.Fatalf("Dolt SQL Ready: %v", err)
	}
	if !slices.Equal(idsOf(sqlReady), idsOf(cliReady)) {
		t.Fatalf("Ready IDs mismatch:\nSQL: %v\nCLI: %v", idsOf(sqlReady), idsOf(cliReady))
	}

	sqlShow, err := (Beads{dir: beadsDir}).Show(child.ID)
	if err != nil {
		t.Fatalf("Dolt SQL Show: %v", err)
	}
	if sqlShow.ID != cliShow.ID || sqlShow.Title != cliShow.Title || sqlShow.Description != cliShow.Description ||
		sqlShow.Notes != cliShow.Notes || sqlShow.Parent != cliShow.Parent || !slices.Equal(sqlShow.Labels, cliShow.Labels) {
		t.Fatalf("Show mismatch:\nSQL: %+v\nCLI: %+v", sqlShow, cliShow)
	}

	sqlRecall, err := (Beads{dir: beadsDir}).Recall("live-key")
	if err != nil || sqlRecall != cliRecall {
		t.Fatalf("Recall mismatch: SQL=%q (err=%v), CLI=%q", sqlRecall, err, cliRecall)
	}
}

func TestBeadsDoltMySQLTxExec(t *testing.T) {
	srv := startFakeMySQLServer(t, "mysql_native_password", "pw", true, func(sql string) ([]string, [][]mysqlField, string) {
		if strings.Contains(sql, "FAIL_STMT") {
			return nil, nil, "simulated failure"
		}
		return nil, nil, ""
	})
	cfg := mysqlConnConfig{
		Host:     "127.0.0.1",
		Port:     srv.port(),
		User:     "root",
		Password: "pw",
		Database: "demo",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, cfg)
	if err != nil {
		t.Fatalf("dialMySQL: %v", err)
	}
	defer conn.Close()

	// Commit path.
	if err := conn.withTx(func() error {
		res, err := conn.exec("UPDATE issues SET status = 'in_progress' WHERE id = 'work-1'")
		if err != nil {
			return err
		}
		if res.AffectedRows != 1 {
			t.Fatalf("AffectedRows = %d, want 1", res.AffectedRows)
		}
		return nil
	}); err != nil {
		t.Fatalf("withTx commit: %v", err)
	}

	// Rollback path on SQL error.
	if err := conn.withTx(func() error {
		_, err := conn.exec("UPDATE issues SET status = 'FAIL_STMT'")
		return err
	}); err == nil {
		t.Fatal("expected error from FAIL_STMT")
	}

	srv.mu.Lock()
	got := slices.Clone(srv.queries)
	srv.mu.Unlock()
	want := []string{
		"BEGIN",
		"UPDATE issues SET status = 'in_progress' WHERE id = 'work-1'",
		"COMMIT",
		"BEGIN",
		"UPDATE issues SET status = 'FAIL_STMT'",
		"ROLLBACK",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("SQL sequence mismatch:\ngot:  %v\nwant: %v", got, want)
	}
}
