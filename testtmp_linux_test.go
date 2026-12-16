//go:build linux

package main

import (
	"os"
	"syscall"

	"github.com/travisjeffery/herdr-quartermaster/internal/testleak"
)

const (
	linuxTmpfsMagic  = 0x01021994
	linuxStatfsRO    = 1 // ST_RDONLY
	linuxStatfsNoExc = 8 // ST_NOEXEC
	minFastTmpBytes  = 256 << 20
)

// initFastTestTmpDir routes ephemeral per-test scratch directories (t.TempDir /
// os.MkdirTemp) onto an exec-capable tmpfs when the inherited TMPDIR lives on a
// disk-backed filesystem. Durable production atomic writes call fsync+dir-fsync
// heavily during tests; running ephemeral test scratch directories on tmpfs
// avoids disk-barrier stalls without altering any production code path or test
// assertion. Set QM_TEST_KEEP_TMPDIR=1 to opt out.
func initFastTestTmpDir() func() {
	if os.Getenv("QM_TEST_KEEP_TMPDIR") != "" {
		return func() {}
	}
	if isExecTmpfsWithSpace(os.TempDir(), minFastTmpBytes) {
		return func() {}
	}
	for _, cand := range []string{"/tmp", "/dev/shm"} {
		if !isExecTmpfsWithSpace(cand, minFastTmpBytes) {
			continue
		}
		// Keep the prefix single-character so nested t.TempDir() paths stay
		// well under the 100-byte Unix domain socket path limit.
		dir, err := os.MkdirTemp(cand, "q")
		if err != nil {
			continue
		}
		if err := os.Setenv("TMPDIR", dir); err != nil {
			_ = os.RemoveAll(dir)
			continue
		}
		testleak.Track(dir)
		return func() { _ = os.RemoveAll(dir) }
	}
	return func() {}
}

func isExecTmpfsWithSpace(dir string, minBytes uint64) bool {
	if dir == "" {
		return false
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(dir, &st); err != nil {
		return false
	}
	if int64(st.Type) != linuxTmpfsMagic {
		return false
	}
	if int64(st.Flags)&(linuxStatfsRO|linuxStatfsNoExc) != 0 {
		return false
	}
	if st.Bsize <= 0 {
		return false
	}
	bsize := uint64(st.Bsize)
	needBlocks := (minBytes + bsize - 1) / bsize
	return uint64(st.Bavail) >= needBlocks
}
