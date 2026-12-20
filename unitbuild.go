package main

import (
	"debug/buildinfo"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
)

// Which build a running quartermaster process runs, against the installed
// binary. An install replaces bin/quartermaster on disk, but a long-running
// process (the ticker, the web server, the desk daemon, the executor,
// quartermaster-exec) keeps running the build it started with until it is
// restarted. Here each one is compared with the installed binary:
//   - On Linux, /proc/<pid>/exe is the very file the process runs, still
//     readable after an install replaced it: it is current when it is the
//     installed file itself, and its build info (vcs revision, commit time,
//     dirty tree) is read from it either way.
//   - Elsewhere, only a process that recorded its own build (quartermaster-exec
//     in exec.json) can be compared, by vcs revision.

// binaryBuild is what a quartermaster binary says of its build.
type binaryBuild struct {
	Path      string `json:"path,omitempty"`
	Revision  string `json:"revision,omitempty"`
	Time      string `json:"time,omitempty"`
	Modified  bool   `json:"modified,omitempty"`
	GoVersion string `json:"go_version,omitempty"`
}

func buildFromInfo(path string, bi *debug.BuildInfo) *binaryBuild {
	b := &binaryBuild{Path: path}
	if bi == nil {
		return b
	}
	b.GoVersion = bi.GoVersion
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			b.Revision = s.Value
		case "vcs.time":
			b.Time = s.Value
		case "vcs.modified":
			b.Modified = s.Value == "true"
		}
	}
	return b
}

// selfBuild is this process's build: what it was built from, and the binary
// it runs.
func selfBuild() *binaryBuild {
	path, _ := os.Executable()
	bi, _ := debug.ReadBuildInfo()
	return buildFromInfo(path, bi)
}

// readBinaryBuild reads the build info a quartermaster binary at path
// carries, without running it.
func readBinaryBuild(path string) (*binaryBuild, error) {
	bi, err := buildinfo.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return buildFromInfo(path, bi), nil
}

// short is the build in a few characters: its revision's first 7, "+dirty"
// for a build from a tree with changes, or "unknown build" when the binary
// was built without version control stamping.
func (b *binaryBuild) short() string {
	if b == nil || b.Revision == "" {
		return "unknown build"
	}
	rev := b.Revision
	if len(rev) > 7 {
		rev = rev[:7]
	}
	if b.Modified {
		rev += "+dirty"
	}
	return rev
}

// sameBuild reports whether a and b are provably one build: both stamped
// with the same revision from a clean tree. A dirty or unstamped build is
// never provably the same as another.
func sameBuild(a, b *binaryBuild) (same, known bool) {
	if a == nil || b == nil || a.Revision == "" || b.Revision == "" {
		return false, false
	}
	if a.Revision != b.Revision {
		return false, true
	}
	if a.Modified || b.Modified {
		return false, false
	}
	return true, true
}

// installedBuild is the quartermaster binary the units are meant to run.
type installedBuild struct {
	Path  string       `json:"path"`
	Build *binaryBuild `json:"build,omitempty"`
	info  os.FileInfo
	err   error
}

// installedQuartermasterPath is the installed binary: the ~/.local/bin link
// the services run, resolved, or this executable when there is no link (a
// machine that never ran `quartermaster configure`, or a test). Tests
// replace it.
var installedQuartermasterPath = func() (string, error) {
	if bin, err := installedBinaryOn(defaultPlatform); err == nil {
		if real, err := filepath.EvalSymlinks(bin); err == nil {
			return real, nil
		}
	}
	return os.Executable()
}

// loadInstalledBinary stats and reads the installed binary.
func loadInstalledBinary() installedBuild {
	path, err := installedQuartermasterPath()
	if err != nil {
		return installedBuild{err: err}
	}
	in := installedBuild{Path: path}
	if in.info, in.err = os.Stat(path); in.err != nil {
		return in
	}
	in.Build, _ = readBinaryBuild(path)
	return in
}

