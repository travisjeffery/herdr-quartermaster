package postgres

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestReopenSourceWALCoverage(t *testing.T) {
	const report = `{"format":"quartermaster-store-wal-status/v1","ok":true,"media_loss_protected":true,"installation_id":"fixture","system_identifier":"456","timeline":2,"flushed_lsn":"1/101","archived_lsn":"1/200","checked_at":"2030-06-01T12:00:01Z","ack":{"source":"argument","lsn":"1/100","covered":true},"base_backup":{"id":"base-fixture","timeline":1,"start_lsn":"1/10","stop_lsn":"1/30"}}`
	cases := map[string]struct {
		mutate  func(*ArchiveCoverage)
		wantOK  bool
		wantErr string
	}{
		"covered":                {wantOK: true},
		"ack equals base stop":   {mutate: func(a *ArchiveCoverage) { a.Base.Stop = "1/100" }, wantOK: true},
		"ack equals flushed":     {mutate: func(a *ArchiveCoverage) { a.Flushed = "1/100" }, wantOK: true},
		"archived just past ack": {mutate: func(a *ArchiveCoverage) { a.Archived = "1/101" }, wantOK: true},
		"same device":            {mutate: func(a *ArchiveCoverage) { a.Protected = false }},
		"override":               {mutate: func(a *ArchiveCoverage) { a.Override = "operator" }},
		"foreign source":         {mutate: func(a *ArchiveCoverage) { a.SystemIdentifier = "789" }},
		"wrong timeline":         {mutate: func(a *ArchiveCoverage) { a.Timeline++ }},
		"no base":                {mutate: func(a *ArchiveCoverage) { a.Base = nil }},
		"future base":            {mutate: func(a *ArchiveCoverage) { a.Base.Stop = "1/180" }},
		"earlier fence":          {mutate: func(a *ArchiveCoverage) { a.CheckedAt = a.CheckedAt.Add(-time.Hour) }},
		"wrong ack":              {mutate: func(a *ArchiveCoverage) { a.Ack.LSN = "1/FF" }},
		"not covered":            {mutate: func(a *ArchiveCoverage) { a.Archived = "1/FF" }, wantErr: "invalid or uncovered LSN interval"},
		"ack equals archived":    {mutate: func(a *ArchiveCoverage) { a.Archived = "1/100" }, wantErr: "invalid or uncovered LSN interval"},
		"ack past flushed":       {mutate: func(a *ArchiveCoverage) { a.Flushed = "1/FF" }, wantErr: "invalid or uncovered LSN interval"},
		"ambiguous ack":          {mutate: func(a *ArchiveCoverage) { a.Ack.Source = "flushed" }},
		"unavailable":            {mutate: func(a *ArchiveCoverage) { a.OK = false }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var a ArchiveCoverage
			if err := json.Unmarshal([]byte(report), &a); err != nil {
				t.Fatal(err)
			}
			f := Frontier{InstallationID: "fixture", WALLSN: "1/100", RecordedAt: a.CheckedAt.Add(-time.Second), Incarnation: Incarnation{SystemIdentifier: "456", TimelineID: 2}, Archive: &a}
			if tc.mutate != nil {
				tc.mutate(&a)
			}
			err := f.VerifyCoverage()
			if (err == nil) != tc.wantOK {
				t.Fatalf("VerifyCoverage() = %v, wantOK=%v", err, tc.wantOK)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("VerifyCoverage() err = %v, want substring %q", err, tc.wantErr)
			}
		})
	}
}
