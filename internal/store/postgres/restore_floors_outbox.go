package postgres

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

// Outbox delivery record format constants matching the two-phase outbox
// intent/receipt model (qm_core.outbox_ledger_entries).
const (
	// OutboxDeliveryDelivered is a receipted effect recorded on its delivery
	// channel in qm_core.outbox_ledger_entries.
	OutboxDeliveryDelivered = "delivered"
	// OutboxDeliveryHeld is an unconfirmed delivery intent recorded under the
	// companion "intent:<surface>" channel.
	OutboxDeliveryHeld = "held"
	// OutboxEvidenceSenderLedger marks a delivered record sourced from the
	// sender's own outbox ledger.
	OutboxEvidenceSenderLedger = "sender_ledger"

	// Unproved/uncovered delivery states surfaced in the restore report.
	OutboxDeliveryUncoveredDelivered = "uncovered_delivered"
	OutboxDeliveryUncoveredHeld      = "uncovered_held"
	OutboxDeliveryUncoveredReceived  = "uncovered_received"

	outboxEffectIDVersion     = "outbox-effect/v1"
	outboxIntentChannelPrefix = "intent:"
	outboxIntentKeySep        = "#"
	outboxIntentKeySuffixLen  = 16
	outboxFloorMaxBytes       = 32 << 20
)

// OutboxDeliveryRecord matches the read-only outbox delivery record format
// (surface/channel, item, status, content hash, versioned effect ID, state,
// evidence, and microsecond-precision occurrence time).
type OutboxDeliveryRecord struct {
	Surface     string    `json:"surface"`
	ItemID      string    `json:"item_id"`
	Status      string    `json:"status"`
	ContentHash string    `json:"content_hash"`
	EffectID    string    `json:"effect_id"`
	State       string    `json:"state"`
	Evidence    string    `json:"evidence,omitempty"`
	At          time.Time `json:"at"`
}

// OutboxReceiptSource matches the qualified-destination receipt query
// contract. For each effect ID it can vouch for, it reports true when the
// destination received that effect and false only when it has not and would
// drop a late arrival. Omitted IDs remain unproved.
type OutboxReceiptSource interface {
	OutboxReceipts(effectIDs []string) (map[string]bool, error)
}

// OutboxEffectID computes the stable identity of one logical delivery to one
// destination, matching outbox_intent.go bit-for-bit.
func OutboxEffectID(surface, itemID, status, contentHash string, occurred time.Time) string {
	at := occurred.UTC().Truncate(time.Microsecond)
	sum := sha256.Sum256([]byte(strings.Join([]string{
		outboxEffectIDVersion,
		surface,
		itemID,
		status,
		contentHash,
		at.Format(time.RFC3339Nano),
	}, "\x00")))
	return hex.EncodeToString(sum[:])
}

// OutboxIntentKey returns the item_id storage key used by companion intent
// rows ("<item>#<first 16 hex digits of effect ID>").
func OutboxIntentKey(surface, itemID, status, contentHash string, occurred time.Time) string {
	eff := OutboxEffectID(surface, itemID, status, contentHash, occurred)
	return itemID + outboxIntentKeySep + eff[:outboxIntentKeySuffixLen]
}

func outboxIntentItem(key string) string {
	n := len(key) - outboxIntentKeySuffixLen - len(outboxIntentKeySep)
	if n > 0 && key[n:n+len(outboxIntentKeySep)] == outboxIntentKeySep && isLowerHexStr(key[n+len(outboxIntentKeySep):]) {
		return key[:n]
	}
	return key
}

func isLowerHexStr(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// isOutboxDeliveryChannel reports whether channel makes external deliveries.
// The bare "digest" channel records only what digest.md rendered and is
// excluded; "desk" and "digest/<dest>" (stdout, desktop, slack, etc.) deliver.
func isOutboxDeliveryChannel(channel string) bool {
	if channel == "desk" {
		return true
	}
	dest, ok := strings.CutPrefix(channel, "digest/")
	return ok && strings.TrimSpace(dest) != ""
}

// ReadOutboxDeliveryRecords reads qm_core.outbox_ledger_entries inside tx and
// decodes receipted deliveries and held ("intent:<surface>") deliveries in the
// outbox delivery record format. Corrupt intent or delivery rows fail closed.
func ReadOutboxDeliveryRecords(ctx context.Context, tx pgx.Tx) ([]OutboxDeliveryRecord, error) {
	rows, err := tx.Query(ctx, `
		SELECT channel, item_id, last_reported_status, content_hash, first_reported_at
		FROM qm_core.outbox_ledger_entries
		ORDER BY channel, item_id`)
	if err != nil {
		return nil, fmt.Errorf("read qm_core.outbox_ledger_entries: %w", err)
	}
	defer rows.Close()

	var out []OutboxDeliveryRecord
	for rows.Next() {
		var channel, rawItem, status, contentHash string
		var firstReportedAt time.Time
		if err := rows.Scan(&channel, &rawItem, &status, &contentHash, &firstReportedAt); err != nil {
			return nil, fmt.Errorf("scan qm_core.outbox_ledger_entries: %w", err)
		}
		rec, ok, err := decodeOutboxLedgerRow(channel, rawItem, status, contentHash, firstReportedAt)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, rec)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate qm_core.outbox_ledger_entries: %w", err)
	}
	sortOutboxDeliveryRecords(out)
	return out, nil
}

