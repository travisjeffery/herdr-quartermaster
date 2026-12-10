package postgres

import (
	"context"
	"database/sql/driver"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

const (
	// DefaultQueryRowLimit is the default maximum row count returned by QueryRunner.
	DefaultQueryRowLimit = 200
	// MaxQueryRowLimit is the hard upper bound on rows returned by QueryRunner.
	MaxQueryRowLimit = 1000
	// DefaultQueryMaxBytes is the default serialized output byte cap (256 KiB).
	DefaultQueryMaxBytes = 256 * 1024
	// MaxQueryMaxBytes is the hard ceiling on serialized output bytes (256 KiB).
	MaxQueryMaxBytes = 256 * 1024
	// DefaultQueryTimeout matches qm_readonly's server-side statement_timeout.
	DefaultQueryTimeout = 5 * time.Second
	// MaxQueryTimeout caps client-side and transaction-local statement timeouts.
	MaxQueryTimeout = 5 * time.Second
	// MaxQuerySQLBytes caps input SQL text length accepted by QueryRunner.
	MaxQuerySQLBytes = 64 * 1024

	// QueryTruncatedRowLimit indicates a query hit the configured row cap.
	QueryTruncatedRowLimit = "row_limit"
	// QueryTruncatedByteLimit indicates serialized output hit the 256 KiB byte cap.
	QueryTruncatedByteLimit = "byte_limit"
)

var (
	// ErrQueryRoleViolation indicates an attempt to run read-only telemetry
	// queries using a role other than qm_readonly.
	ErrQueryRoleViolation = fmt.Errorf("%w: query requires role %s", store.ErrUnauthorized, RoleReadOnly)
	// ErrQueryNotReadOnly indicates the submitted SQL is not a single
	// permitted read-only query statement.
	ErrQueryNotReadOnly = fmt.Errorf("%w: only a single read-only SQL query is permitted", store.ErrReadOnly)
	// ErrQueryTimeout indicates the query exceeded statement_timeout or its context deadline.
	ErrQueryTimeout = fmt.Errorf("%w: query timed out", context.DeadlineExceeded)
)

// CuratedViews lists the canonical secret-safe views exposed in schema qm_views.
var CuratedViews = []string{
	"authority_summary_v",
	"distill_proposals_v",
	"events_v",
	"friction_v",
	"journal_v",
	"memories_v",
	"review_loops_v",
	"review_rounds_v",
	"runs_v",
	"source_health_v",
	"task_dependencies_v",
	"task_notes_v",
	"tasks_v",
	"verify_marks_v",
}

// QueryOptions controls row, output-byte, and timeout ceilings for QueryRunner.Query.
type QueryOptions struct {
	Limit    int
	MaxBytes int
	Timeout  time.Duration
}

// Normalize fills zero fields with defaults and enforces all hard ceilings.
func (o QueryOptions) Normalize() (QueryOptions, error) {
	if o.Limit == 0 {
		o.Limit = DefaultQueryRowLimit
	}
	if o.Limit < 1 || o.Limit > MaxQueryRowLimit {
		return QueryOptions{}, fmt.Errorf("%w: query limit %d must be between 1 and %d", store.ErrInvalidInput, o.Limit, MaxQueryRowLimit)
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = DefaultQueryMaxBytes
	}
	if o.MaxBytes < 1 || o.MaxBytes > MaxQueryMaxBytes {
		return QueryOptions{}, fmt.Errorf("%w: query max bytes %d must be between 1 and %d", store.ErrInvalidInput, o.MaxBytes, MaxQueryMaxBytes)
	}
	if o.Timeout == 0 {
		o.Timeout = DefaultQueryTimeout
	}
	if o.Timeout < time.Millisecond || o.Timeout > MaxQueryTimeout {
		return QueryOptions{}, fmt.Errorf("%w: query timeout %s must be between 1ms and %s", store.ErrInvalidInput, o.Timeout, MaxQueryTimeout)
	}
	return o, nil
}

// QueryResult holds one bounded read-only SQL query result.
type QueryResult struct {
	Columns         []string `json:"columns"`
	Rows            [][]any  `json:"rows"`
	RowCount        int      `json:"row_count"`
	Truncated       bool     `json:"truncated"`
	TruncatedReason string   `json:"truncated_reason,omitempty"`
	DurationMS      int64    `json:"duration_ms"`
}

// ViewColumn describes one column exposed by a curated view in qm_views.
type ViewColumn struct {
	Name     string `json:"name"`
	DataType string `json:"data_type"`
	Nullable bool   `json:"nullable"`
}

// ViewInfo describes one curated read-only view in qm_views.
type ViewInfo struct {
	Name    string       `json:"name"`
	Columns []ViewColumn `json:"columns"`
}

// OpenReadOnly opens a fail-closed PostgreSQL connection pool pinned strictly
// to role qm_readonly over the local Unix socket. Connection strings, TCP
// hosts, passwords, and privileged roles are refused.
func OpenReadOnly(ctx context.Context, cfg Config) (*DB, error) {
	if strings.TrimSpace(cfg.ConnString) != "" {
		return nil, fmt.Errorf("%w: read-only query connections do not accept connection strings", store.ErrInvalidInput)
	}
	if strings.TrimSpace(cfg.Host) != "" {
		return nil, fmt.Errorf("%w: read-only query connections require a local Unix socket, never TCP Host", store.ErrInvalidInput)
	}
	if strings.TrimSpace(cfg.SocketDir) == "" {
		return nil, fmt.Errorf("%w: read-only query connections require local Unix SocketDir", store.ErrInvalidInput)
	}
	if role := strings.TrimSpace(cfg.Role); role != "" && role != RoleReadOnly {
		return nil, fmt.Errorf("%w: refused role %q", ErrQueryRoleViolation, role)
	}
	if cfg.Password != "" {
		return nil, fmt.Errorf("%w: read-only local socket connections do not accept passwords", store.ErrInvalidInput)
	}

	roCfg := cfg
	roCfg.ConnString = ""
	roCfg.Host = ""
	roCfg.Role = RoleReadOnly
	roCfg.Password = ""
	roCfg.TLSConfig = nil
	// qm_readonly has zero privileges on qm_core.store_identity; ownership is
	// enforced via the database COMMENT marker instead.
	roCfg.RequireIdentityTable = false
	if roCfg.ApplicationName == "" {
		roCfg.ApplicationName = "quartermaster-query"
	}
	if roCfg.MaxConns <= 0 {
		roCfg.MaxConns = 2
	}

	db, err := Open(ctx, roCfg)
	if err != nil {
		return nil, err
	}
	if got := db.Durability().CurrentUser; got != RoleReadOnly {
		db.Close()
		return nil, fmt.Errorf("%w: server authenticated as %q", ErrQueryRoleViolation, got)
	}
	return db, nil
}

// QueryRunner executes bounded, single-statement read-only SQL queries against
// qm_views strictly as role qm_readonly.
type QueryRunner struct {
	db *DB
}

// NewQueryRunner wraps db after verifying it is connected as qm_readonly.
func NewQueryRunner(db *DB) (*QueryRunner, error) {
	if db == nil || db.Pool() == nil {
		return nil, fmt.Errorf("%w: postgres db is closed", store.ErrUnavailable)
	}
	if got := db.Durability().CurrentUser; got != RoleReadOnly {
		return nil, fmt.Errorf("%w: connection role is %q", ErrQueryRoleViolation, got)
	}
	return &QueryRunner{db: db}, nil
}

// Query runs one read-only SQL statement inside BEGIN READ ONLY with a bounded
// context deadline, transaction-local statement_timeout, row cap, and 256 KiB
// serialized output byte cap. The transaction is always rolled back.
func (r *QueryRunner) Query(ctx context.Context, rawSQL string, opts QueryOptions) (QueryResult, error) {
	if r == nil || r.db == nil || r.db.Pool() == nil {
		return QueryResult{}, fmt.Errorf("%w: query runner is closed", store.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return QueryResult{}, err
	}
	normOpts, err := opts.Normalize()
	if err != nil {
		return QueryResult{}, err
	}
	cleanSQL, useCursor, err := prepareReadOnlySQL(rawSQL)
	if err != nil {
		return QueryResult{}, err
	}

	start := time.Now()
	queryCtx, cancel := context.WithTimeout(ctx, normOpts.Timeout)
	defer cancel()

	pooled, err := r.db.Pool().Acquire(queryCtx)
	if err != nil {
		return QueryResult{}, mapQueryError(err, queryCtx)
	}
	tx, err := pooled.BeginTx(queryCtx, pgx.TxOptions{
		IsoLevel:       pgx.ReadCommitted,
		AccessMode:     pgx.ReadOnly,
		DeferrableMode: pgx.NotDeferrable,
	})
	if err != nil {
		pooled.Release()
		return QueryResult{}, mapQueryError(err, queryCtx)
	}
	defer func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cleanCancel()
		if rerr := tx.Rollback(cleanCtx); rerr != nil && !errors.Is(rerr, pgx.ErrTxClosed) {
			_ = pooled.Conn().Close(cleanCtx)
			pooled.Release()
			return
		}
		// Reset any session-level GUC changes (e.g. set_config(..., false)) back
		// to qm_readonly role defaults; close the connection if reset fails.
		if _, rerr := pooled.Conn().Exec(cleanCtx, `RESET ALL`); rerr != nil {
			_ = pooled.Conn().Close(cleanCtx)
		}
		pooled.Release()
	}()

	if err := enforceReadOnlyTxGuardrails(queryCtx, tx, normOpts.Timeout); err != nil {
		return QueryResult{}, err
	}

	var rows pgx.Rows
	if useCursor {
		if _, err := tx.Exec(queryCtx, "DECLARE _qm_q NO SCROLL CURSOR FOR "+cleanSQL, pgx.QueryExecModeExec); err != nil {
			return QueryResult{}, mapQueryError(err, queryCtx)
		}
		fetchSQL := fmt.Sprintf("FETCH FORWARD %d FROM _qm_q", normOpts.Limit+1)
		rows, err = tx.Query(queryCtx, fetchSQL, pgx.QueryExecModeExec)
	} else {
		rows, err = tx.Query(queryCtx, cleanSQL, pgx.QueryExecModeExec)
	}
	if err != nil {
		return QueryResult{}, mapQueryError(err, queryCtx)
	}
	defer rows.Close()

	fds := rows.FieldDescriptions()
	columns := make([]string, len(fds))
	for i, fd := range fds {
		columns[i] = string(fd.Name)
	}

	// Reserve conservative JSON envelope overhead so the serialized QueryResult
	// never exceeds normOpts.MaxBytes.
	baseShell, err := json.Marshal(QueryResult{
		Columns:         columns,
		Rows:            [][]any{},
		RowCount:        MaxQueryRowLimit,
		Truncated:       true,
		TruncatedReason: QueryTruncatedByteLimit,
		DurationMS:      99999999,
	})
	if err != nil {
		return QueryResult{}, fmt.Errorf("measure query result envelope: %w", err)
	}
	if len(baseShell) > normOpts.MaxBytes {
		return QueryResult{}, fmt.Errorf("%w: query column headers (%d bytes) exceed output cap (%d bytes)", store.ErrInvalidInput, len(baseShell), normOpts.MaxBytes)
	}

	outRows := make([][]any, 0, min(normOpts.Limit, 64))
	usedBytes := len(baseShell)
	truncated := false
	truncatedReason := ""
	stoppedEarly := false

	for rows.Next() {
		if len(outRows) >= normOpts.Limit {
			truncated = true
			truncatedReason = QueryTruncatedRowLimit
			stoppedEarly = true
			break
		}
		vals, verr := rows.Values()
		if verr != nil {
			return QueryResult{}, mapQueryError(verr, queryCtx)
		}
		row := make([]any, len(vals))
		for i, v := range vals {
			row[i] = normalizePGValue(fds[i], v)
		}
		encodedRow, merr := json.Marshal(row)
		if merr != nil {
			return QueryResult{}, fmt.Errorf("encode query row: %w", merr)
		}
		rowCost := len(encodedRow)
		if len(outRows) > 0 {
			rowCost++ // JSON array comma separator
		}
		if usedBytes+rowCost > normOpts.MaxBytes {
			truncated = true
			truncatedReason = QueryTruncatedByteLimit
			stoppedEarly = true
			break
		}
		outRows = append(outRows, row)
		usedBytes += rowCost
	}

	rows.Close()
	if rerr := rows.Err(); rerr != nil {
		if !stoppedEarly || !errors.Is(rerr, context.Canceled) {
			return QueryResult{}, mapQueryError(rerr, queryCtx)
		}
	}

	return QueryResult{
		Columns:         columns,
		Rows:            outRows,
		RowCount:        len(outRows),
		Truncated:       truncated,
		TruncatedReason: truncatedReason,
		DurationMS:      time.Since(start).Milliseconds(),
	}, nil
}

// ListViews returns every curated view in schema qm_views and its columns,
// queried strictly as qm_readonly inside BEGIN READ ONLY.
func (r *QueryRunner) ListViews(ctx context.Context) ([]ViewInfo, error) {
	if r == nil || r.db == nil || r.db.Pool() == nil {
		return nil, fmt.Errorf("%w: query runner is closed", store.ErrUnavailable)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	queryCtx, cancel := context.WithTimeout(ctx, DefaultQueryTimeout)
	defer cancel()

	tx, err := r.db.Pool().BeginTx(queryCtx, pgx.TxOptions{
		IsoLevel:       pgx.ReadCommitted,
		AccessMode:     pgx.ReadOnly,
		DeferrableMode: pgx.NotDeferrable,
	})
	if err != nil {
		return nil, mapQueryError(err, queryCtx)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if err := enforceReadOnlyTxGuardrails(queryCtx, tx, DefaultQueryTimeout); err != nil {
		return nil, err
	}

	rows, err := tx.Query(queryCtx, `
		SELECT c.relname,
		       a.attname,
		       pg_catalog.format_type(a.atttypid, a.atttypmod) AS data_type,
		       NOT a.attnotnull AS nullable
		FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		JOIN pg_catalog.pg_attribute a ON a.attrelid = c.oid
		WHERE n.nspname = 'qm_views'
		  AND c.relkind = 'v'
		  AND a.attnum > 0
		  AND NOT a.attisdropped
		ORDER BY c.relname ASC, a.attnum ASC
	`, pgx.QueryExecModeExec)
	if err != nil {
		return nil, mapQueryError(err, queryCtx)
	}
	defer rows.Close()

	var out []ViewInfo
	idx := map[string]int{}
	for rows.Next() {
		var viewName, colName, dataType string
		var nullable bool
		if err := rows.Scan(&viewName, &colName, &dataType, &nullable); err != nil {
			return nil, mapQueryError(err, queryCtx)
		}
		pos, ok := idx[viewName]
		if !ok {
			pos = len(out)
			idx[viewName] = pos
			out = append(out, ViewInfo{Name: viewName})
		}
		out[pos].Columns = append(out[pos].Columns, ViewColumn{
			Name:     colName,
			DataType: dataType,
			Nullable: nullable,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, mapQueryError(err, queryCtx)
	}
	return out, nil
}

// enforceReadOnlyTxGuardrails pins transaction-local search_path, timeouts, and
// work_mem, verifies current_user == qm_readonly and transaction_read_only == on,
// and starts the transaction snapshot so subsequent user SQL cannot alter
// transaction isolation or read/write mode.
func enforceReadOnlyTxGuardrails(ctx context.Context, tx pgx.Tx, timeout time.Duration) error {
	timeoutMS := max(int(timeout.Milliseconds()), 1)
	timeoutArg := strconv.Itoa(timeoutMS) + "ms"
	var currentUser, txReadOnly, searchPath, stmtTimeout, lockTimeout, workMem string
	err := tx.QueryRow(ctx, `
		SELECT current_user,
		       current_setting('transaction_read_only'),
		       pg_catalog.set_config('search_path', 'qm_views, pg_catalog', true),
		       pg_catalog.set_config('statement_timeout', $1, true),
		       pg_catalog.set_config('lock_timeout', '1s', true),
		       pg_catalog.set_config('work_mem', '8MB', true)
	`, timeoutArg).Scan(
		&currentUser,
		&txReadOnly,
		&searchPath,
		&stmtTimeout,
		&lockTimeout,
		&workMem,
	)
	if err != nil {
		return mapQueryError(err, ctx)
	}
	if currentUser != RoleReadOnly {
		return fmt.Errorf("%w: active transaction user is %q", ErrQueryRoleViolation, currentUser)
	}
	if txReadOnly != "on" {
		return fmt.Errorf("%w: transaction_read_only is %q (require \"on\")", store.ErrReadOnly, txReadOnly)
	}
	return nil
}

func mapQueryError(err error, queryCtx context.Context) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.DeadlineExceeded) || (queryCtx != nil && errors.Is(queryCtx.Err(), context.DeadlineExceeded)) {
		return fmt.Errorf("%w: %v", ErrQueryTimeout, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "57014": // query_canceled (including statement_timeout)
			return fmt.Errorf("%w: %s", ErrQueryTimeout, pgErr.Message)
		case "25006": // read_only_sql_transaction
			return fmt.Errorf("%w: %s", store.ErrReadOnly, pgErr.Message)
		case "0A000": // feature_not_supported (e.g. data-modifying CTE in cursor / FOR UPDATE in read-only tx)
			msg := strings.ToLower(pgErr.Message)
			if strings.Contains(msg, "data-modifying") || strings.Contains(msg, "read-only") {
				return fmt.Errorf("%w: %s", store.ErrReadOnly, pgErr.Message)
			}
		case "42501": // insufficient_privilege
			return fmt.Errorf("%w: %s", store.ErrUnauthorized, pgErr.Message)
		}
	}
	return err
}

// prepareReadOnlySQL validates that raw is a single read-only SQL statement
// (SELECT, WITH, VALUES, TABLE, or EXPLAIN), rejects NUL bytes, oversized SQL,
// and multiple statements, and strips an optional trailing semicolon.
func prepareReadOnlySQL(raw string) (string, bool, error) {
	if strings.ContainsRune(raw, 0) {
		return "", false, fmt.Errorf("%w: query contains NUL byte", store.ErrInvalidInput)
	}
	if len(raw) > MaxQuerySQLBytes {
		return "", false, fmt.Errorf("%w: query length %d exceeds max %d bytes", store.ErrInvalidInput, len(raw), MaxQuerySQLBytes)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false, fmt.Errorf("%w: SQL query is required", store.ErrInvalidInput)
	}

	// Lex top-level tokens to reject multi-statement SQL and inspect the
	// leading keyword outside quotes and comments.
	firstKW, clean, err := scanSingleReadOnlyStatement(trimmed)
	if err != nil {
		return "", false, err
	}
	switch firstKW {
	case "SELECT", "WITH", "VALUES", "TABLE":
		return clean, true, nil
	case "EXPLAIN":
		return clean, false, nil
	default:
		return "", false, fmt.Errorf("%w: statement starting with %q is forbidden", ErrQueryNotReadOnly, firstKW)
	}
}

// scanSingleReadOnlyStatement walks PostgreSQL lexical constructs (single and
// double quotes, dollar-quoted strings, -- line comments, nested /* */ block
// comments), enforces at most one optional trailing semicolon, and returns the
// first non-parenthesis SQL keyword in uppercase along with the statement
// without its trailing semicolon.
func scanSingleReadOnlyStatement(s string) (string, string, error) {
	var (
		n            = len(s)
		i            = 0
		firstKW      = ""
		sawSemiAt    = -1
		hasCodeAfter = false
	)

	for i < n {
		c := s[i]
		// Skip whitespace.
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v' {
			i++
			continue
		}
		// Line comment: -- ...\n
		if c == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// Nested block comment: /* ... */
		if c == '/' && i+1 < n && s[i+1] == '*' {
			depth := 1
			i += 2
			for i < n && depth > 0 {
				if s[i] == '/' && i+1 < n && s[i+1] == '*' {
					depth++
					i += 2
					continue
				}
				if s[i] == '*' && i+1 < n && s[i+1] == '/' {
					depth--
					i += 2
					continue
				}
				i++
			}
			if depth != 0 {
				return "", "", fmt.Errorf("%w: unterminated block comment", store.ErrInvalidInput)
			}
			continue
		}

		if sawSemiAt >= 0 {
			hasCodeAfter = true
			break
		}

		// Semicolon terminates statement.
		if c == ';' {
			sawSemiAt = i
			i++
			continue
		}

		// Single-quoted string (including E'...' escape strings).
		if c == '\'' || ((c == 'e' || c == 'E') && i+1 < n && s[i+1] == '\'') {
			isEscape := c != '\''
			if isEscape {
				i++ // skip E
			}
			i++ // skip opening '
			closed := false
			for i < n {
				if isEscape && s[i] == '\\' {
					i += 2
					continue
				}
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", "", fmt.Errorf("%w: unterminated string literal", store.ErrInvalidInput)
			}
			if firstKW == "" {
				firstKW = "<literal>"
			}
			continue
		}

		// Double-quoted identifier.
		if c == '"' {
			i++
			closed := false
			for i < n {
				if s[i] == '"' {
					if i+1 < n && s[i+1] == '"' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return "", "", fmt.Errorf("%w: unterminated quoted identifier", store.ErrInvalidInput)
			}
			if firstKW == "" {
				firstKW = "<identifier>"
			}
			continue
		}

		// Dollar-quoted string ($tag$...$tag$).
		if c == '$' {
			if tag, ok := matchDollarQuoteTag(s[i:]); ok {
				i += len(tag)
				endIdx := strings.Index(s[i:], tag)
				if endIdx < 0 {
					return "", "", fmt.Errorf("%w: unterminated dollar-quoted string", store.ErrInvalidInput)
				}
				i += endIdx + len(tag)
				if firstKW == "" {
					firstKW = "<literal>"
				}
				continue
			}
		}

		// Leading parentheses around parenthesized SELECT/VALUES/TABLE.
		if c == '(' && firstKW == "" {
			i++
			continue
		}

		// Word / keyword token.
		if isSQLIdentStart(c) {
			start := i
			i++
			for i < n && isSQLIdentPart(s[i]) {
				i++
			}
			if firstKW == "" {
				firstKW = strings.ToUpper(s[start:i])
			}
			continue
		}

		if firstKW == "" {
			firstKW = string(c)
		}
		i++
	}

	if hasCodeAfter {
		return "", "", fmt.Errorf("%w: multiple SQL statements are not allowed", ErrQueryNotReadOnly)
	}
	if firstKW == "" {
		return "", "", fmt.Errorf("%w: SQL query is empty", store.ErrInvalidInput)
	}
	clean := s
	if sawSemiAt >= 0 {
		clean = strings.TrimSpace(s[:sawSemiAt])
	}
	if clean == "" {
		return "", "", fmt.Errorf("%w: SQL query is empty", store.ErrInvalidInput)
	}
	return firstKW, clean, nil
}

func matchDollarQuoteTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '$' {
		return "", false
	}
	if s[1] == '$' {
		return "$$", true
	}
	if !isSQLIdentStart(s[1]) {
		return "", false
	}
	for i := 2; i < len(s); i++ {
		if s[i] == '$' {
			return s[:i+1], true
		}
		if !isSQLIdentPart(s[i]) {
			return "", false
		}
	}
	return "", false
}

func isSQLIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9')
}

// normalizePGValue converts pgx decoded values into clean, JSON-marshalable Go
// values (avoiding struct dumps for Numeric/Interval/UUID and NaN/Inf JSON errors).
func normalizePGValue(fd pgconn.FieldDescription, val any) any {
	if val == nil {
		return nil
	}
	switch v := val.(type) {
	case bool, string:
		return v
	case int8:
		return int64(v)
	case int16:
		return int64(v)
	case int32:
		return int64(v)
	case int64:
		return v
	case uint8:
		return uint64(v)
	case uint16:
		return uint64(v)
	case uint32:
		return uint64(v)
	case uint64:
		return v
	case float32:
		return normalizeFloat(float64(v))
	case float64:
		return normalizeFloat(v)
	case time.Time:
		if fd.DataTypeOID == pgtype.DateOID {
			return v.UTC().Format("2006-01-02")
		}
		return v.UTC().Format(time.RFC3339Nano)
	case pgtype.Numeric:
		if !v.Valid {
			return nil
		}
		if v.NaN {
			return "NaN"
		}
		if v.InfinityModifier == pgtype.Infinity {
			return "Infinity"
		}
		if v.InfinityModifier == pgtype.NegativeInfinity {
			return "-Infinity"
		}
		dv, err := v.Value()
		if err != nil || dv == nil {
			return nil
		}
		if s, ok := dv.(string); ok {
			return json.Number(s)
		}
		return fmt.Sprint(dv)
	case pgtype.Interval:
		if !v.Valid {
			return nil
		}
		dv, err := v.Value()
		if err != nil || dv == nil {
			return nil
		}
		return fmt.Sprint(dv)
	case pgtype.Time:
		if !v.Valid {
			return nil
		}
		us := v.Microseconds
		h := us / 3_600_000_000
		us %= 3_600_000_000
		m := us / 60_000_000
		us %= 60_000_000
		sec := us / 1_000_000
		frac := us % 1_000_000
		if frac == 0 {
			return fmt.Sprintf("%02d:%02d:%02d", h, m, sec)
		}
		return fmt.Sprintf("%02d:%02d:%02d.%06d", h, m, sec, frac)
	case [16]byte:
		if fd.DataTypeOID == pgtype.UUIDOID {
			return formatUUID(v)
		}
		return `\x` + hex.EncodeToString(v[:])
	case []byte:
		if fd.DataTypeOID == pgtype.ByteaOID {
			return `\x` + hex.EncodeToString(v)
		}
		return string(v)
	case netip.Addr:
		return v.String()
	case netip.Prefix:
		return v.String()
	case []any:
		out := make([]any, len(v))
		for i, elem := range v {
			out[i] = normalizePGValue(pgconn.FieldDescription{}, elem)
		}
		return out
	case []string:
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, elem := range v {
			out[k] = normalizePGValue(pgconn.FieldDescription{}, elem)
		}
		return out
	case driver.Valuer:
		dv, err := v.Value()
		if err != nil {
			return fmt.Sprint(v)
		}
		if dv == nil {
			return nil
		}
		return normalizePGValue(pgconn.FieldDescription{}, dv)
	default:
		s := fmt.Sprint(v)
		return strings.Map(func(r rune) rune {
			if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
				return -1
			}
			return r
		}, s)
	}
}

func normalizeFloat(f float64) any {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	default:
		return f
	}
}

func formatUUID(b [16]byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}
