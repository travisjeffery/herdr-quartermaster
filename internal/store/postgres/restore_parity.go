package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

const (
	// BackupParityManifestFormat identifies the versioned JSON schema written
	// alongside every logical `store backup` archive.
	BackupParityManifestFormat = "quartermaster-store-backup-parity/v1"
	// BackupParityManifestVersion is the schema version for BackupParityManifest.
	BackupParityManifestVersion = 1

	backupSnapshotLockTimeout = "15s"
)

var (
	// BackupParitySchemas lists the schemas whose base tables are covered by
	// backup-time row-parity manifests in deterministic order.
	BackupParitySchemas = []string{"qm_core", "qm_auth"}

	backupParitySHA256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// BackupParitySnapshot holds per-table row counts and canonical content digests
// captured across all base tables in qm_core and qm_auth within one
// REPEATABLE READ READ ONLY snapshot.
// digestSessionSQL pins every setting that changes a row's text form so two
// clusters render identical rows identically.
var digestSessionSQL = []string{
	`SET LOCAL TimeZone = 'UTC'`,
	`SET LOCAL DateStyle = 'ISO, YMD'`,
	`SET LOCAL IntervalStyle = 'postgres'`,
	`SET LOCAL extra_float_digits = 1`,
	`SET LOCAL bytea_output = 'hex'`,
}

// TableDigest is one table's row count and order-independent content digest.
type TableDigest struct {
	Rows   int64  `json:"rows"`
	SHA256 string `json:"sha256"`
}

type BackupParitySnapshot struct {
	InstallationID         string                 `json:"installation_id,omitempty"`
	DatabaseInstallationID string                 `json:"database_installation_id,omitempty"`
	HistoryLineage         string                 `json:"history_lineage,omitempty"`
	SchemaHead             *int                   `json:"schema_head,omitempty"`
	SchemaEpoch            *int64                 `json:"schema_epoch,omitempty"`
	Schemas                []string               `json:"schemas"`
	TableCount             int                    `json:"table_count"`
	TotalRows              int64                  `json:"total_rows"`
	TablesSHA256           string                 `json:"tables_sha256"`
	Tables                 map[string]TableDigest `json:"tables"`
}

// BackupParityManifest binds a logical pg_dump archive to the exact row-parity
// snapshot captured from the same MVCC transaction.
type BackupParityManifest struct {
	Format                 string                 `json:"format"`
	Version                int                    `json:"version"`
	ArchiveName            string                 `json:"archive_name"`
	ArchiveSHA256          string                 `json:"archive_sha256"`
	ArchiveSizeBytes       int64                  `json:"archive_size_bytes"`
	Database               string                 `json:"database"`
	InstallationID         string                 `json:"installation_id,omitempty"`
	DatabaseInstallationID string                 `json:"database_installation_id,omitempty"`
	HistoryLineage         string                 `json:"history_lineage,omitempty"`
	SchemaHead             *int                   `json:"schema_head,omitempty"`
	SchemaEpoch            *int64                 `json:"schema_epoch,omitempty"`
	Schemas                []string               `json:"schemas"`
	TableCount             int                    `json:"table_count"`
	TotalRows              int64                  `json:"total_rows"`
	TablesSHA256           string                 `json:"tables_sha256"`
	Tables                 map[string]TableDigest `json:"tables"`
	CapturedAt             time.Time              `json:"captured_at"`
}

// EffectiveInstallationID returns the installation ID from qm_core.store_identity
// when present, falling back to the database ownership comment marker captured
// at backup time for pre-migration archives.
func (m BackupParityManifest) EffectiveInstallationID() string {
	if id := strings.TrimSpace(m.InstallationID); id != "" {
		return id
	}
	return strings.TrimSpace(m.DatabaseInstallationID)
}

// BackupParityTableMismatch describes a single table discrepancy between a
// backup-time parity manifest and a restored database.
type BackupParityTableMismatch struct {
	Table          string `json:"table"`
	ManifestRows   int64  `json:"manifest_rows"`
	RestoredRows   int64  `json:"restored_rows"`
	ManifestSHA256 string `json:"manifest_sha256,omitempty"`
	RestoredSHA256 string `json:"restored_sha256,omitempty"`
	Missing        string `json:"missing,omitempty"` // "restored" or "manifest"
}

// BackupParityDiff is the structured outcome of comparing a restored database
// snapshot against a backup-time row-parity manifest.
type BackupParityDiff struct {
	OK                 bool                        `json:"ok"`
	MetadataMismatches []string                    `json:"metadata_mismatches,omitempty"`
	TableMismatches    []BackupParityTableMismatch `json:"table_mismatches,omitempty"`
}

// ErrorSummary returns a concise fail-closed summary of parity mismatches, or
// empty string when d.OK is true.
func (d BackupParityDiff) ErrorSummary() string {
	if d.OK {
		return ""
	}
	var parts []string
	parts = append(parts, d.MetadataMismatches...)
	for _, m := range d.TableMismatches {
		switch m.Missing {
		case "restored":
			parts = append(parts, fmt.Sprintf("%s missing in restored database (manifest rows=%d)", m.Table, m.ManifestRows))
		case "manifest":
			parts = append(parts, fmt.Sprintf("%s unexpected in restored database (restored rows=%d)", m.Table, m.RestoredRows))
		default:
			if m.ManifestRows != m.RestoredRows {
				parts = append(parts, fmt.Sprintf("%s row count mismatch (restored=%d, manifest=%d)", m.Table, m.RestoredRows, m.ManifestRows))
			} else {
				parts = append(parts, fmt.Sprintf("%s content digest mismatch (rows=%d, restored=%s, manifest=%s)",
					m.Table, m.RestoredRows, shortDigestPrefix(m.RestoredSHA256), shortDigestPrefix(m.ManifestSHA256)))
			}
		}
	}
	if len(parts) == 0 {
		return "backup row-parity mismatch"
	}
	return strings.Join(parts, "; ")
}

func shortDigestPrefix(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// NewBackupParityManifest wraps a captured snapshot and verified archive
// metadata into a validated BackupParityManifest.
func NewBackupParityManifest(archiveName, archiveSHA256 string, archiveSizeBytes int64, database string, snap BackupParitySnapshot, capturedAt time.Time) BackupParityManifest {
	tables := make(map[string]TableDigest, len(snap.Tables))
	for k, v := range snap.Tables {
		tables[k] = v
	}
	var headCopy *int
	if snap.SchemaHead != nil {
		v := *snap.SchemaHead
		headCopy = &v
	}
	var epochCopy *int64
	if snap.SchemaEpoch != nil {
		v := *snap.SchemaEpoch
		epochCopy = &v
	}
	return BackupParityManifest{
		Format:                 BackupParityManifestFormat,
		Version:                BackupParityManifestVersion,
		ArchiveName:            archiveName,
		ArchiveSHA256:          strings.ToLower(strings.TrimSpace(archiveSHA256)),
		ArchiveSizeBytes:       archiveSizeBytes,
		Database:               database,
		InstallationID:         snap.InstallationID,
		DatabaseInstallationID: snap.DatabaseInstallationID,
		HistoryLineage:         snap.HistoryLineage,
		SchemaHead:             headCopy,
		SchemaEpoch:            epochCopy,
		Schemas:                slices.Clone(BackupParitySchemas),
		TableCount:             len(tables),
		TotalRows:              snap.TotalRows,
		TablesSHA256:           ComputeBackupTablesSHA256(tables),
		Tables:                 tables,
		CapturedAt:             capturedAt.UTC(),
	}
}

// ComputeBackupTablesSHA256 computes a canonical length-prefixed SHA-256 over
// all (table, rows, sha256) entries sorted by table name.
func ComputeBackupTablesSHA256(tables map[string]TableDigest) string {
	h := sha256.New()
	var buf [8]byte
	for _, name := range slices.Sorted(maps.Keys(tables)) {
		d := tables[name]
		binary.BigEndian.PutUint64(buf[:], uint64(len(name)))
		h.Write(buf[:])
		h.Write([]byte(name))
		binary.BigEndian.PutUint64(buf[:], uint64(d.Rows))
		h.Write(buf[:])
		binary.BigEndian.PutUint64(buf[:], uint64(len(d.SHA256)))
		h.Write(buf[:])
		h.Write([]byte(d.SHA256))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Validate checks manifest structural integrity and binds it to the archive's
// filename, verified SHA-256 digest, file size, and target database name.
func (m BackupParityManifest) Validate(archiveName, archiveSHA256 string, archiveSizeBytes int64, database string) error {
	if m.Format != BackupParityManifestFormat {
		return fmt.Errorf("%w: unsupported parity manifest format %q (want %q)", store.ErrInvalidInput, m.Format, BackupParityManifestFormat)
	}
	if m.Version != BackupParityManifestVersion {
		return fmt.Errorf("%w: unsupported parity manifest version %d (want %d)", store.ErrInvalidInput, m.Version, BackupParityManifestVersion)
	}
	if m.CapturedAt.IsZero() {
		return fmt.Errorf("%w: parity manifest missing captured_at", store.ErrInvalidInput)
	}
	if strings.TrimSpace(m.ArchiveName) == "" || m.ArchiveName != archiveName {
		return fmt.Errorf("%w: parity manifest archive_name %q != %q", store.ErrInvalidInput, m.ArchiveName, archiveName)
	}
	wantSHA := strings.ToLower(strings.TrimSpace(archiveSHA256))
	if !backupParitySHA256RE.MatchString(m.ArchiveSHA256) || m.ArchiveSHA256 != wantSHA {
		return fmt.Errorf("%w: parity manifest archive_sha256 %q != verified archive %q", store.ErrInvalidInput, m.ArchiveSHA256, wantSHA)
	}
	if m.ArchiveSizeBytes <= 0 || m.ArchiveSizeBytes != archiveSizeBytes {
		return fmt.Errorf("%w: parity manifest archive_size_bytes %d != actual %d", store.ErrInvalidInput, m.ArchiveSizeBytes, archiveSizeBytes)
	}
	if database != "" && m.Database != database {
		return fmt.Errorf("%w: parity manifest database %q != expected %q", store.ErrInvalidInput, m.Database, database)
	}
	if !slices.Equal(m.Schemas, BackupParitySchemas) {
		return fmt.Errorf("%w: parity manifest schemas %v != %v", store.ErrInvalidInput, m.Schemas, BackupParitySchemas)
	}
	if m.Tables == nil {
		return fmt.Errorf("%w: parity manifest missing tables map", store.ErrInvalidInput)
	}
	if m.TableCount != len(m.Tables) {
		return fmt.Errorf("%w: parity manifest table_count %d != len(tables) %d", store.ErrInvalidInput, m.TableCount, len(m.Tables))
	}
	var sumRows int64
	for _, name := range slices.Sorted(maps.Keys(m.Tables)) {
		if !validBackupParityTableName(name) {
			return fmt.Errorf("%w: parity manifest contains out-of-scope table %q", store.ErrInvalidInput, name)
		}
		d := m.Tables[name]
		if d.Rows < 0 {
			return fmt.Errorf("%w: parity manifest table %s has negative row count %d", store.ErrInvalidInput, name, d.Rows)
		}
		if !backupParitySHA256RE.MatchString(d.SHA256) {
			return fmt.Errorf("%w: parity manifest table %s has invalid sha256 %q", store.ErrInvalidInput, name, d.SHA256)
		}
		sumRows += d.Rows
	}
	if m.TotalRows != sumRows {
		return fmt.Errorf("%w: parity manifest total_rows %d != sum(tables.rows) %d", store.ErrInvalidInput, m.TotalRows, sumRows)
	}
	wantTablesSHA := ComputeBackupTablesSHA256(m.Tables)
	if !backupParitySHA256RE.MatchString(m.TablesSHA256) || m.TablesSHA256 != wantTablesSHA {
		return fmt.Errorf("%w: parity manifest tables_sha256 %q != computed %q", store.ErrInvalidInput, m.TablesSHA256, wantTablesSHA)
	}
	return nil
}

func validBackupParityTableName(name string) bool {
	schema, rel, ok := strings.Cut(name, ".")
	if !ok || rel == "" || strings.Contains(rel, ".") {
		return false
	}
	return slices.Contains(BackupParitySchemas, schema)
}

// CompareBackupParity compares a restored database snapshot against the
// backup-time manifest, failing closed on any table, row count, content digest,
// or identity/schema metadata discrepancy.
func CompareBackupParity(manifest BackupParityManifest, restored BackupParitySnapshot) BackupParityDiff {
	var diff BackupParityDiff
	if manifest.InstallationID != restored.InstallationID {
		diff.MetadataMismatches = append(diff.MetadataMismatches,
			fmt.Sprintf("installation_id mismatch (restored=%q, manifest=%q)", restored.InstallationID, manifest.InstallationID))
	}
	if manifest.HistoryLineage != restored.HistoryLineage {
		diff.MetadataMismatches = append(diff.MetadataMismatches,
			fmt.Sprintf("history_lineage mismatch (restored=%q, manifest=%q)", restored.HistoryLineage, manifest.HistoryLineage))
	}
	if !equalIntPtr(manifest.SchemaHead, restored.SchemaHead) {
		diff.MetadataMismatches = append(diff.MetadataMismatches,
			fmt.Sprintf("schema_head mismatch (restored=%s, manifest=%s)", fmtIntPtr(restored.SchemaHead), fmtIntPtr(manifest.SchemaHead)))
	}
	if !equalInt64Ptr(manifest.SchemaEpoch, restored.SchemaEpoch) {
		diff.MetadataMismatches = append(diff.MetadataMismatches,
			fmt.Sprintf("schema_epoch mismatch (restored=%s, manifest=%s)", fmtInt64Ptr(restored.SchemaEpoch), fmtInt64Ptr(manifest.SchemaEpoch)))
	}

	allNames := map[string]struct{}{}
	for name := range manifest.Tables {
		allNames[name] = struct{}{}
	}
	for name := range restored.Tables {
		allNames[name] = struct{}{}
	}
	for _, name := range slices.Sorted(maps.Keys(allNames)) {
		want, inManifest := manifest.Tables[name]
		have, inRestored := restored.Tables[name]
		switch {
		case !inRestored:
			diff.TableMismatches = append(diff.TableMismatches, BackupParityTableMismatch{
				Table:          name,
				ManifestRows:   want.Rows,
				ManifestSHA256: want.SHA256,
				Missing:        "restored",
			})
		case !inManifest:
			diff.TableMismatches = append(diff.TableMismatches, BackupParityTableMismatch{
				Table:          name,
				RestoredRows:   have.Rows,
				RestoredSHA256: have.SHA256,
				Missing:        "manifest",
			})
		case want != have:
			diff.TableMismatches = append(diff.TableMismatches, BackupParityTableMismatch{
				Table:          name,
				ManifestRows:   want.Rows,
				RestoredRows:   have.Rows,
				ManifestSHA256: want.SHA256,
				RestoredSHA256: have.SHA256,
			})
		}
	}
	if len(diff.TableMismatches) == 0 && manifest.TablesSHA256 != restored.TablesSHA256 {
		diff.MetadataMismatches = append(diff.MetadataMismatches,
			fmt.Sprintf("tables_sha256 mismatch (restored=%s, manifest=%s)", restored.TablesSHA256, manifest.TablesSHA256))
	}
	diff.OK = len(diff.MetadataMismatches) == 0 && len(diff.TableMismatches) == 0
	return diff
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func fmtIntPtr(p *int) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprintf("%d", *p)
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func fmtInt64Ptr(p *int64) string {
	if p == nil {
		return "none"
	}
	return fmt.Sprintf("%d", *p)
}

// OpenLocalSnapshotConn dials a local PostgreSQL Unix socket without inheriting
// any ambient PG* environment variables.
func OpenLocalSnapshotConn(ctx context.Context, socketDir string, port int, database, role string) (*pgx.Conn, error) {
	poolCfg, err := buildPoolConfig(Config{
		SocketDir:       socketDir,
		Port:            port,
		Database:        database,
		Role:            role,
		ApplicationName: "quartermaster-backup-parity",
	})
	if err != nil {
		return nil, err
	}
	conn, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig)
	if err != nil {
		return nil, fmt.Errorf("%w: connect local postgres for parity snapshot: %v", store.ErrUnavailable, err)
	}
	return conn, nil
}

// CollectBackupParitySnapshot hashes every base and partitioned table in
// qm_core and qm_auth (every column, zero exclusions) inside tx, which must be
// a REPEATABLE READ READ ONLY transaction so all tables reflect one consistent
// MVCC snapshot.
func CollectBackupParitySnapshot(ctx context.Context, tx pgx.Tx) (BackupParitySnapshot, error) {
	for _, stmt := range digestSessionSQL {
		if _, err := tx.Exec(ctx, stmt); err != nil {
			return BackupParitySnapshot{}, fmt.Errorf("prepare parity digest session: %w", err)
		}
	}

	rows, err := tx.Query(ctx, `
		SELECT n.nspname, c.relname
		FROM pg_class c
		JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('qm_core', 'qm_auth')
		  AND c.relkind IN ('r', 'p')
		  AND NOT c.relispartition
		ORDER BY 1, 2`)
	if err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("list qm_core/qm_auth tables: %w", err)
	}
	var names [][2]string
	for rows.Next() {
		var nsp, rel string
		if err := rows.Scan(&nsp, &rel); err != nil {
			rows.Close()
			return BackupParitySnapshot{}, fmt.Errorf("scan table name: %w", err)
		}
		names = append(names, [2]string{nsp, rel})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("iterate qm_core/qm_auth tables: %w", err)
	}

	tables := make(map[string]TableDigest, len(names))
	var totalRows int64
	var hasStoreIdentity, hasSchemaMigrations bool
	for _, n := range names {
		fullName := n[0] + "." + n[1]
		if fullName == "qm_core.store_identity" {
			hasStoreIdentity = true
		}
		if fullName == "qm_core.schema_migrations" {
			hasSchemaMigrations = true
		}
		ident := pgx.Identifier{n[0], n[1]}.Sanitize()
		d, err := digestFullTable(ctx, tx, ident)
		if err != nil {
			return BackupParitySnapshot{}, fmt.Errorf("digest %s: %w", fullName, err)
		}
		tables[fullName] = d
		totalRows += d.Rows
	}

	snap := BackupParitySnapshot{
		Schemas:      slices.Clone(BackupParitySchemas),
		TableCount:   len(tables),
		TotalRows:    totalRows,
		TablesSHA256: ComputeBackupTablesSHA256(tables),
		Tables:       tables,
	}

	var dbComment string
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE(shobj_description(d.oid, 'pg_database'), '')
		FROM pg_database d
		WHERE d.datname = current_database()`).Scan(&dbComment); err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("read database ownership marker: %w", err)
	}
	if commentID, ok := strings.CutPrefix(strings.TrimSpace(dbComment), IdentityCommentPrefix); ok {
		snap.DatabaseInstallationID = strings.TrimSpace(commentID)
	}

	if hasStoreIdentity {
		var instID, lineage string
		var schemaEpoch int64
		err := tx.QueryRow(ctx, `
			SELECT installation_id, history_lineage, schema_epoch
			FROM qm_core.store_identity
			WHERE id = 1`).Scan(&instID, &lineage, &schemaEpoch)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return BackupParitySnapshot{}, fmt.Errorf("read qm_core.store_identity: %w", err)
		}
		if err == nil {
			snap.InstallationID = instID
			snap.HistoryLineage = lineage
			snap.SchemaEpoch = &schemaEpoch
		}
	}

	if hasSchemaMigrations {
		var head int
		if err := tx.QueryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM qm_core.schema_migrations`).Scan(&head); err != nil {
			return BackupParitySnapshot{}, fmt.Errorf("read qm_core.schema_migrations head: %w", err)
		}
		snap.SchemaHead = &head
	}

	return snap, nil
}

// digestFullTable hashes every column of every row in ident, sorted bytewise
// under COLLATE "C" with 8-byte big-endian length prefixes so the digest is
// independent of physical heap order, OIDs, and collation.
func digestFullTable(ctx context.Context, tx pgx.Tx, ident string) (TableDigest, error) {
	rows, err := tx.Query(ctx, "SELECT _qm_row::text FROM "+ident+" AS _qm_row ORDER BY _qm_row::text COLLATE \"C\"")
	if err != nil {
		return TableDigest{}, err
	}
	defer rows.Close()
	h := sha256.New()
	var n int64
	var lenBuf [8]byte
	for rows.Next() {
		var row string
		if err := rows.Scan(&row); err != nil {
			return TableDigest{}, err
		}
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(row)))
		h.Write(lenBuf[:])
		h.Write([]byte(row))
		n++
	}
	if err := rows.Err(); err != nil {
		return TableDigest{}, err
	}
	return TableDigest{Rows: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// CollectBackupParityFromLocal connects to a local Unix-socket PostgreSQL
// cluster and captures a consistent REPEATABLE READ READ ONLY row-parity
// snapshot across all qm_core and qm_auth tables.
func CollectBackupParityFromLocal(ctx context.Context, socketDir string, port int, database, role string) (BackupParitySnapshot, error) {
	conn, err := OpenLocalSnapshotConn(ctx, socketDir, port, database, role)
	if err != nil {
		return BackupParitySnapshot{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("begin read-only parity transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+backupSnapshotLockTimeout+"'"); err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("set parity lock_timeout: %w", err)
	}
	return CollectBackupParitySnapshot(ctx, tx)
}

// WithExportedBackupSnapshot opens a REPEATABLE READ READ ONLY transaction on
// the local PostgreSQL cluster, exports its MVCC snapshot via
// pg_export_snapshot(), captures per-table row-parity digests across all
// qm_core and qm_auth tables (acquiring ACCESS SHARE on each table), and then
// invokes runDump(snapshotID) while holding the exported snapshot and ACCESS
// SHARE locks so pg_dump --snapshot=<id> dumps the exact same schema and row
// state.
func WithExportedBackupSnapshot(ctx context.Context, socketDir string, port int, database, role string, runDump func(snapshotID string) error) (BackupParitySnapshot, error) {
	if runDump == nil {
		return BackupParitySnapshot{}, fmt.Errorf("%w: dump callback is required", store.ErrInvalidInput)
	}
	conn, err := OpenLocalSnapshotConn(ctx, socketDir, port, database, role)
	if err != nil {
		return BackupParitySnapshot{}, err
	}
	defer func() { _ = conn.Close(context.Background()) }()

	tx, err := conn.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("begin backup snapshot transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	// Disable idle_in_transaction_session_timeout for this backup session only
	// so a long-running pg_dump --snapshot cannot terminate the exporting tx.
	if _, err := tx.Exec(ctx, `SET LOCAL idle_in_transaction_session_timeout = 0`); err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("clear idle_in_transaction_session_timeout for backup snapshot: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+backupSnapshotLockTimeout+"'"); err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("set lock_timeout for backup snapshot: %w", err)
	}

	var snapshotID string
	if err := tx.QueryRow(ctx, `SELECT pg_export_snapshot()`).Scan(&snapshotID); err != nil {
		return BackupParitySnapshot{}, fmt.Errorf("export backup snapshot: %w", err)
	}
	snapshotID = strings.TrimSpace(snapshotID)
	if snapshotID == "" {
		return BackupParitySnapshot{}, errors.New("pg_export_snapshot returned an empty snapshot id")
	}

	snap, err := CollectBackupParitySnapshot(ctx, tx)
	if err != nil {
		return BackupParitySnapshot{}, err
	}

	if err := runDump(snapshotID); err != nil {
		return BackupParitySnapshot{}, err
	}
	return snap, nil
}
