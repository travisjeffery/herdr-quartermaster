package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
	"github.com/travisjeffery/herdr-quartermaster/internal/store/postgres"
)

// `quartermaster query` runs bounded, read-only SQL queries against the curated
// secret-safe qm_views.* surface strictly as PostgreSQL role qm_readonly over
// the local Unix socket (never accepting connection strings or privileged roles).
// Registered via cmdregistry.go with zero edits to main.go.

func init() {
	registerCommand(registeredCommand{
		Name:  "query",
		Usage: "<sql> [--format table|json|csv|tsv] [--limit N] [--timeout D] [--views]   query secret-safe qm_views as qm_readonly (quartermaster query help)",
		Run:   func(env commandEnv, args []string) error { return queryCmd(liveQueryEnv(env), args) },
	})
}

const queryUsage = `usage:
  quartermaster query <sql> [--format table|json|csv|tsv] [--json] [--limit N] [--timeout D]
  quartermaster query --file <path|-> [--format table|json|csv|tsv] [--json] [--limit N] [--timeout D]
  quartermaster query --views [--format table|json|csv|tsv] [--json]

Run bounded, read-only SQL queries against Quartermaster's secret-safe qm_views.*
views as the least-privilege qm_readonly PostgreSQL role over the local Unix socket.

Options:
  --format FMT   output format: table (default), json, csv, or tsv
  --json         shorthand for --format json
  --limit N      maximum rows returned (default 200, max 1000)
  --timeout D    statement and client deadline (default 5s, max 5s)
  --file, -f P   read SQL query from file path (or "-" for stdin)
  --views        list available curated qm_views.* views and columns

Guardrails:
  - Always connects as qm_readonly over the local Unix socket (never accepts DSNs or roles).
  - Executes a single read-only query inside BEGIN READ ONLY with statement_timeout <= 5s.
  - Enforces a 256 KiB serialized output byte cap in addition to --limit.
  - For interactive exploration, run: psql "service=qm-readonly" (with PGSERVICEFILE pointing to pg_service.conf).
`

type queryExecutor interface {
	Query(ctx context.Context, rawSQL string, opts postgres.QueryOptions) (postgres.QueryResult, error)
	ListViews(ctx context.Context) ([]postgres.ViewInfo, error)
}

type queryEnv struct {
	Ctx      context.Context
	Getenv   func(string) string
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
	MaxBytes int
	Open     func(ctx context.Context) (queryExecutor, func(), error)
}

func liveQueryEnv(env commandEnv) queryEnv {
	getenv := env.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	return queryEnv{
		Ctx:      context.Background(),
		Getenv:   getenv,
		Stdin:    env.Stdin,
		Stdout:   env.Stdout,
		Stderr:   env.Stderr,
		MaxBytes: postgres.DefaultQueryMaxBytes,
		Open: func(ctx context.Context) (queryExecutor, func(), error) {
			return openReadOnlyQueryRunner(ctx, getenv)
		},
	}
}

func (e queryEnv) withDefaults() queryEnv {
	if e.Ctx == nil {
		e.Ctx = context.Background()
	}
	if e.Getenv == nil {
		e.Getenv = os.Getenv
	}
	if e.Stdin == nil {
		e.Stdin = os.Stdin
	}
	if e.Stdout == nil {
		e.Stdout = os.Stdout
	}
	if e.Stderr == nil {
		e.Stderr = os.Stderr
	}
	if e.MaxBytes <= 0 || e.MaxBytes > postgres.MaxQueryMaxBytes {
		e.MaxBytes = postgres.DefaultQueryMaxBytes
	}
	if e.Open == nil {
		getenv := e.Getenv
		e.Open = func(ctx context.Context) (queryExecutor, func(), error) {
			return openReadOnlyQueryRunner(ctx, getenv)
		}
	}
	return e
}