var errProcessExeUnsupported = errors.New("only Linux shows which file a process runs")

// processExe is the file pid runs: the path it was started from and, through
// /proc/<pid>/exe, the file itself, which stays readable after an install
// replaced it on disk (replaced then reports that). Linux only.
func processExe(pid int) (path string, info os.FileInfo, replaced bool, err error) {
	if runtime.GOOS != "linux" {
		return "", nil, false, errProcessExeUnsupported
	}
	link := fmt.Sprintf("/proc/%d/exe", pid)
	target, err := os.Readlink(link)
	if err != nil {
		return "", nil, false, err
	}
	if info, err = os.Stat(link); err != nil {
		return "", nil, false, err
	}
	path, replaced = strings.CutSuffix(target, " (deleted)")
	return path, info, replaced, nil
}

// unitBuild is how one running process stands against the installed binary.
type unitBuild struct {
	PID int `json:"pid,omitempty"`
	// State is current (it runs the installed binary), old (it runs another
	// build: one an install has since replaced, or another binary) or
	// unknown (nothing here can tell).
	State string `json:"state"`
	// Exe is the binary the process was started from; Replaced says an
	// install has replaced it on disk since.
	Exe      string       `json:"exe,omitempty"`
	Replaced bool         `json:"replaced,omitempty"`
	Running  *binaryBuild `json:"running,omitempty"`
	// Installed is the binary it is compared with.
	Installed *binaryBuild `json:"installed,omitempty"`
	// Detail says, in words, why it is old or why that is unknown.
	Detail string `json:"detail,omitempty"`
}

const (
	unitBuildCurrent = "current"
	unitBuildOld     = "old"
	unitBuildUnknown = "unknown"
)

// stale reports a process known to run another build than the installed one.
func (u unitBuild) stale() bool { return u.State == unitBuildOld }

// checkProcessBuild compares the process pid with the installed binary.
// recorded is the build the process recorded of itself, if any: what is
// compared where /proc can't say.
func checkProcessBuild(pid int, in installedBuild, recorded *binaryBuild) unitBuild {
	u := unitBuild{PID: pid, State: unitBuildUnknown, Installed: in.Build}
	if in.Build == nil && in.Path != "" {
		u.Installed = &binaryBuild{Path: in.Path}
	}
	if in.err != nil {
		u.Running = recorded
		u.Detail = "the installed binary can't be read: " + in.err.Error()
		return u
	}
	exe, info, replaced, err := processExe(pid)
	if err != nil {
		u.Running = recorded
		same, known := sameBuild(recorded, in.Build)
		switch {
		case known && same:
			u.State = unitBuildCurrent
		case known:
			u.State = unitBuildOld
			u.Detail = fmt.Sprintf("it runs build %s; the installed binary is %s", recorded.short(), in.Build.short())
		default:
			u.Detail = "can't tell which build it runs: " + err.Error()
		}
		return u
	}
	u.Exe, u.Replaced = exe, replaced
	if b, err := readBinaryBuild(fmt.Sprintf("/proc/%d/exe", pid)); err == nil {
		b.Path = exe
		u.Running = b
	} else if recorded != nil {
		u.Running = recorded
	}
	if os.SameFile(info, in.info) {
		u.State = unitBuildCurrent
		return u
	}
	u.State = unitBuildOld
	switch {
	case replaced && filepath.Clean(exe) == filepath.Clean(in.Path):
		u.Detail = fmt.Sprintf("it runs build %s of %s, which an install has replaced with %s", u.Running.short(), exe, in.Build.short())
	case replaced:
		u.Detail = fmt.Sprintf("it runs build %s of %s, since replaced on disk, not the installed %s (%s)", u.Running.short(), exe, in.Path, in.Build.short())
	default:
		u.Detail = fmt.Sprintf("it runs %s (%s), not the installed %s (%s)", exe, u.Running.short(), in.Path, in.Build.short())
	}
	return u
}
