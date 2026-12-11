package postgres

import (
	"encoding/json"
	"testing"
	"time"
)

func TestReopenSourceWALCoverage(t *testing.T) {
	const report = `{"format":"quartermaster-store-wal-status/v1","ok":true,"media_loss_protected":true,"installation_id":"fixture","system_identifier":"456","timeline":2,"flushed_lsn":"1/101","archived_lsn":"1/200","checked_at":"2030-06-01T12:00:01Z","ack":{"source":"argument","lsn":"1/100","covered":true},"base_backup":{"id":"base-fixture","timeline":1,"start_lsn":"1/10","stop_lsn":"1/30"}}`
	cases := map[string]func(*ArchiveCoverage){
		"covered":        nil,
		"same device":    func(a *ArchiveCoverage) { a.Protected = false },
		"override":       func(a *ArchiveCoverage) { a.Override = "operator" },
		"foreign source": func(a *ArchiveCoverage) { a.SystemIdentifier = "789" },
		"wrong timeline": func(a *ArchiveCoverage) { a.Timeline++ },
		"no base":        func(a *ArchiveCoverage) { a.Base = nil },
		"future base":    func(a *ArchiveCoverage) { a.Base.Stop = "1/180" },
		"earlier fence":  func(a *ArchiveCoverage) { a.CheckedAt = a.CheckedAt.Add(-time.Hour) },
		"wrong ack":      func(a *ArchiveCoverage) { a.Ack.LSN = "1/FF" },
		"not covered":    func(a *ArchiveCoverage) { a.Archived = "1/FF" },
		"ambiguous ack":  func(a *ArchiveCoverage) { a.Ack.Source = "flushed" },
		"unavailable":    func(a *ArchiveCoverage) { a.OK = false },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			var a ArchiveCoverage
			if err := json.Unmarshal([]byte(report), &a); err != nil {
				t.Fatal(err)
			}
			f := Frontier{InstallationID: "fixture", WALLSN: "1/100", RecordedAt: a.CheckedAt.Add(-time.Second), Incarnation: Incarnation{SystemIdentifier: "456", TimelineID: 2}, Archive: &a}
			if mutate != nil {
				mutate(&a)
			}
			if err := f.VerifyCoverage(); (err == nil) != (mutate == nil) {
				t.Fatalf("coverage: %v", err)
			}
		})
	}
}