// openReadOnlyQueryRunner opens the local managed Postgres cluster strictly as
// role qm_readonly over its Unix socket with the installation ownership marker enforced.
func openReadOnlyQueryRunner(ctx context.Context, getenv func(string) string) (queryExecutor, func(), error) {
	p := defaultPlatform
	p.getenv = getenv
	paths, err := resolveStorePathsOn(p, storePathFlags{
		database: storeDefaultDatabase,
		port:     storeDefaultPort,
	}, 0)
	if err != nil {
		return nil, nil, err
	}
	meta, ok, err := loadStoreClusterMeta(paths.ClusterMetaPath())
	if err != nil {
		return nil, nil, err
	}
	if !ok || strings.TrimSpace(meta.InstallationID) == "" {
		return nil, nil, fmt.Errorf("%w: no Postgres store at %s (run `quartermaster store init`)", store.ErrUnavailable, filepath.Dir(paths.ClusterMetaPath()))
	}
	database := paths.Database
	if strings.TrimSpace(meta.Database) != "" {
		database = meta.Database
	}
	db, err := postgres.OpenReadOnly(ctx, postgres.Config{
		SocketDir:              paths.SocketDir,
		Port:                   paths.Port,
		Database:               database,
		ExpectedInstallationID: meta.InstallationID,
		ApplicationName:        "quartermaster-query",
		MaxConns:               2,
	})
	if err != nil {
		return nil, nil, err
	}
	runner, err := postgres.NewQueryRunner(db)
	if err != nil {
		db.Close()
		return nil, nil, err
	}
	return runner, db.Close, nil
}

func queryCmd(e queryEnv, args []string) error {
	e = e.withDefaults()
	if len(args) == 0 {
		return errors.New(strings.TrimSpace(queryUsage))
	}
	if args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprint(e.Stdout, queryUsage)
		return err
	}

	fs := flag.NewFlagSet("query", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	formatFlag := fs.String("format", "", "output format: table, json, csv, or tsv")
	jsonFlag := fs.Bool("json", false, "emit JSON output (shorthand for --format json)")
	limitFlag := fs.Int("limit", postgres.DefaultQueryRowLimit, "maximum rows returned (1-1000)")
	timeoutFlag := fs.Duration("timeout", postgres.DefaultQueryTimeout, "query timeout (max 5s)")
	fileFlag := fs.String("file", "", "read SQL from file path (or - for stdin)")
	fileShort := fs.String("f", "", "shorthand for --file")
	viewsFlag := fs.Bool("views", false, "list curated qm_views.* views and columns")

	pos, err := parseQueryInterspersed(fs, args)
	if errors.Is(err, flag.ErrHelp) {
		_, herr := fmt.Fprint(e.Stdout, queryUsage)
		return herr
	}
	if err != nil {
		return err
	}

	format, err := resolveQueryFormat(*formatFlag, *jsonFlag)
	if err != nil {
		return err
	}

	sqlFile := strings.TrimSpace(*fileFlag)
	shortFile := strings.TrimSpace(*fileShort)
	if sqlFile != "" && shortFile != "" && sqlFile != shortFile {
		return errors.New("pass either --file or -f, not conflicting values")
	}
	if sqlFile == "" {
		sqlFile = shortFile
	}

	if *viewsFlag {
		if len(pos) > 0 || sqlFile != "" {
			return errors.New("--views cannot be combined with SQL input or --file")
		}
		exec, closeFn, err := e.Open(e.Ctx)
		if err != nil {
			return err
		}
		if closeFn != nil {
			defer closeFn()
		}
		views, err := exec.ListViews(e.Ctx)
		if err != nil {
			return err
		}
		out, err := formatViewsOutput(views, format, e.MaxBytes)
		if err != nil {
			return err
		}
		_, err = e.Stdout.Write(out)
		return err
	}

	if *limitFlag < 1 || *limitFlag > postgres.MaxQueryRowLimit {
		return fmt.Errorf("%w: --limit %d must be between 1 and %d", store.ErrInvalidInput, *limitFlag, postgres.MaxQueryRowLimit)
	}
	if *timeoutFlag < time.Millisecond || *timeoutFlag > postgres.MaxQueryTimeout {
		return fmt.Errorf("%w: --timeout %s must be between 1ms and %s", store.ErrInvalidInput, *timeoutFlag, postgres.MaxQueryTimeout)
	}

	opts, err := (postgres.QueryOptions{
		Limit:    *limitFlag,
		MaxBytes: e.MaxBytes,
		Timeout:  *timeoutFlag,
	}).Normalize()
	if err != nil {
		return err
	}

	rawSQL, err := resolveQuerySQL(pos, sqlFile, e.Stdin)
	if err != nil {
		return err
	}

	exec, closeFn, err := e.Open(e.Ctx)
	if err != nil {
		return err
	}
	if closeFn != nil {
		defer closeFn()
	}

	res, err := exec.Query(e.Ctx, rawSQL, opts)
	if err != nil {
		return err
	}

	out, finalRes, err := formatQueryOutput(res, format, e.MaxBytes)
	if err != nil {
		return err
	}
	if _, err := e.Stdout.Write(out); err != nil {
		return err
	}
	if finalRes.Truncated && (format == "csv" || format == "tsv") {
		_, _ = fmt.Fprintf(e.Stderr, "quartermaster query: output truncated (%s: showing %d rows)\n", finalRes.TruncatedReason, finalRes.RowCount)
	}
	return nil
}