func decodeOutboxLedgerRow(channel, rawItem, status, contentHash string, firstReportedAt time.Time) (OutboxDeliveryRecord, bool, error) {
	at := firstReportedAt.UTC().Truncate(time.Microsecond)
	if surface, isIntent := strings.CutPrefix(channel, outboxIntentChannelPrefix); isIntent {
		if strings.TrimSpace(surface) == "" || strings.TrimSpace(rawItem) == "" || at.IsZero() {
			return OutboxDeliveryRecord{}, false, fmt.Errorf("corrupt outbox intent row (%q/%q)", channel, rawItem)
		}
		itemID := outboxIntentItem(rawItem)
		if strings.TrimSpace(itemID) == "" {
			return OutboxDeliveryRecord{}, false, fmt.Errorf("corrupt outbox intent item key (%q/%q)", channel, rawItem)
		}
		return OutboxDeliveryRecord{
			Surface:     surface,
			ItemID:      itemID,
			Status:      status,
			ContentHash: contentHash,
			EffectID:    OutboxEffectID(surface, itemID, status, contentHash, at),
			State:       OutboxDeliveryHeld,
			At:          at,
		}, true, nil
	}
	if !isOutboxDeliveryChannel(channel) {
		return OutboxDeliveryRecord{}, false, nil
	}
	if strings.TrimSpace(rawItem) == "" || at.IsZero() {
		return OutboxDeliveryRecord{}, false, fmt.Errorf("corrupt outbox delivery row (%q/%q)", channel, rawItem)
	}
	return OutboxDeliveryRecord{
		Surface:     channel,
		ItemID:      rawItem,
		Status:      status,
		ContentHash: contentHash,
		EffectID:    OutboxEffectID(channel, rawItem, status, contentHash, at),
		State:       OutboxDeliveryDelivered,
		Evidence:    OutboxEvidenceSenderLedger,
		At:          at,
	}, true, nil
}

func sortOutboxDeliveryRecords(recs []OutboxDeliveryRecord) {
	sort.Slice(recs, func(i, j int) bool {
		a, b := recs[i], recs[j]
		if a.Surface != b.Surface {
			return a.Surface < b.Surface
		}
		if a.ItemID != b.ItemID {
			return a.ItemID < b.ItemID
		}
		if a.State != b.State {
			return a.State < b.State
		}
		return a.EffectID < b.EffectID
	})
}

// OutboxFloorEvidence checks restored qm_core.outbox_ledger_entries against
// outside-PGDATA outbox delivery records (Records and/or FloorPath) and
// optional per-surface receiver receipt sources (Receipts).
//
// Any floor delivery absent from the restored database is reported as
// uncovered; any held (intent:*) delivery in the restored database not vouched
// for by a receiver receipt source is reported as held. Corrupt or unreadable
// floors or receipt sources fail closed.
type OutboxFloorEvidence struct {
	// Records is an optional in-memory outside-PGDATA delivery floor.
	Records []OutboxDeliveryRecord
	// FloorPath, when set, loads a private JSON array of OutboxDeliveryRecord
	// outside PGDATA on every verification.
	FloorPath string
	// Receipts maps delivery surface (e.g. "digest/slack") to a qualified
	// receiver receipt source.
	Receipts map[string]OutboxReceiptSource
}

type outboxDeliveryKey struct {
	surface  string
	itemID   string
	effectID string
}

type restoredOutboxIndex struct {
	delivered       map[outboxDeliveryKey]struct{}
	deliveredLatest map[[2]string]time.Time
	held            map[outboxDeliveryKey]OutboxDeliveryRecord
	heldList        []OutboxDeliveryRecord
}

