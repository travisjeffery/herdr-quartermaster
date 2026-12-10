package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Compile-time check that *FrictionStore implements store.FrictionStore.
var _ store.FrictionStore = (*FrictionStore)(nil)

// FrictionStore persists secret-scrubbed friction reports in the append-only
// qm_core.friction_reports table. Text is scrubbed before it reaches the
// database, exactly as the legacy friction.jsonl writer does.
type FrictionStore struct {
	opxBase
}

// NewFrictionStore returns the Postgres FrictionStore over db.
func NewFrictionStore(db *DB, opts OperationalOptions) *FrictionStore {
	return &FrictionStore{opxBase: opxNewBase(db, opts)}
}

func (f *FrictionStore) Record(ctx context.Context, in store.FrictionInput) (store.FrictionRecord, bool, error) {
	if err := ctx.Err(); err != nil {
		return store.FrictionRecord{}, false, err
	}
	if err := f.checkWritable(); err != nil {
		return store.FrictionRecord{}, false, err
	}
	if in.At.IsZero() {
		in.At = f.now()
	}
	in.At = opxTime(in.At)
	rec, redacted, err := store.PrepareFrictionRecord(in)
	if err != nil {
		return store.FrictionRecord{}, redacted, err
	}
	if err := f.insert(ctx, rec); err != nil {
		return store.FrictionRecord{}, false, err
	}
	return rec, redacted, nil
}

func (f *FrictionStore) AppendRaw(ctx context.Context, rec store.FrictionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := f.checkWritable(); err != nil {
		return err
	}
	if !store.IsValidFrictionCategory(rec.Category) {
		return fmt.Errorf("%w: invalid friction category %q", store.ErrInvalidInput, rec.Category)
	}
	if strings.TrimSpace(rec.Summary) == "" {
		return fmt.Errorf("%w: friction summary is required", store.ErrInvalidInput)
	}
	if rec.Version == 0 {
		rec.Version = store.FrictionSchemaVersion
	}
	if rec.Version != store.FrictionSchemaVersion {
		return fmt.Errorf("%w: friction record version %d is unsupported", store.ErrInvalidInput, rec.Version)
	}
	if rec.At.IsZero() {
		rec.At = f.now()
	}
	rec.At = opxTime(rec.At)
	return f.insert(ctx, rec)
}

func (f *FrictionStore) insert(ctx context.Context, rec store.FrictionRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if bytes.ContainsAny(b, "\r\n") {
		return fmt.Errorf("%w: friction record contains embedded newline", store.ErrInvalidInput)
	}
	if len(b)+1 > store.FrictionMaxLineBytes {
		return fmt.Errorf("%w: friction record exceeds %d bytes", store.ErrInvalidInput, store.FrictionMaxLineBytes)
	}
	pool, err := f.pool()
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO qm_core.friction_reports (at, category, summary, detail, tool, task_id, role, source, fingerprint)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`,
		rec.At, rec.Category, rec.Summary, rec.Detail, rec.Tool, opxNullText(rec.Bead), rec.Role, rec.Source, rec.Fingerprint)
	return opxMapErr(err)
}

// List returns matching reports in append order; a positive Limit keeps the
// newest Limit matches.
func (f *FrictionStore) List(ctx context.Context, filter store.FrictionFilter) ([]store.FrictionRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	pool, err := f.pool()
	if err != nil {
		return nil, err
	}
	var limit *int
	if filter.Limit > 0 {
		limit = &filter.Limit
	}
	rows, err := pool.Query(ctx, `
		SELECT at, category, summary, detail, tool, COALESCE(task_id, ''), role, source, fingerprint
		FROM qm_core.friction_reports
		WHERE ($1::timestamptz IS NULL OR at >= $1)
		  AND ($2 = '' OR category = $2)
		  AND ($3 = '' OR task_id = $3)
		ORDER BY id DESC
		LIMIT $4`,
		opxNullSince(filter.Since), strings.ToLower(strings.TrimSpace(filter.Category)), strings.TrimSpace(filter.Bead), limit)
	if err != nil {
		return nil, opxMapErr(err)
	}
	defer rows.Close()
	var out []store.FrictionRecord
	for rows.Next() {
		r := store.FrictionRecord{Version: store.FrictionSchemaVersion}
		var at time.Time
		if err := rows.Scan(&at, &r.Category, &r.Summary, &r.Detail, &r.Tool, &r.Bead, &r.Role, &r.Source, &r.Fingerprint); err != nil {
			return nil, opxMapErr(err)
		}
		r.At = opxScanTime(at)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, opxMapErr(err)
	}
	slices.Reverse(out)
	return out, nil
}