// parseQueryInterspersed parses flags anywhere in args (so `query "SELECT ..." --format json`
// works), stopping flag parsing after an explicit "--" separator.
func parseQueryInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for len(args) > 0 {
		if args[0] == "--" {
			pos = append(pos, args[1:]...)
			break
		}
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rem := fs.Args()
		if len(rem) == 0 {
			break
		}
		// Check whether fs.Parse stopped because it consumed a "--" terminator.
		consumed := len(args) - len(rem)
		if consumed > 0 && args[consumed-1] == "--" {
			pos = append(pos, rem...)
			break
		}
		pos = append(pos, rem[0])
		args = rem[1:]
	}
	return pos, nil
}

func resolveQueryFormat(raw string, jsonFlag bool) (string, error) {
	fmtName := strings.ToLower(strings.TrimSpace(raw))
	if jsonFlag {
		if fmtName != "" && fmtName != "json" {
			return "", fmt.Errorf("--json conflicts with --format %q", raw)
		}
		return "json", nil
	}
	if fmtName == "" {
		return "table", nil
	}
	switch fmtName {
	case "table", "json", "csv", "tsv":
		return fmtName, nil
	default:
		return "", fmt.Errorf("invalid --format %q (want table, json, csv, or tsv)", raw)
	}
}

func resolveQuerySQL(pos []string, sqlFile string, stdin io.Reader) (string, error) {
	if sqlFile != "" && len(pos) > 0 {
		return "", errors.New("pass either inline SQL or --file, not both")
	}
	if sqlFile != "" {
		return readBoundedSQLSource(sqlFile, stdin)
	}
	if len(pos) == 0 {
		return "", errors.New(strings.TrimSpace(queryUsage))
	}
	if len(pos) > 1 {
		return "", errors.New("expected a single SQL query argument (quote the full SQL string)")
	}
	if pos[0] == "-" {
		return readBoundedSQLSource("-", stdin)
	}
	return pos[0], nil
}

func readBoundedSQLSource(path string, stdin io.Reader) (string, error) {
	var r io.Reader
	if path == "-" {
		r = stdin
	} else {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("open SQL file %s: %w", path, err)
		}
		defer f.Close()
		r = f
	}
	raw, err := io.ReadAll(io.LimitReader(r, postgres.MaxQuerySQLBytes+1))
	if err != nil {
		return "", fmt.Errorf("read SQL input: %w", err)
	}
	if len(raw) > postgres.MaxQuerySQLBytes {
		return "", fmt.Errorf("%w: SQL input exceeds %d bytes", store.ErrInvalidInput, postgres.MaxQuerySQLBytes)
	}
	return string(raw), nil
}

func formatQueryOutput(res postgres.QueryResult, format string, maxBytes int) ([]byte, postgres.QueryResult, error) {
	if res.Columns == nil {
		res.Columns = []string{}
	}
	if res.Rows == nil {
		res.Rows = [][]any{}
	}
	res.RowCount = len(res.Rows)

	switch format {
	case "json":
		return formatQueryJSON(res, maxBytes)
	case "table":
		return formatQueryTable(res, maxBytes)
	case "csv":
		return formatQueryCSV(res, maxBytes)
	case "tsv":
		return formatQueryTSV(res, maxBytes)
	default:
		return nil, res, fmt.Errorf("unsupported format %q", format)
	}
}

