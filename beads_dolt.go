package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// beadsMetadata mirrors the Dolt fields of .beads/metadata.json written by bd.
type beadsMetadata struct {
	Backend          string `json:"backend"`
	DoltMode         string `json:"dolt_mode"`
	DoltDatabase     string `json:"dolt_database"`
	DoltDataDir      string `json:"dolt_data_dir"`
	DoltServerHost   string `json:"dolt_server_host"`
	DoltServerPort   int    `json:"dolt_server_port"`
	DoltServerUser   string `json:"dolt_server_user"`
	DoltServerTLS    bool   `json:"dolt_server_tls"`
	DoltServerSocket string `json:"dolt_server_socket"`
}

// errDoltUnsupported signals that a read query cannot be served directly via
// SQL and should fall back transparently to cache / bd CLI.
var errDoltUnsupported = errors.New("unsupported dolt read query")

func readBeadsMetadata(beadsDir string) (beadsMetadata, bool) {
	if beadsDir == "" {
		return beadsMetadata{}, false
	}
	b, err := os.ReadFile(filepath.Join(beadsDir, "metadata.json"))
	if err != nil {
		return beadsMetadata{}, false
	}
	var m beadsMetadata
	if err := json.Unmarshal(b, &m); err != nil {
		return beadsMetadata{}, false
	}
	return m, true
}

func envBool(key string) (val, set bool) {
	raw, ok := os.LookupEnv(key)
	if !ok {
		return false, false
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off", "":
		return false, true
	default:
		return false, false
	}
}

func isLocalHostAddr(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "" || h == "127.0.0.1" || h == "localhost" || h == "::1"
}

// readBeadsYAMLConfig extracts simple `dolt:` keys from .beads/config.yaml
// without pulling a YAML dependency into go.mod.
func readBeadsYAMLConfig(beadsDir string) map[string]string {
	out := map[string]string{}
	if beadsDir == "" {
		return out
	}
	raw, err := os.ReadFile(filepath.Join(beadsDir, "config.yaml"))
	if err != nil {
		return out
	}
	inDolt := false
	doltIndent := -1
	for _, line := range strings.Split(string(raw), "\n") {
		if i := strings.IndexByte(line, '#'); i >= 0 {
			line = line[:i]
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if indent == 0 {
			inDolt = false
			doltIndent = -1
			if k, v, ok := strings.Cut(trimmed, ":"); ok {
				k = strings.TrimSpace(k)
				v = unquoteYAMLValue(v)
				if k == "dolt" && v == "" {
					inDolt = true
					continue
				}
				if strings.HasPrefix(k, "dolt.") && v != "" {
					out[strings.TrimPrefix(k, "dolt.")] = v
				}
			}
			continue
		}
		if inDolt {
			if doltIndent < 0 {
				doltIndent = indent
			}
			if indent != doltIndent {
				continue
			}
			if k, v, ok := strings.Cut(trimmed, ":"); ok {
				k = strings.TrimSpace(k)
				v = unquoteYAMLValue(v)
				if k != "" && v != "" {
					out[k] = v
				}
			}
		}
	}
	return out
}

func unquoteYAMLValue(v string) string {
	v = strings.TrimSpace(v)
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		return v[1 : len(v)-1]
	}
	return v
}

func defaultBeadsCredentialsPath() string {
	if runtime.GOOS == "windows" {
		if dir, err := os.UserConfigDir(); err == nil && dir != "" {
			return filepath.Join(dir, "beads", "credentials")
		}
	}
	return filepath.Join(configBase(), "beads", "credentials")
}

