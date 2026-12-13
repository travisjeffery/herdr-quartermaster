package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testSegSize = 16 << 20

func TestStoreWALLSNAndSegmentMath(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want pgLSN
		out  string
	}{
		{"0/0", 0, "0/0"},
		{"0/3020CD8", 0x3020CD8, "0/3020CD8"},
		{"0/0300E060", 0x300E060, "0/300E060"}, // zero-padded input parses
		{"1A/FF000000", 0x1AFF000000, "1A/FF000000"},
	} {
		got, err := parsePGLSN(tc.in)
		if err != nil || got != tc.want || got.String() != tc.out {
			t.Errorf("parsePGLSN(%q) = %v (%s), %v; want %#x (%s)", tc.in, uint64(got), got, err, uint64(tc.want), tc.out)
		}
	}
	for _, bad := range []string{"", "0", "/1", "1/", "x/1", "123456789/0", "0/+1", "0/0x1", "-1/0"} {
		if _, err := parsePGLSN(bad); err == nil {
			t.Errorf("parsePGLSN(%q) succeeded, want error", bad)
		}
	}

	lsn, _ := parsePGLSN("0/3020CD8")
	if seg := walSegNo(lsn, testSegSize); seg != 3 {
		t.Fatalf("walSegNo = %d, want 3", seg)
	}
	if name := walSegmentName(1, 3, testSegSize); name != "000000010000000000000003" {
		t.Fatalf("walSegmentName = %s", name)
	}
	// 16MB segments: 256 per xlogid, so segment 0x1FF is xlogid 1, seg 0xFF.
	if name := walSegmentName(2, 0x1FF, testSegSize); name != "0000000200000001000000FF" {
		t.Fatalf("walSegmentName(0x1FF) = %s", name)
	}
	if name := walSegmentName(1, 4097, 1<<20); name != "000000010000000100000001" {
		t.Fatalf("walSegmentName(1MB) = %s", name)
	}
	for _, segSize := range []int64{1 << 20, testSegSize, 1 << 30} {
		for _, segno := range []uint64{0, 1, 255, 256, 4097, 1 << 20} {
			name := walSegmentName(7, segno, segSize)
			tli, got, ok := parseWALSegmentName(name, segSize)
			if !ok || tli != 7 || got != segno {
				t.Errorf("round trip %d/%d: %s -> %d %d %v", segSize, segno, name, tli, got, ok)
			}
		}
	}
	for _, bad := range []string{"00000001000000000000000", "000000000000000000000003", "0000000100000000000001FF", "00000001000000000000000g"} {
		if _, _, ok := parseWALSegmentName(bad, testSegSize); ok {
			t.Errorf("parseWALSegmentName(%q) ok, want reject", bad)
		}
	}
	for _, n := range []int64{0, 1 << 19, 3 << 20, 1 << 31} {
		if validWALSegmentSize(n) {
			t.Errorf("validWALSegmentSize(%d) = true", n)
		}
	}
	for _, name := range []string{"000000010000000000000003", "000000010000000000000003.partial", "000000010000000000000002.00000028.backup", "00000002.history"} {
		if !storeWALFileRE.MatchString(name) {
			t.Errorf("storeWALFileRE rejects %s", name)
		}
	}
	for _, name := range []string{"../000000010000000000000003", "000000010000000000000003.gz", "RECOVERYXLOG", "00000002.history.tmp", "x"} {
		if storeWALFileRE.MatchString(name) {
			t.Errorf("storeWALFileRE accepts %s", name)
		}
	}
}