func formatQueryJSON(res postgres.QueryResult, maxBytes int) ([]byte, postgres.QueryResult, error) {
	cur := res
	for {
		cur.RowCount = len(cur.Rows)
		b, err := json.Marshal(cur)
		if err != nil {
			return nil, cur, err
		}
		b = append(b, '\n')
		if len(b) <= maxBytes {
			return b, cur, nil
		}
		if len(cur.Rows) == 0 {
			return nil, cur, fmt.Errorf("%w: JSON header exceeds %d byte output cap", store.ErrInvalidInput, maxBytes)
		}
		// Drop trailing rows proportionally until output fits within maxBytes.
		drop := max(len(cur.Rows)/2, 1)
		if len(cur.Rows) <= 4 {
			drop = 1
		}
		cur.Rows = cur.Rows[:len(cur.Rows)-drop]
		cur.Truncated = true
		cur.TruncatedReason = postgres.QueryTruncatedByteLimit
	}
}

func formatQueryTable(res postgres.QueryResult, maxBytes int) ([]byte, postgres.QueryResult, error) {
	render := func(r postgres.QueryResult) ([]byte, error) {
		var buf bytes.Buffer
		if len(r.Columns) > 0 {
			tw := tabwriter.NewWriter(&buf, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, strings.Join(r.Columns, "\t"))
			for _, row := range r.Rows {
				cells := make([]string, len(r.Columns))
				for i := range r.Columns {
					if i < len(row) {
						cells[i] = formatSingleLineCell(row[i])
					} else {
						cells[i] = "NULL"
					}
				}
				fmt.Fprintln(tw, strings.Join(cells, "\t"))
			}
			if err := tw.Flush(); err != nil {
				return nil, err
			}
		}
		if r.Truncated {
			fmt.Fprintf(&buf, "(%d rows, truncated: %s)\n", len(r.Rows), r.TruncatedReason)
		} else if len(r.Rows) == 1 {
			fmt.Fprintln(&buf, "(1 row)")
		} else {
			fmt.Fprintf(&buf, "(%d rows)\n", len(r.Rows))
		}
		return buf.Bytes(), nil
	}

	cur := res
	out, err := render(cur)
	if err != nil {
		return nil, cur, err
	}
	if len(out) <= maxBytes {
		return out, cur, nil
	}

	// Binary search the maximum row prefix whose rendered table fits in maxBytes.
	lo, hi := 0, len(res.Rows)
	best := postgres.QueryResult{
		Columns:         res.Columns,
		Rows:            [][]any{},
		RowCount:        0,
		Truncated:       true,
		TruncatedReason: postgres.QueryTruncatedByteLimit,
		DurationMS:      res.DurationMS,
	}
	bestOut, err := render(best)
	if err != nil {
		return nil, best, err
	}
	if len(bestOut) > maxBytes {
		return nil, best, fmt.Errorf("%w: table header exceeds %d byte output cap", store.ErrInvalidInput, maxBytes)
	}
	for lo < hi {
		mid := (lo + hi + 1) / 2
		cand := best
		cand.Rows = res.Rows[:mid]
		cand.RowCount = mid
		candOut, rerr := render(cand)
		if rerr != nil {
			return nil, cand, rerr
		}
		if len(candOut) <= maxBytes {
			lo = mid
			best = cand
			bestOut = candOut
		} else {
			hi = mid - 1
		}
	}
	return bestOut, best, nil
}

func formatQueryCSV(res postgres.QueryResult, maxBytes int) ([]byte, postgres.QueryResult, error) {
	var buf bytes.Buffer
	cw := csv.NewWriter(&buf)
	if len(res.Columns) > 0 {
		if err := cw.Write(res.Columns); err != nil {
			return nil, res, err
		}
		cw.Flush()
		if err := cw.Error(); err != nil {
			return nil, res, err
		}
		if buf.Len() > maxBytes {
			return nil, res, fmt.Errorf("%w: CSV header exceeds %d byte output cap", store.ErrInvalidInput, maxBytes)
		}
	}

	cur := res
	kept := 0
	for _, row := range res.Rows {
		rec := make([]string, len(res.Columns))
		for i := range res.Columns {
			if i < len(row) {
				rec[i] = formatRawCell(row[i])
			}
		}
		var line bytes.Buffer
		lw := csv.NewWriter(&line)
		if err := lw.Write(rec); err != nil {
			return nil, cur, err
		}
		lw.Flush()
		if err := lw.Error(); err != nil {
			return nil, cur, err
		}
		if buf.Len()+line.Len() > maxBytes {
			cur.Rows = res.Rows[:kept]
			cur.RowCount = kept
			cur.Truncated = true
			cur.TruncatedReason = postgres.QueryTruncatedByteLimit
			return buf.Bytes(), cur, nil
		}
		buf.Write(line.Bytes())
		kept++
	}
	cur.RowCount = kept
	return buf.Bytes(), cur, nil
}