// lookupBeadsCredentialsPassword reads an INI credentials file formatted as:
//
//	[host:port]
//	password = secret
func lookupBeadsCredentialsPassword(path, host string, port int) string {
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	wantSection := net.JoinHostPort(host, strconv.Itoa(port))
	inSection := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sec := strings.TrimSpace(line[1 : len(line)-1])
			inSection = strings.EqualFold(sec, wantSection)
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(k), "password") {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// resolveDoltServerConfig inspects .beads/metadata.json (and bd-compatible env
// vars, .beads/dolt-server.port, config.yaml, and credentials file) to decide
// whether direct read-only Dolt SQL queries are enabled. Embedded mode returns
// ok=false immediately with zero network or credentials overhead.
func resolveDoltServerConfig(beadsDir string, allowAmbientEnv bool) (mysqlConnConfig, bool) {
	meta, hasMeta := readBeadsMetadata(beadsDir)
	serverMode := false
	if hasMeta {
		if strings.EqualFold(meta.DoltMode, "server") || (meta.DoltServerHost != "" && !isLocalHostAddr(meta.DoltServerHost)) {
			serverMode = true
		}
	}
	if !serverMode && allowAmbientEnv {
		if v, set := envBool("BEADS_DOLT_SERVER_MODE"); set && v {
			serverMode = true
		}
	}
	if !serverMode {
		return mysqlConnConfig{}, false
	}

	yamlCfg := readBeadsYAMLConfig(beadsDir)

	host := ""
	if allowAmbientEnv {
		host = strings.TrimSpace(os.Getenv("BEADS_DOLT_SERVER_HOST"))
	}
	if host == "" {
		host = strings.TrimSpace(meta.DoltServerHost)
	}
	if host == "" {
		host = strings.TrimSpace(yamlCfg["host"])
	}
	if host == "" {
		host = "127.0.0.1"
	}

	socket := ""
	if allowAmbientEnv {
		socket = strings.TrimSpace(os.Getenv("BEADS_DOLT_SERVER_SOCKET"))
	}
	if socket == "" {
		socket = strings.TrimSpace(meta.DoltServerSocket)
	}

	port := 0
	if allowAmbientEnv {
		for _, k := range []string{"BEADS_DOLT_SERVER_PORT", "BEADS_DOLT_PORT"} {
			if raw := strings.TrimSpace(os.Getenv(k)); raw != "" {
				if p, err := strconv.Atoi(raw); err == nil && p > 0 {
					port = p
					break
				}
			}
		}
	}
	if port == 0 && beadsDir != "" {
		if b, err := os.ReadFile(filepath.Join(beadsDir, "dolt-server.port")); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				port = p
			}
		}
	}
	if port == 0 && meta.DoltServerPort > 0 {
		port = meta.DoltServerPort
	}
	if port == 0 && yamlCfg["port"] != "" {
		if p, err := strconv.Atoi(yamlCfg["port"]); err == nil && p > 0 {
			port = p
		}
	}
	if port == 0 {
		port = 3307
	}

	user := ""
	if allowAmbientEnv {
		user = strings.TrimSpace(os.Getenv("BEADS_DOLT_SERVER_USER"))
	}
	if user == "" {
		user = strings.TrimSpace(meta.DoltServerUser)
	}
	if user == "" {
		user = strings.TrimSpace(yamlCfg["user"])
	}
	if user == "" {
		user = "root"
	}

	db := ""
	if allowAmbientEnv {
		db = strings.TrimSpace(os.Getenv("BEADS_DOLT_SERVER_DATABASE"))
	}
	if db == "" {
		db = strings.TrimSpace(meta.DoltDatabase)
	}
	if db == "" {
		db = strings.TrimSpace(yamlCfg["database"])
	}
	if db == "" {
		db = "beads"
	}

	useTLS := meta.DoltServerTLS
	if allowAmbientEnv {
		if v, set := envBool("BEADS_DOLT_SERVER_TLS"); set {
			useTLS = v
		}
	}

	password := ""
	if allowAmbientEnv {
		password = os.Getenv("BEADS_DOLT_PASSWORD")
	}
	if password == "" {
		credPath := ""
		if allowAmbientEnv {
			credPath = strings.TrimSpace(os.Getenv("BEADS_CREDENTIALS_FILE"))
		}
		if credPath == "" {
			credPath = defaultBeadsCredentialsPath()
		}
		password = lookupBeadsCredentialsPassword(credPath, host, port)
	}

	return mysqlConnConfig{
		Host:     host,
		Port:     port,
		Socket:   socket,
		User:     user,
		Password: password,
		Database: db,
		TLS:      useTLS,
	}, true
}

type doltListFilter struct {
	statuses    []string
	labels      []string
	brief       bool
	closedAfter time.Time
}