func indexRestoredOutbox(recs []OutboxDeliveryRecord) restoredOutboxIndex {
	idx := restoredOutboxIndex{
		delivered:       make(map[outboxDeliveryKey]struct{}, len(recs)),
		deliveredLatest: make(map[[2]string]time.Time),
		held:            make(map[outboxDeliveryKey]OutboxDeliveryRecord),
	}
	for _, r := range recs {
		k := outboxDeliveryKey{surface: r.Surface, itemID: r.ItemID, effectID: r.EffectID}
		switch r.State {
		case OutboxDeliveryDelivered:
			idx.delivered[k] = struct{}{}
			pair := [2]string{r.Surface, r.ItemID}
			if prev, ok := idx.deliveredLatest[pair]; !ok || r.At.After(prev) {
				idx.deliveredLatest[pair] = r.At
			}
		case OutboxDeliveryHeld:
			idx.held[k] = r
			idx.heldList = append(idx.heldList, r)
		}
	}
	return idx
}

func (idx restoredOutboxIndex) coveredByDelivered(rec OutboxDeliveryRecord) bool {
	k := outboxDeliveryKey{surface: rec.Surface, itemID: rec.ItemID, effectID: rec.EffectID}
	if _, ok := idx.delivered[k]; ok {
		return true
	}
	// qm_core.outbox_ledger_entries stores only the latest receipted delivery
	// per (channel, item_id), so a strictly newer confirmed delivery for the
	// same (surface, item_id) supersedes an earlier one.
	latest, ok := idx.deliveredLatest[[2]string{rec.Surface, rec.ItemID}]
	return ok && latest.After(rec.At)
}

func diffFloorDeliveries(idx restoredOutboxIndex, floor []OutboxDeliveryRecord) (uncoveredDelivered []UnprovedDelivery, uncoveredHeld []OutboxDeliveryRecord) {
	for _, rec := range floor {
		if idx.coveredByDelivered(rec) {
			continue
		}
		if rec.State == OutboxDeliveryDelivered {
			uncoveredDelivered = append(uncoveredDelivered, UnprovedDelivery{
				Surface: rec.Surface, ItemID: rec.ItemID, EffectID: rec.EffectID,
				State: OutboxDeliveryUncoveredDelivered,
			})
			continue
		}
		k := outboxDeliveryKey{surface: rec.Surface, itemID: rec.ItemID, effectID: rec.EffectID}
		if _, ok := idx.held[k]; !ok {
			uncoveredHeld = append(uncoveredHeld, rec)
		}
	}
	return uncoveredDelivered, uncoveredHeld
}

func (e OutboxFloorEvidence) UnprovedDeliveries(ctx context.Context, tx pgx.Tx, _ RestoreHookInput) ([]UnprovedDelivery, error) {
	restored, err := ReadOutboxDeliveryRecords(ctx, tx)
	if err != nil {
		return nil, err
	}
	floor, err := e.loadFloor(ctx, tx)
	if err != nil {
		return nil, err
	}
	idx := indexRestoredOutbox(restored)
	unproved, uncoveredHeld := diffFloorDeliveries(idx, floor)
	receipts, err := querySurfaceReceipts(e.Receipts, idx.heldList, uncoveredHeld)
	if err != nil {
		return nil, err
	}
	for _, rec := range uncoveredHeld {
		received, vouched := receipts[rec.Surface][rec.EffectID]
		if vouched && !received {
			continue
		}
		state := OutboxDeliveryUncoveredHeld
		if vouched && received {
			state = OutboxDeliveryUncoveredReceived
		}
		unproved = append(unproved, UnprovedDelivery{
			Surface: rec.Surface, ItemID: rec.ItemID, EffectID: rec.EffectID, State: state,
		})
	}
	for _, h := range idx.heldList {
		if _, vouched := receipts[h.Surface][h.EffectID]; !vouched {
			unproved = append(unproved, UnprovedDelivery{
				Surface: h.Surface, ItemID: h.ItemID, EffectID: h.EffectID, State: OutboxDeliveryHeld,
			})
		}
	}
	return dedupeAndSortUnproved(unproved), nil
}