func formatQueryTSV(res postgres.QueryResult, maxBytes int) ([]byte, postgres.QueryResult, error) {
	var buf bytes.Buffer
	if len(res.Columns) > 0 {
		hdr := make([]string, len(res.Columns))
		for i, c := range res.Columns {
			hdr[i] = escapeTSVField(c)
		}
		buf.WriteString(strings.Join(hdr, "\t"))
		buf.WriteByte('\n')
		if buf.Len() > maxBytes {
			return nil, res, fmt.Errorf("%w: TSV header exceeds %d byte output cap", store.ErrInvalidInput, maxBytes)
		}
	}

	cur := res
	kept := 0
	for _, row := range res.Rows {
		fields := make([]string, len(res.Columns))
		for i := range res.Columns {
			if i < len(row) {
				fields[i] = escapeTSVField(formatRawCell(row[i]))
			}
		}
		line := strings.Join(fields, "\t") + "\n"
		if buf.Len()+len(line) > maxBytes {
			cur.Rows = res.Rows[:kept]
			cur.RowCount = kept
			cur.Truncated = true
			cur.TruncatedReason = postgres.QueryTruncatedByteLimit
			return buf.Bytes(), cur, nil
		}
		buf.WriteString(line)
		kept++
	}
	cur.RowCount = kept
	return buf.Bytes(), cur, nil
}

func formatViewsOutput(views []postgres.ViewInfo, format string, maxBytes int) ([]byte, error) {
	if views == nil {
		views = []postgres.ViewInfo{}
	}
	switch format {
	case "json":
		b, err := json.Marshal(struct {
			Views []postgres.ViewInfo `json:"views"`
		}{Views: views})
		if err != nil {
			return nil, err
		}
		b = append(b, '\n')
		if len(b) > maxBytes {
			return nil, fmt.Errorf("%w: views catalog exceeds %d byte cap", store.ErrInvalidInput, maxBytes)
		}
		return b, nil
	case "table":
		var buf bytes.Buffer
		tw := tabwriter.NewWriter(&buf, 0, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "VIEW\tCOLUMNS")
		for _, v := range views {
			cols := make([]string, len(v.Columns))
			for i, c := range v.Columns {
				cols[i] = c.Name
			}
			fmt.Fprintf(tw, "%s\t%s\n", v.Name, strings.Join(cols, ", "))
		}
		if err := tw.Flush(); err != nil {
			return nil, err
		}
		if buf.Len() > maxBytes {
			return nil, fmt.Errorf("%w: views table exceeds %d byte cap", store.ErrInvalidInput, maxBytes)
		}
		return buf.Bytes(), nil
	case "csv", "tsv":
		res := postgres.QueryResult{
			Columns: []string{"view", "column", "data_type", "nullable"},
			Rows:    make([][]any, 0),
		}
		for _, v := range views {
			for _, c := range v.Columns {
				res.Rows = append(res.Rows, []any{v.Name, c.Name, c.DataType, c.Nullable})
			}
		}
		out, _, err := formatQueryOutput(res, format, maxBytes)
		return out, err
	default:
		return nil, fmt.Errorf("unsupported format %q", format)
	}
}

func formatRawCell(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case uint64:
		return strconv.FormatUint(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}

func formatSingleLineCell(v any) string {
	if v == nil {
		return "NULL"
	}
	return escapeTSVField(formatRawCell(v))
}

func escapeTSVField(s string) string {
	if !strings.ContainsAny(s, "\t\r\n") {
		return s
	}
	r := strings.NewReplacer("\t", `\t`, "\r", `\r`, "\n", `\n`)
	return r.Replace(s)
}