func parseDoltListArgs(args []string) (doltListFilter, error) {
	var f doltListFilter
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--status":
			if i+1 >= len(args) {
				return f, errDoltUnsupported
			}
			i++
			for _, s := range strings.Split(args[i], ",") {
				if s = strings.TrimSpace(s); s != "" {
					f.statuses = append(f.statuses, s)
				}
			}
		case "--label", "-l":
			if i+1 >= len(args) {
				return f, errDoltUnsupported
			}
			i++
			for _, l := range strings.Split(args[i], ",") {
				if l = strings.TrimSpace(l); l != "" {
					f.labels = append(f.labels, l)
				}
			}
		case "--brief":
			f.brief = true
		case "--closed-after":
			if i+1 >= len(args) {
				return f, errDoltUnsupported
			}
			i++
			t, err := parseBeadsTimeFlag(args[i])
			if err != nil {
				return f, errDoltUnsupported
			}
			f.closedAfter = t
		default:
			return f, errDoltUnsupported
		}
	}
	return f, nil
}

func parseBeadsTimeFlag(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", raw)
}

func parseMySQLTime(f mysqlField) time.Time {
	if !f.valid || f.val == "" || strings.HasPrefix(f.val, "0000-00-00") {
		return time.Time{}
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02",
	} {
		if t, err := time.Parse(layout, f.val); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func parseBeadRow(row []mysqlField, brief bool) (Bead, error) {
	if len(row) < 12 {
		return Bead{}, fmt.Errorf("unexpected issue column count %d", len(row))
	}
	prio, _ := strconv.Atoi(row[6].val)
	b := Bead{
		ID:          row[0].val,
		Title:       row[1].val,
		CreatedAt:   parseMySQLTime(row[4]),
		Status:      row[5].val,
		Priority:    prio,
		Type:        row[7].val,
		Assignee:    row[8].val,
		UpdatedAt:   parseMySQLTime(row[9]),
		ClosedAt:    parseMySQLTime(row[10]),
		CloseReason: row[11].val,
	}
	if !brief {
		b.Notes = row[2].val
		b.Description = row[3].val
	}
	return b, nil
}

const doltIssueSelectCols = "id, title, notes, description, created_at, status, priority, issue_type, assignee, updated_at, closed_at, close_reason"
const doltIssueBriefCols = "id, title, '', '', created_at, status, priority, issue_type, assignee, updated_at, closed_at, close_reason"

func doltHydrateBeads(conn *mysqlConn, beads []Bead) error {
	if len(beads) == 0 {
		return nil
	}
	byID := make(map[string]int, len(beads))
	for i := range beads {
		byID[beads[i].ID] = i
	}
	const chunkSize = 400
	for start := 0; start < len(beads); start += chunkSize {
		end := min(start+chunkSize, len(beads))
		quoted := make([]string, 0, end-start)
		for i := start; i < end; i++ {
			quoted = append(quoted, sqlQuote(beads[i].ID))
		}
		inClause := strings.Join(quoted, ",")

		labelRows, err := conn.query("SELECT issue_id, label FROM labels WHERE issue_id IN (" + inClause + ") ORDER BY issue_id, label")
		if err != nil {
			return err
		}
		for _, r := range labelRows {
			if len(r) < 2 {
				continue
			}
			if idx, ok := byID[r[0].val]; ok && r[1].valid {
				beads[idx].Labels = append(beads[idx].Labels, r[1].val)
			}
		}

		depRows, err := conn.query("SELECT issue_id, type, COALESCE(depends_on_issue_id, depends_on_wisp_id, depends_on_external, '') FROM dependencies WHERE issue_id IN (" + inClause + ") ORDER BY issue_id, created_at, id")
		if err != nil {
			return err
		}
		for _, r := range depRows {
			if len(r) < 3 {
				continue
			}
			if idx, ok := byID[r[0].val]; ok && r[2].val != "" {
				dep := Dependency{DependsOn: r[2].val, Type: r[1].val}
				beads[idx].Dependencies = append(beads[idx].Dependencies, dep)
				if dep.Type == "parent-child" && beads[idx].Parent == "" {
					beads[idx].Parent = dep.DependsOn
				}
			}
		}
	}
	return nil
}

func doltQueryList(cfg mysqlConnConfig, args []string) ([]Bead, error) {
	filter, err := parseDoltListArgs(args)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	where := []string{
		"(ephemeral = 0 OR ephemeral IS NULL)",
		"(is_template = 0 OR is_template IS NULL)",
	}
	if len(filter.statuses) > 0 {
		quoted := make([]string, 0, len(filter.statuses))
		for _, s := range filter.statuses {
			quoted = append(quoted, sqlQuote(s))
		}
		where = append(where, "status IN ("+strings.Join(quoted, ",")+")")
	} else {
		where = append(where, "status NOT IN ('closed', 'tombstone')")
	}
	for _, lbl := range filter.labels {
		where = append(where, "EXISTS (SELECT 1 FROM labels l WHERE l.issue_id = issues.id AND l.label = "+sqlQuote(lbl)+")")
	}
	if !filter.closedAfter.IsZero() {
		where = append(where, "closed_at >= "+sqlQuote(filter.closedAfter.UTC().Format("2006-01-02 15:04:05")))
	}

	cols := doltIssueSelectCols
	if filter.brief {
		cols = doltIssueBriefCols
	}
	q := "SELECT " + cols + " FROM issues WHERE " + strings.Join(where, " AND ") + " ORDER BY priority ASC, created_at DESC, id ASC"
	rows, err := conn.query(q)
	if err != nil {
		return nil, err
	}
	beads := make([]Bead, 0, len(rows))
	for _, r := range rows {
		b, err := parseBeadRow(r, filter.brief)
		if err != nil {
			return nil, err
		}
		beads = append(beads, b)
	}
	if err := doltHydrateBeads(conn, beads); err != nil {
		return nil, err
	}
	return beads, nil
}

func doltQueryReady(cfg mysqlConnConfig, limit int) ([]Bead, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, cfg)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	q := "SELECT " + doltIssueSelectCols + " FROM ready_issues WHERE status = 'open' AND (is_template = 0 OR is_template IS NULL) AND (pinned = 0 OR pinned IS NULL) ORDER BY priority ASC, created_at ASC, id ASC"
	if limit > 0 {
		q += " LIMIT " + strconv.Itoa(limit)
	}
	rows, err := conn.query(q)
	if err != nil {
		return nil, err
	}
	beads := make([]Bead, 0, len(rows))
	for _, r := range rows {
		b, err := parseBeadRow(r, false)
		if err != nil {
			return nil, err
		}
		beads = append(beads, b)
	}
	if err := doltHydrateBeads(conn, beads); err != nil {
		return nil, err
	}
	return beads, nil
}

func doltQueryShow(cfg mysqlConnConfig, id string) (Bead, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, cfg)
	if err != nil {
		return Bead{}, false, err
	}
	defer conn.Close()

	rows, err := conn.query("SELECT " + doltIssueSelectCols + " FROM issues WHERE id = " + sqlQuote(id) + " LIMIT 1")
	if err != nil {
		return Bead{}, false, err
	}
	if len(rows) == 0 {
		return Bead{}, false, nil
	}
	b, err := parseBeadRow(rows[0], false)
	if err != nil {
		return Bead{}, false, err
	}
	slice := []Bead{b}
	if err := doltHydrateBeads(conn, slice); err != nil {
		return Bead{}, false, err
	}
	return slice[0], true, nil
}

func doltQueryRecall(cfg mysqlConnConfig, key string) (string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := dialMySQL(ctx, cfg)
	if err != nil {
		return "", false, err
	}
	defer conn.Close()

	rows, err := conn.query("SELECT value FROM config WHERE `key` = " + sqlQuote("kv.memory."+key) + " LIMIT 1")
	if err != nil {
		return "", false, err
	}
	if len(rows) == 0 || len(rows[0]) == 0 || !rows[0][0].valid {
		return "", false, nil
	}
	return rows[0][0].val, true, nil
}

// beadsServerConfig resolves server-mode Dolt SQL connection config for b.
// Returns ok=false for embedded mode so authority writers fail closed.
func beadsServerConfig(b Beads) (mysqlConnConfig, bool) {
	return resolveDoltServerConfig(b.resolvedDir(), b.dir == "")
}
