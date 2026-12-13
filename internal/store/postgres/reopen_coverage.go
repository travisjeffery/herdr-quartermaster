package postgres

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// ArchiveCoverage is the release-relevant subset of the versioned `store wal
// status --ack-lsn ... --json` response. The recorder obtains it from the
// running program on the *source*, while all writers are fenced. Never read a
// caller-supplied success document on the restored target.
type ArchiveCoverage struct {
	Format           string    `json:"format"`
	OK               bool      `json:"ok"`
	Protected        bool      `json:"media_loss_protected"`
	Override         string    `json:"failure_domain_override,omitempty"`
	InstallationID   string    `json:"installation_id"`
	SystemIdentifier string    `json:"system_identifier"`
	Timeline         int64     `json:"timeline"`
	Flushed          string    `json:"flushed_lsn"`
	Archived         string    `json:"archived_lsn"`
	CheckedAt        time.Time `json:"checked_at"`
	Base             *struct {
		ID       string `json:"id"`
		Start    string `json:"start_lsn"`
		Stop     string `json:"stop_lsn"`
		Timeline int64  `json:"timeline"`
	} `json:"base_backup"`
	Ack *struct {
		LSN       string `json:"lsn"`
		Source    string `json:"source"`
		Covered   bool   `json:"covered"`
		Uncovered string `json:"uncovered,omitempty"`
	} `json:"ack"`
}

func frontierLSN(s string) (uint64, bool) {
	hi, lo, ok := strings.Cut(s, "/")
	if !ok || len(hi) == 0 || len(lo) == 0 || len(hi) > 8 || len(lo) > 8 {
		return 0, false
	}
	h, err1 := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	return h<<32 | l, err1 == nil && err2 == nil && h|l != 0
}

// VerifyCoverage independently binds the source report to this record; a
// report for a previous backup, timeline, or pre-fence LSN is not evidence.
func (f Frontier) VerifyCoverage() error {
	a := f.Archive
	if a == nil || a.Format != "quartermaster-store-wal-status/v1" || !a.OK || !a.Protected || a.Override != "" || a.Ack == nil || !a.Ack.Covered || a.Ack.Uncovered != "" || a.Base == nil || a.Base.ID == "" {
		return errors.New("independent WAL coverage not established")
	}
	if a.InstallationID != f.InstallationID || a.SystemIdentifier != f.Incarnation.SystemIdentifier || a.Timeline != f.Incarnation.TimelineID || a.Base.Timeline <= 0 || a.Base.Timeline > a.Timeline || a.CheckedAt.Before(f.RecordedAt) || a.Ack.Source != "argument" || a.Ack.LSN != f.WALLSN {
		return errors.New("WAL evidence does not match the fenced source")
	}
	ack, ok := frontierLSN(a.Ack.LSN)
	flush, fok := frontierLSN(a.Flushed)
	archived, aok := frontierLSN(a.Archived)
	start, sok := frontierLSN(a.Base.Start)
	stop, tok := frontierLSN(a.Base.Stop)
	if !ok || !fok || !aok || !sok || !tok || start > stop || stop > ack || ack > flush || ack >= archived {
		return errors.New("WAL evidence has an invalid or uncovered LSN interval")
	}
	return nil
}