func TestStoreWALTimelineHistory(t *testing.T) {
	raw := "1\t0/3020D18\tafter LSN 0/3020CD8\n\n# comment\n2\t0/5000000\tno recovery target specified\n"
	path, err := parseWALHistory(3, raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(path) != 3 || path[0].TLI != 1 || path[1].TLI != 2 || path[2].TLI != 3 || path[2].End != 0 {
		t.Fatalf("path = %+v", path)
	}
	sw1, _ := parsePGLSN("0/3020D18")
	if path[0].End != sw1 || path[1].Begin != sw1 {
		t.Fatalf("switch point not threaded: %+v", path)
	}
	for _, tc := range []struct {
		segno uint64
		tli   uint32
	}{{1, 1}, {2, 1}, {3, 2}, {4, 2}, {5, 3}, {9, 3}} {
		if got := walTimelineForSegment(path, tc.segno, testSegSize); got != tc.tli {
			t.Errorf("segment %d read from timeline %d, want %d", tc.segno, got, tc.tli)
		}
	}
	at := func(s string) pgLSN { l, _ := parsePGLSN(s); return l }
	if !walTimelineHolds(path, 1, at("0/2000028"), at("0/2000120")) {
		t.Error("timeline 1 base before the switch should be usable")
	}
	if walTimelineHolds(path, 1, at("0/3000028"), at("0/4000000")) {
		t.Error("a timeline 1 base that ends past the switch to 2 is not usable")
	}
	if !walTimelineHolds(path, 3, at("0/6000028"), at("0/6000120")) {
		t.Error("a base on the open timeline is usable")
	}
	if walTimelineHolds(path, 4, 0, 0) {
		t.Error("a timeline not on the path is not usable")
	}
	for _, bad := range []string{"0\t0/1\tx", "3\t0/1\tx", "1\tzz\tx", "1\n", "1\t0/5\tx\n1\t0/6\tx"} {
		if _, err := parseWALHistory(3, bad); err == nil {
			t.Errorf("parseWALHistory(%q) succeeded", bad)
		}
	}
	if p, err := parseWALHistory(1, ""); err != nil || len(p) != 1 || p[0].TLI != 1 {
		t.Errorf("timeline 1 path = %+v %v", p, err)
	}
}

func writeTestArchive(t *testing.T, dir string, names ...string) storeWALArchive {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a, err := readStoreWALArchive(dir)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestStoreWALArchiveContiguity(t *testing.T) {
	dir := t.TempDir()
	a := writeTestArchive(t, dir,
		"000000010000000000000002.gz",
		"000000010000000000000003.gz",
		"000000010000000000000003.00000028.backup",
		"000000010000000000000004", // a raw copy counts too
		"000000010000000000000006.gz",
		".qm-wal-000000010000000000000005-1.tmp", // in-progress temp file: ignored
		"README",
	)
	path := []walTimeline{{TLI: 1}}
	last, ok, missing := a.archivedThrough(path, 2, testSegSize)
	if !ok || last != 4 || missing != "000000010000000000000005" {
		t.Fatalf("archivedThrough = %d %v %s, want 4 true ...05", last, ok, missing)
	}
	if _, ok, missing := a.archivedThrough(path, 1, testSegSize); ok || missing != "000000010000000000000001" {
		t.Fatalf("archive missing the start segment reported ok=%v missing=%s", ok, missing)
	}

	// Across a switch from timeline 1 to 2 inside segment 4: segment 4 must
	// come from timeline 2 (the timeline 1 copy holds abandoned WAL).
	dir2 := t.TempDir()
	a2 := writeTestArchive(t, dir2,
		"000000010000000000000003.gz",
		"000000010000000000000004.gz",
		"00000002.history",
		"000000010000000000000004.partial.gz",
		"000000020000000000000005.gz",
	)
	if err := os.WriteFile(filepath.Join(dir2, "00000002.history"), []byte("1\t0/4000100\tafter LSN 0/40000C8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p2, err := a2.timelinePath(2)
	if err != nil {
		t.Fatal(err)
	}
	if last, ok, missing := a2.archivedThrough(p2, 3, testSegSize); !ok || last != 3 || missing != "000000020000000000000004" {
		t.Fatalf("across the switch: %d %v %s, want 3 true ...20004", last, ok, missing)
	}
	if err := os.WriteFile(filepath.Join(dir2, "000000020000000000000004.gz"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a2, _ = readStoreWALArchive(dir2)
	if last, ok, _ := a2.archivedThrough(p2, 3, testSegSize); !ok || last != 5 {
		t.Fatalf("with timeline 2's switch segment: last=%d ok=%v, want 5", last, ok)
	}
	if got, err := a2.latestTimeline(1, mustLSN(t, "0/2000028"), mustLSN(t, "0/2000100")); err != nil || got != 2 {
		t.Fatalf("latestTimeline(1) = %d, %v; want 2", got, err)
	}
	// An alternative descendant makes 'latest' ambiguous.
	if err := os.WriteFile(filepath.Join(dir2, "00000004.history"), []byte("1\t0/4000100\tx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a2, _ = readStoreWALArchive(dir2)
	if got, err := a2.latestTimeline(1, mustLSN(t, "0/2000028"), mustLSN(t, "0/2000100")); err == nil {
		t.Fatalf("latestTimeline(1) accepted competing branches as %d", got)
	}
	if _, err := a2.timelinePath(3); err == nil {
		t.Fatal("timelinePath(3) without 00000003.history succeeded")
	}

	// Duplicates and non-regular entries fail closed.
	dir3 := t.TempDir()
	writeTestArchive(t, dir3, "000000010000000000000002")
	if err := os.WriteFile(filepath.Join(dir3, "000000010000000000000002.gz"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readStoreWALArchive(dir3); err == nil || !strings.Contains(err.Error(), "both") {
		t.Fatalf("raw+gz duplicate: %v", err)
	}
	dir4 := t.TempDir()
	if err := os.Symlink("/etc/hostname", filepath.Join(dir4, "000000010000000000000002.gz")); err != nil {
		t.Fatal(err)
	}
	if _, err := readStoreWALArchive(dir4); err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("symlinked segment: %v", err)
	}
}

func gunzipFile(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(gz); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestStoreWALPushDurableAtomicNonClobbering(t *testing.T) {
	root := t.TempDir()
	archive := filepath.Join(root, "arch")
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	pgwal := filepath.Join(root, "pg_wal")
	if err := os.Mkdir(pgwal, 0o700); err != nil {
		t.Fatal(err)
	}
	uid := os.Getuid()
	seg := "000000010000000000000003"
	segData := bytes.Repeat([]byte("wal-record "), 100_000)
	segData = append(segData, make([]byte, 1<<20)...) // zero tail, like a forced switch
	src := filepath.Join(pgwal, seg)
	if err := os.WriteFile(src, segData, 0o600); err != nil {
		t.Fatal(err)
	}

	out, err := storeWALPush(archive, src, seg, uid)
	if err != nil || out != "archived" {
		t.Fatalf("push: %q %v", out, err)
	}
	stored := filepath.Join(archive, seg+".gz")
	if got := gunzipFile(t, stored); !bytes.Equal(got, segData) {
		t.Fatal("archived segment does not decompress to the source")
	}
	if fi, _ := os.Stat(stored); fi.Mode().Perm() != 0o600 || fi.Size() >= int64(len(segData)) {
		t.Fatalf("stored file mode %v size %d (source %d)", fi.Mode().Perm(), fi.Size(), len(segData))
	}
	before, _ := os.ReadFile(stored)

	// Archiving the same file again (PostgreSQL retries after a crash) succeeds.
	if out, err := storeWALPush(archive, src, seg, uid); err != nil || !strings.HasPrefix(out, "already archived") {
		t.Fatalf("identical re-push: %q %v", out, err)
	}
	// Different content under the same name is refused and the archived copy kept.
	other := filepath.Join(pgwal, "other")
	if err := os.WriteFile(other, append([]byte("X"), segData[1:]...), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(archive, other, seg, uid); err == nil || !strings.Contains(err.Error(), "different content") {
		t.Fatalf("conflicting push: %v", err)
	}
	if after, _ := os.ReadFile(stored); !bytes.Equal(before, after) {
		t.Fatal("conflicting push changed the archived segment")
	}
	// A corrupt archived copy is refused too, never replaced.
	if err := os.WriteFile(filepath.Join(archive, "000000010000000000000004.gz"), []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(archive, src, "000000010000000000000004", uid); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("push over a corrupt copy: %v", err)
	}
	// A raw identical copy (e.g. copied by hand) counts as archived.
	raw := "000000010000000000000005"
	if err := os.WriteFile(filepath.Join(archive, raw), segData, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := storeWALPush(archive, src, raw, uid); err != nil || !strings.HasPrefix(out, "already") {
		t.Fatalf("raw identical: %q %v", out, err)
	}
	if _, err := os.Lstat(filepath.Join(archive, raw+".gz")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("pushed a .gz next to an identical raw copy")
	}

	// History and backup history files are stored raw, readable as text.
	hist := filepath.Join(pgwal, "00000002.history")
	if err := os.WriteFile(hist, []byte("1\t0/3020D18\tafter LSN 0/3020CD8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(archive, hist, "00000002.history", uid); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(archive, "00000002.history")); !strings.HasPrefix(string(got), "1\t0/3020D18") {
		t.Fatalf("history stored as %q", got)
	}

	// Relative source paths resolve against the working directory (PGDATA).
	t.Chdir(root)
	seg6 := "000000010000000000000006"
	if err := os.WriteFile(filepath.Join(pgwal, seg6), []byte("six"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(archive, "pg_wal/"+seg6, seg6, uid); err != nil {
		t.Fatalf("relative %%p: %v", err)
	}

	for _, bad := range []string{"../000000010000000000000007", "RECOVERYXLOG", "000000010000000000000007/x", ""} {
		if _, err := storeWALPush(archive, src, bad, uid); err == nil {
			t.Errorf("push as %q succeeded", bad)
		}
	}
	if _, err := storeWALPush("arch", src, "000000010000000000000008", uid); err == nil {
		t.Error("relative archive dir accepted")
	}
	if _, err := storeWALPush(archive, filepath.Join(pgwal, "missing"), "000000010000000000000009", uid); err == nil {
		t.Error("missing source accepted")
	}
	// The archive dir must be the private 0700 directory store init made.
	if err := os.Chmod(archive, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(archive, src, "00000001000000000000000A", uid); err == nil || !strings.Contains(err.Error(), "0700") {
		t.Fatalf("0755 archive: %v", err)
	}
	_ = os.Chmod(archive, 0o700)
	link := filepath.Join(root, "link")
	if err := os.Symlink(archive, link); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(link, src, "00000001000000000000000B", uid); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlinked archive dir: %v", err)
	}

	entries, _ := os.ReadDir(archive)
	for _, ent := range entries {
		if strings.HasPrefix(ent.Name(), ".") {
			t.Errorf("temp file left behind: %s", ent.Name())
		}
	}
}

// pgSubstitute expands archive/restore command placeholders as PostgreSQL
// does (%p, %f, %%).
func pgSubstitute(cmd, p, f string) string {
	var b strings.Builder
	for i := 0; i < len(cmd); i++ {
		if cmd[i] == '%' && i+1 < len(cmd) {
			switch cmd[i+1] {
			case 'p':
				b.WriteString(p)
				i++
				continue
			case 'f':
				b.WriteString(f)
				i++
				continue
			case '%':
				b.WriteByte('%')
				i++
				continue
			}
		}
		b.WriteByte(cmd[i])
	}
	return b.String()
}

func TestStoreWALRestoreCommandExitCodes(t *testing.T) {
	gzipBin, err := exec.LookPath("gzip")
	if err != nil {
		t.Skip("gzip not installed")
	}
	cpBin, err := exec.LookPath("cp")
	if err != nil {
		t.Skip("cp not installed")
	}
	root := t.TempDir()
	archive := filepath.Join(root, "arch dir") // a space survives the quoting
	if err := os.Mkdir(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	pgwal := filepath.Join(root, "pg_wal")
	if err := os.Mkdir(pgwal, 0o700); err != nil {
		t.Fatal(err)
	}
	segData := bytes.Repeat([]byte{7}, 4096)
	src := filepath.Join(root, "src")
	if err := os.WriteFile(src, segData, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := storeWALPush(archive, src, "000000010000000000000003", os.Getuid()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archive, "00000002.history"), []byte("hist\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archive, "000000010000000000000004.gz"), []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "qm-required-wal"), []byte("000000010000000000000007\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := storeWALRestoreCommand(archive, gzipBin, cpBin)
	run := func(f string) (int, []byte) {
		t.Helper()
		dst := "pg_wal/RECOVERYXLOG"
		_ = os.Remove(filepath.Join(root, dst))
		c := exec.Command("/bin/sh", "-c", pgSubstitute(cmd, dst, f))
		c.Dir = root
		_ = c.Run()
		got, _ := os.ReadFile(filepath.Join(root, dst))
		return c.ProcessState.ExitCode(), got
	}
	if code, got := run("000000010000000000000003"); code != 0 || !bytes.Equal(got, segData) {
		t.Fatalf("compressed segment: exit %d, %d bytes", code, len(got))
	}
	if code, got := run("00000002.history"); code != 0 || string(got) != "hist\n" {
		t.Fatalf("raw history: exit %d %q", code, got)
	}
	if code, _ := run("000000010000000000000009"); code != 1 {
		t.Fatalf("missing file: exit %d, want 1 (end of archive)", code)
	}
	if code, _ := run("000000010000000000000007"); code != storeWALRestoreFatalExit {
		t.Fatalf("missing required file: exit %d, want fatal", code)
	}
	if code, _ := run("000000010000000000000004"); code != storeWALRestoreFatalExit {
		t.Fatalf("corrupt file: exit %d, want %d (abort recovery)", code, storeWALRestoreFatalExit)
	}
}

func TestStoreWALRenderedConfig(t *testing.T) {
	paths := storePaths{
		DataDir: "/home/alice/.local/share/quartermaster/pg", PGData: "/home/alice/.local/share/quartermaster/pg/pg18",
		BackupDir: "/mnt/backup/qm/backups", ConfigDir: "/home/alice/.config/quartermaster/pg",
		SocketDir: "/run/user/1000/qm-pg", Database: "quartermaster", Port: 5432, PGMajor: 18,
	}
	if conf := parsePGConf(renderPostgreSQLConf(paths, true)); conf["archive_mode"] != "" || conf["archive_command"] != "" {
		t.Fatalf("unconfigured store rendered archiving: %v", conf)
	}
	paths.ArchiveDir = "/mnt/backup/qm/wal"
	paths.WALHelper = "/home/alice/.local/bin/quartermaster"
	if conf := parsePGConf(renderPostgreSQLConf(paths, true)); conf["archive_mode"] != "on" || conf["archive_timeout"] != "60s" {
		t.Fatalf("no recorded archive_timeout should render the 60s default: %v", conf)
	}
	paths.ArchiveTimeoutSec = 30
	text := renderPostgreSQLConf(paths, true)
	conf := parsePGConf(text)
	wantCmd := `'"/home/alice/.local/bin/quartermaster" store wal push --archive-dir "/mnt/backup/qm/wal" %p %f'`
	if conf["archive_mode"] != "on" || conf["archive_command"] != wantCmd || conf["archive_timeout"] != "30s" {
		t.Fatalf("archiving rendered as mode=%q command=%q timeout=%q", conf["archive_mode"], conf["archive_command"], conf["archive_timeout"])
	}
	// store tls still finds its anchors exactly once.
	if _, err := withStoreTLSServerConf(text, paths, nil); err != nil {
		t.Fatalf("store tls anchors with archiving: %v", err)
	}
	if got := pgSubstitute(storeWALArchiveCommand(paths), "pg_wal/000000010000000000000003", "000000010000000000000003"); got != `"/home/alice/.local/bin/quartermaster" store wal push --archive-dir "/mnt/backup/qm/wal" pg_wal/000000010000000000000003 000000010000000000000003` {
		t.Fatalf("expanded archive_command = %s", got)
	}

	for _, bad := range []string{"relative/wal", "/mnt/it's", `/mnt/"x"`, "/mnt/$HOME", "/mnt/50%", "/mnt/a\nb", "/mnt/`id`", `/mnt/back\slash`} {
		if err := validateStoreWALShellPath("archive dir", bad); err == nil {
			t.Errorf("validateStoreWALShellPath(%q) accepted", bad)
		}
	}
	if err := validateStoreWALShellPath("archive dir", "/Volumes/Backup Disk/qm-wal_1.2@x+y,z:w=v"); err != nil {
		t.Errorf("safe path rejected: %v", err)
	}
}

func TestStoreWALPathsFromClusterMeta(t *testing.T) {
	root := t.TempDir()
	p := platformEnv{
		goos:    "linux",
		homeDir: func() (string, error) { return root, nil },
		getuid:  func() int { return os.Getuid() },
		getenv:  fakeEnv(nil),
	}
	flags := storePathFlags{dataDir: filepath.Join(root, "d"), configDir: filepath.Join(root, "c"), socketDir: filepath.Join(root, "s"), database: "quartermaster", port: 5432}
	got, err := resolveStorePathsOn(p, flags, 18)
	if err != nil || got.ArchiveDir != "" || got.WALHelper != "" {
		t.Fatalf("no cluster.json: %+v %v", got, err)
	}
	if err := os.MkdirAll(flags.configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeMeta := func(m storeClusterMeta) {
		raw, _ := json.Marshal(m)
		if err := os.WriteFile(filepath.Join(flags.configDir, "cluster.json"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMeta(storeClusterMeta{Version: 1, InstallationID: "qm-x", WALArchive: &storeWALArchiveConfig{ArchiveDir: "/mnt/b/wal", Helper: "/opt/qm/quartermaster", ArchiveTimeoutSec: 45}})
	got, err = resolveStorePathsOn(p, flags, 18)
	if err != nil || got.ArchiveDir != "/mnt/b/wal" || got.WALHelper != "/opt/qm/quartermaster" || got.ArchiveTimeoutSec != 45 {
		t.Fatalf("recorded archive not picked up: %+v %v", got, err)
	}
	flags.archiveDir = "/mnt/c/wal"
	if got, err = resolveStorePathsOn(p, flags, 18); err != nil || got.ArchiveDir != "/mnt/c/wal" || got.WALHelper != "/opt/qm/quartermaster" {
		t.Fatalf("--archive-dir should override the recorded dir: %+v %v", got, err)
	}
	flags.archiveDir = "/mnt/$x"
	if _, err := resolveStorePathsOn(p, flags, 18); err == nil {
		t.Fatal("unsafe --archive-dir accepted")
	}
	flags.archiveDir = ""
	writeMeta(storeClusterMeta{Version: 1, WALArchive: &storeWALArchiveConfig{ArchiveDir: "/mnt/b/wal", Helper: "/opt/'qm'"}})
	if _, err := resolveStorePathsOn(p, flags, 18); err == nil {
		t.Fatal("unsafe recorded helper accepted")
	}
	// A malformed cluster.json is left to the callers that load it.
	if err := os.WriteFile(filepath.Join(flags.configDir, "cluster.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveStorePathsOn(p, flags, 18); err != nil || got.ArchiveDir != "" {
		t.Fatalf("malformed cluster.json: %+v %v", got, err)
	}
}

func TestStoreWALEvaluateServer(t *testing.T) {
	paths := storePaths{ArchiveDir: "/mnt/b/wal", WALHelper: "/opt/qm/quartermaster", ArchiveTimeoutSec: 60}
	t0 := time.Date(2026, 12, 11, 5, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	archive := storeWALArchive{Dir: paths.ArchiveDir, files: map[string]string{"000000010000000000000003": "000000010000000000000003.gz"}}
	good := storeWALSnapshot{
		ArchiveMode: "on", ArchiveCommand: storeWALArchiveCommand(paths), ArchiveTimeoutS: 60,
		ArchivedCount: 3, LastArchivedWAL: "000000010000000000000003", LastArchivedTime: &t1,
	}
	if checks := evaluateStoreWALServer(good, paths, archive, nil); !storeChecksOK(checks) {
		t.Fatalf("healthy archiving failed: %+v", checks)
	}
	recovered := good
	recovered.FailedCount, recovered.LastFailedWAL, recovered.LastFailedTime = 2, "000000010000000000000002", &t0
	if checks := evaluateStoreWALServer(recovered, paths, archive, nil); !storeChecksOK(checks) {
		t.Fatalf("an archiver that failed and then succeeded is healthy: %+v", checks)
	}
	fresh := good
	fresh.ArchivedCount, fresh.LastArchivedWAL, fresh.LastArchivedTime = 0, "", nil
	if checks := evaluateStoreWALServer(fresh, paths, archive, nil); !storeChecksOK(checks) {
		t.Fatalf("nothing archived yet, no failures: %+v", checks)
	}

	cases := map[string]func(*storeWALSnapshot){
		"wal_archive_mode":    func(s *storeWALSnapshot) { s.ArchiveMode = "off" },
		"wal_archive_command": func(s *storeWALSnapshot) { s.ArchiveCommand = "cp %p /elsewhere/%f" },
		"wal_archive_timeout": func(s *storeWALSnapshot) { s.ArchiveTimeoutS = 0 },
		"wal_archiver": func(s *storeWALSnapshot) {
			later := t1.Add(time.Second)
			s.FailedCount, s.LastFailedWAL, s.LastFailedTime = 1, "000000010000000000000004", &later
		},
		"wal_archive_latest": func(s *storeWALSnapshot) { s.LastArchivedWAL = "000000010000000000000009" },
	}
	for name, mutate := range cases {
		s := good
		mutate(&s)
		if checks := evaluateStoreWALServer(s, paths, archive, nil); !hasFailedCheck(checks, name) {
			t.Errorf("%s: want a failure, got %+v", name, checks)
		}
	}
	lib := good
	lib.ArchiveLibrary = "basic_archive"
	if checks := evaluateStoreWALServer(lib, paths, archive, nil); !hasFailedCheck(checks, "wal_archive_command") {
		t.Error("archive_library overriding the managed command passed")
	}
	neverOK := fresh
	neverOK.FailedCount, neverOK.LastFailedWAL, neverOK.LastFailedTime = 1, "000000010000000000000001", &t0
	if checks := evaluateStoreWALServer(neverOK, paths, archive, nil); !hasFailedCheck(checks, "wal_archiver") {
		t.Error("an archiver that has only ever failed passed")
	}
	if checks := evaluateStoreWALServer(good, paths, archive, errors.New("read WAL archive: boom")); !hasFailedCheck(checks, "wal_archive_latest") {
		t.Error("unreadable archive passed")
	}
}

func TestStoreWALLayoutFailureDomains(t *testing.T) {
	root := t.TempDir()
	paths := storePaths{
		PGData:     filepath.Join(root, "pg18"),
		BackupDir:  filepath.Join(root, "backups"),
		ArchiveDir: filepath.Join(root, "wal"),
		WALHelper:  "/opt/qm/quartermaster",
	}
	status := filepath.Join(paths.PGData, "pg_wal", "archive_status")
	for _, d := range []string{status, paths.BackupDir, paths.ArchiveDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	uid := os.Getuid()
	now := time.Now()

	rep := &storeWALReport{Required: true}
	if checks := checkStoreWALLayout(rep, paths, uid, false, now); !hasFailedCheck(checks, "wal_archive") {
		t.Fatalf("unconfigured: %+v", checks)
	}

	rep = &storeWALReport{Required: true, Configured: true}
	checks := checkStoreWALLayout(rep, paths, uid, false, now)
	if !hasFailedCheck(checks, "archive_failure_domain") || !hasFailedCheck(checks, "backup_failure_domain") || rep.layoutOK {
		t.Fatalf("same device should fail closed: %+v", checks)
	}
	if rep.FailureDomain.ArchiveSeparate || rep.FailureDomain.ArchiveDev != rep.FailureDomain.PGDataDev {
		t.Fatalf("failure domain %+v", rep.FailureDomain)
	}

	rep = &storeWALReport{Required: true, Configured: true}
	checks = checkStoreWALLayout(rep, paths, uid, true, now)
	if !storeChecksOK(checks) || rep.FailureDomain.Override != "operator" || !rep.layoutOK {
		t.Fatalf("--allow-same-device: %+v %+v", checks, rep.FailureDomain)
	}
	for _, c := range checks {
		if c.Name == "archive_failure_domain" && !strings.Contains(c.Detail, "NOT protected") {
			t.Errorf("override detail %q does not say it is unprotected", c.Detail)
		}
	}

	storeWALTestOnlySameDevice = true
	rep = &storeWALReport{Required: true, Configured: true}
	checks = checkStoreWALLayout(rep, paths, uid, false, now)
	storeWALTestOnlySameDevice = false
	if !storeChecksOK(checks) || rep.FailureDomain.Override != "test-only" {
		t.Fatalf("test-only override: %+v %+v", checks, rep.FailureDomain)
	}

	// A segment waiting longer than the limit means a stuck archiver.
	ready := filepath.Join(status, "000000010000000000000003.ready")
	if err := os.WriteFile(ready, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rep = &storeWALReport{Required: true, Configured: true}
	if checks := checkStoreWALLayout(rep, paths, uid, true, now); hasFailedCheck(checks, "wal_archive_backlog") || rep.ReadySegments != 1 {
		t.Fatalf("fresh .ready: %+v", checks)
	}
	old := now.Add(-storeWALReadyMaxAge - time.Minute)
	if err := os.Chtimes(ready, old, old); err != nil {
		t.Fatal(err)
	}
	rep = &storeWALReport{Required: true, Configured: true}
	if checks := checkStoreWALLayout(rep, paths, uid, true, now); !hasFailedCheck(checks, "wal_archive_backlog") {
		t.Fatalf("stale .ready: %+v", checks)
	}
	_ = os.Remove(ready)

	inside := paths
	inside.ArchiveDir = filepath.Join(paths.PGData, "wal")
	if err := os.Mkdir(inside.ArchiveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rep = &storeWALReport{Required: true, Configured: true}
	if checks := checkStoreWALLayout(rep, inside, uid, true, now); !hasFailedCheck(checks, "wal_archive_dir") {
		t.Fatalf("archive inside PGDATA: %+v", checks)
	}
	if err := os.Chmod(paths.ArchiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rep = &storeWALReport{Required: true, Configured: true}
	if checks := checkStoreWALLayout(rep, paths, uid, true, now); !hasFailedCheck(checks, "wal_archive_dir") {
		t.Fatalf("0755 archive dir: %+v", checks)
	}
}

func TestStoreWALBackupLabelAndManifest(t *testing.T) {
	label, err := parsePGBackupLabel("START WAL LOCATION: 0/2000028 (file 000000010000000000000002)\nCHECKPOINT LOCATION: 0/2000080\nBACKUP METHOD: streamed\nBACKUP FROM: primary\nSTART TIME: 2026-12-11 01:13:52 EST\nLABEL: quartermaster qm-base-x\nSTART TIMELINE: 1\n")
	if err != nil {
		t.Fatal(err)
	}
	if label.StartLSN.String() != "0/2000028" || label.CheckpointLSN.String() != "0/2000080" || label.Timeline != 1 || label.StartWAL != "000000010000000000000002" {
		t.Fatalf("label = %+v", label)
	}
	if _, err := parsePGBackupLabel("CHECKPOINT LOCATION: 0/2000080\n"); err == nil {
		t.Fatal("incomplete backup_label accepted")
	}
	tli, start, end, err := parsePGBackupManifestWAL([]byte(`{"PostgreSQL-Backup-Manifest-Version": 2, "WAL-Ranges": [{"Timeline": 1, "Start-LSN": "0/2000028", "End-LSN": "0/2000120"}]}`))
	if err != nil || tli != 1 || start.String() != "0/2000028" || end.String() != "0/2000120" {
		t.Fatalf("manifest WAL = %d %s %s %v", tli, start, end, err)
	}
	if _, _, _, err := parsePGBackupManifestWAL([]byte(`{"WAL-Ranges": [{"Timeline": 1, "Start-LSN": "0/1", "End-LSN": "0/2"}, {"Timeline": 2, "Start-LSN": "0/2", "End-LSN": "0/3"}]}`)); err == nil {
		t.Fatal("a backup across a timeline switch was accepted")
	}

	auto := storeRecoverAutoConf(storeBaseBackupManifest{ID: "qm-base-x"}, storeRecoverResult{Target: "lsn", TargetLSN: "0/3020CD8", TargetTimeline: "latest", ArchiveModeOff: true}, `f="/mnt/w/%f"; exit 1`, time.Unix(0, 0).UTC())
	conf := parsePGConf(auto)
	if conf["restore_command"] != `'f="/mnt/w/%f"; exit 1'` || conf["recovery_target_lsn"] != "'0/3020CD8'" || conf["recovery_target_inclusive"] != "on" ||
		conf["recovery_target_action"] != "'promote'" || conf["recovery_target_timeline"] != "'latest'" || conf["archive_mode"] != "off" {
		t.Fatalf("recovery settings = %v", conf)
	}
	// A stale target inherited from the cluster's own postgresql.auto.conf
	// must not survive: every target parameter is reset, the last one wins.
	stale := "recovery_target_lsn = '0/1000000'\nrecovery_target_name = 'old'\n"
	latest := parsePGConf(stale + storeRecoverAutoConf(storeBaseBackupManifest{ID: "qm-base-x"}, storeRecoverResult{Target: "latest", TargetTimeline: "latest"}, "true", time.Unix(0, 0).UTC()))
	for _, k := range []string{"recovery_target", "recovery_target_name", "recovery_target_time", "recovery_target_xid", "recovery_target_lsn"} {
		if latest[k] != "''" {
			t.Errorf("latest recovery leaves %s = %q", k, latest[k])
		}
	}
	if latest["archive_mode"] != "" {
		t.Errorf("recovery into the store set archive_mode = %q", latest["archive_mode"])
	}
}

func TestStoreWALDefaultHelperRefusesTestBinary(t *testing.T) {
	p := platformEnv{goos: "linux", homeDir: func() (string, error) { return t.TempDir(), nil }, getenv: fakeEnv(nil)}
	if bin, err := defaultStoreWALHelper(p); err == nil {
		t.Fatalf("defaultStoreWALHelper in a test binary = %q, want an error (it would run the test suite per segment)", bin)
	}
}

func TestStoreWALLatestTimelineAbandonedBranches(t *testing.T) {
	writeFile := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Case 1: Base backup on timeline 2 (0/4000000..0/4000100). An abandoned
	// prior PITR forked from timeline 1 into timeline 3 (unrelated lineage).
	dir1 := t.TempDir()
	writeFile(dir1, "00000002.history", "1\t0/3000000\tpromoted\n")
	writeFile(dir1, "00000003.history", "1\t0/2500000\tabandoned pitr\n")
	writeFile(dir1, "000000030000000000000002.gz", "seg")
	a1, err := readStoreWALArchive(dir1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a1.latestTimeline(2, mustLSN(t, "0/4000000"), mustLSN(t, "0/4000100")); err != nil || got != 2 {
		t.Fatalf("abandoned sibling without successor: got %d, %v; want 2", got, err)
	}
	// Adding a linear successor timeline 4 on timeline 2's branch selects 4.
	writeFile(dir1, "00000004.history", "1\t0/3000000\tpromoted\n2\t0/5000000\tsecond promotion\n")
	a1, err = readStoreWALArchive(dir1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a1.latestTimeline(2, mustLSN(t, "0/4000000"), mustLSN(t, "0/4000100")); err != nil || got != 4 {
		t.Fatalf("abandoned sibling with linear successor: got %d, %v; want 4", got, err)
	}
	// If the abandoned branch loses its history file, fail closed: we can no
	// longer prove where timeline 3 forked.
	if err := os.Remove(filepath.Join(dir1, "00000003.history")); err != nil {
		t.Fatal(err)
	}
	a1, err = readStoreWALArchive(dir1)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a1.latestTimeline(2, mustLSN(t, "0/4000000"), mustLSN(t, "0/4000100")); err == nil || !strings.Contains(err.Error(), "00000003.history") {
		t.Fatalf("unlinked higher timeline accepted: got %d, %v", got, err)
	}

	// Case 2: Abandoned PITR forked from timeline 1 at 0/3000000 (timeline 2)
	// before a newer timeline-1 base backup (0/5000000..0/5000100).
	dir2 := t.TempDir()
	writeFile(dir2, "00000002.history", "1\t0/3000000\tabandoned pitr\n")
	a2, err := readStoreWALArchive(dir2)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a2.latestTimeline(1, mustLSN(t, "0/5000000"), mustLSN(t, "0/5000100")); err != nil || got != 1 {
		t.Fatalf("pre-base abandoned fork: got %d, %v; want 1", got, err)
	}
	// A later promotion on timeline 1 after the base selects timeline 3, while
	// an older base before both forks still sees competing branches (2 vs 3).
	writeFile(dir2, "00000003.history", "1\t0/6000000\tactive promotion\n")
	a2, err = readStoreWALArchive(dir2)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := a2.latestTimeline(1, mustLSN(t, "0/5000000"), mustLSN(t, "0/5000100")); err != nil || got != 3 {
		t.Fatalf("pre-base abandoned fork + post-base successor: got %d, %v; want 3", got, err)
	}
	if got, err := a2.latestTimeline(1, mustLSN(t, "0/2000000"), mustLSN(t, "0/2000100")); err == nil || !strings.Contains(err.Error(), "competing branches") {
		t.Fatalf("older base before both forks should refuse competing branches: got %d, %v", got, err)
	}
}

func TestStoreWALParsePGWALDumpStatsRange(t *testing.T) {
	sample := "WAL statistics between 0/2000028 and 0/20000B0:\nType N (%)\nXLOG 1 (100.00)\n"
	start, end, found, err := parsePGWALDumpStatsRange(sample)
	if err != nil || !found || start != mustLSN(t, "0/2000028") || end != mustLSN(t, "0/20000B0") {
		t.Fatalf("valid stats: %s..%s found=%v err=%v", start, end, found, err)
	}
	padded := "WAL statistics between 0/0300E060 and 0/0300E0A8:\n"
	start, end, found, err = parsePGWALDumpStatsRange(padded)
	if err != nil || !found || start != mustLSN(t, "0/300E060") || end != mustLSN(t, "0/300E0A8") {
		t.Fatalf("padded stats: %s..%s found=%v err=%v", start, end, found, err)
	}
	if _, _, found, err := parsePGWALDumpStatsRange("  \n\t "); err != nil || found {
		t.Fatalf("empty stdout: found=%v err=%v", found, err)
	}
	for _, bad := range []string{
		"WAL statistics between 0/20000B0 and 0/2000028:\n",
		"WAL statistics between 0/2000028 and 0/2000028:\n",
		"WAL statistics between 0/0 and 0/10:\n",
		"WAL statistics between 0/2000028:\n",
		"WAL statistics between zz and 0/10:\n",
		"unexpected line\n",
	} {
		if _, _, _, err := parsePGWALDumpStatsRange(bad); err == nil {
			t.Errorf("parsePGWALDumpStatsRange(%q) succeeded, want error", bad)
		}
	}
}