func (e OutboxFloorEvidence) loadFloor(ctx context.Context, tx pgx.Tx) ([]OutboxDeliveryRecord, error) {
	floor := append([]OutboxDeliveryRecord(nil), e.Records...)
	if strings.TrimSpace(e.FloorPath) != "" {
		var pgdata string
		if err := tx.QueryRow(ctx, `SELECT current_setting('data_directory')`).Scan(&pgdata); err != nil {
			return nil, fmt.Errorf("read data_directory: %w", err)
		}
		fromFile, err := readOutboxFloorFile(e.FloorPath, pgdata)
		if err != nil {
			return nil, err
		}
		floor = append(floor, fromFile...)
	}
	for i, rec := range floor {
		if err := validateOutboxFloorRecord(rec); err != nil {
			return nil, fmt.Errorf("outbox delivery floor record %d: %w", i, err)
		}
	}
	return floor, nil
}

func validateOutboxFloorRecord(rec OutboxDeliveryRecord) error {
	if strings.TrimSpace(rec.Surface) == "" || strings.TrimSpace(rec.ItemID) == "" {
		return errors.New("missing surface or item_id")
	}
	if rec.State != OutboxDeliveryDelivered && rec.State != OutboxDeliveryHeld {
		return fmt.Errorf("invalid delivery state %q", rec.State)
	}
	if rec.At.IsZero() {
		return errors.New("missing delivery timestamp")
	}
	want := OutboxEffectID(rec.Surface, rec.ItemID, rec.Status, rec.ContentHash, rec.At)
	if rec.EffectID != want {
		return fmt.Errorf("effect_id mismatch for %s/%s", rec.Surface, rec.ItemID)
	}
	return nil
}

func readOutboxFloorFile(path, pgdata string) ([]OutboxDeliveryRecord, error) {
	path = strings.TrimSpace(path)
	if path == "" || !filepath.IsAbs(path) {
		return nil, errors.New("outbox delivery floor path must be absolute")
	}
	clean := filepath.Clean(path)
	if pgdata == "" || pgevPathWithin(clean, pgdata) {
		return nil, fmt.Errorf("outbox delivery floor %s must live outside PGDATA", clean)
	}
	if err := checkJournalDir(clean); err != nil {
		return nil, fmt.Errorf("outbox delivery floor directory: %w", err)
	}
	f, err := os.OpenFile(clean, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open outbox delivery floor: %w", err)
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat outbox delivery floor: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 || int(st.Uid) != os.Geteuid() || st.Nlink != 1 {
		return nil, errors.New("outbox delivery floor must be an exclusively owned 0600 regular file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, outboxFloorMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read outbox delivery floor: %w", err)
	}
	if len(raw) > outboxFloorMaxBytes {
		return nil, errors.New("outbox delivery floor exceeds size limit")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errors.New("outbox delivery floor must be a JSON array")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	var recs []OutboxDeliveryRecord
	if err := dec.Decode(&recs); err != nil {
		return nil, fmt.Errorf("decode outbox delivery floor: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, errors.New("trailing data in outbox delivery floor")
	}
	return recs, nil
}

func querySurfaceReceipts(sources map[string]OutboxReceiptSource, groups ...[]OutboxDeliveryRecord) (map[string]map[string]bool, error) {
	if len(sources) == 0 {
		return nil, nil
	}
	bySurface := map[string][]string{}
	for _, grp := range groups {
		for _, rec := range grp {
			if sources[rec.Surface] == nil {
				continue
			}
			bySurface[rec.Surface] = append(bySurface[rec.Surface], rec.EffectID)
		}
	}
	surfaces := make([]string, 0, len(bySurface))
	for s := range bySurface {
		surfaces = append(surfaces, s)
	}
	sort.Strings(surfaces)
	out := make(map[string]map[string]bool, len(surfaces))
	for _, s := range surfaces {
		ids := bySurface[s]
		sort.Strings(ids)
		ids = slices.Compact(ids)
		got, err := sources[s].OutboxReceipts(ids)
		if err != nil {
			return nil, fmt.Errorf("receiver receipts for %s: %w", s, err)
		}
		out[s] = got
	}
	return out, nil
}

func dedupeAndSortUnproved(in []UnprovedDelivery) []UnprovedDelivery {
	if len(in) == 0 {
		return nil
	}
	list := append([]UnprovedDelivery(nil), in...)
	sort.Slice(list, func(i, j int) bool {
		a, b := list[i], list[j]
		if a.Surface != b.Surface {
			return a.Surface < b.Surface
		}
		if a.ItemID != b.ItemID {
			return a.ItemID < b.ItemID
		}
		if a.EffectID != b.EffectID {
			return a.EffectID < b.EffectID
		}
		return a.State < b.State
	})
	return slices.Compact(list)
}
