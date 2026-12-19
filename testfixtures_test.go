package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

type testTreeEntry struct {
	rel   string
	isDir bool
	mode  fs.FileMode
	data  []byte
}

type cachedRepoTemplate struct {
	once    sync.Once
	repo    []testTreeEntry
	wt      []testTreeEntry
	wtName  string
	initErr error
}

func isolatedGitEnv() []string {
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
			"GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_COUNT":
			continue
		}
		if strings.HasPrefix(k, "GIT_CONFIG_KEY_") || strings.HasPrefix(k, "GIT_CONFIG_VALUE_") {
			continue
		}
		env = append(env, kv)
	}
	// maintenance.auto=false: commit and friends otherwise start a detached
	// `git maintenance run --auto`, which creates and removes
	// .git/objects/maintenance.lock while snapshotTestTree walks the template.
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=maintenance.auto",
		"GIT_CONFIG_VALUE_0=false",
	)
}

func runTemplateGit(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = isolatedGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		return &templateGitError{args: args, err: err, out: string(out)}
	}
	return nil
}

type templateGitError struct {
	args []string
	err  error
	out  string
}

func (e *templateGitError) Error() string {
	return "git " + strings.Join(e.args, " ") + ": " + e.err.Error() + ": " + strings.TrimSpace(e.out)
}

func snapshotTestTree(root string) ([]testTreeEntry, error) {
	var entries []testTreeEntry
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// Skip git's unused *.sample hook templates to halve per-clone file writes.
		if !d.IsDir() && strings.HasSuffix(rel, ".sample") && strings.Contains(rel, filepath.Join(".git", "hooks")) {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			entries = append(entries, testTreeEntry{rel: rel, isDir: true, mode: info.Mode().Perm()})
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		entries = append(entries, testTreeEntry{rel: rel, mode: info.Mode().Perm(), data: data})
		return nil
	})
	return entries, err
}

func materializeTestTree(entries []testTreeEntry, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	for _, e := range entries {
		p := filepath.Join(dst, e.rel)
		if e.isDir {
			if err := os.MkdirAll(p, e.mode); err != nil {
				return err
			}
			continue
		}
		if err := os.WriteFile(p, e.data, e.mode); err != nil {
			return err
		}
	}
	return nil
}

func linkClonedWorktree(repoDir, wtDir, wtName string) error {
	gitWorktreeDir := filepath.Join(repoDir, ".git", "worktrees", wtName)
	if err := os.WriteFile(filepath.Join(gitWorktreeDir, "gitdir"), []byte(filepath.Join(wtDir, ".git")+"\n"), 0o600); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+gitWorktreeDir+"\n"), 0o600)
}

// retryTransientProcENOENT retries a live /proc census call when an unrelated
// host process exits between ReadDir("/proc") and Lstat("/proc/<pid>").
func retryTransientProcENOENT(fn func() error) error {
	var err error
	for range 5 {
		err = fn()
		if err == nil || !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "/proc/") {
			return err
		}
	}
	return err
}

func writeTestJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o600)
}

var (
	adoptionRepoTpl    cachedRepoTemplate
	forkRepoTpl        cachedRepoTemplate
	maintenanceRepoTpl cachedRepoTemplate
	forgeRepoTpl       cachedRepoTemplate
)

func cloneAdoptionRepo(dst string) error {
	adoptionRepoTpl.once.Do(func() {
		tmp, err := os.MkdirTemp("", "qm-tpl-adopt-")
		if err != nil {
			adoptionRepoTpl.initErr = err
			return
		}
		defer os.RemoveAll(tmp)
		if err := runTemplateGit(tmp, "init", "-b", "tj/b-1-work"); err != nil {
			adoptionRepoTpl.initErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(tmp, "tracked"), []byte("base\n"), 0o600); err != nil {
			adoptionRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(tmp, "add", "tracked"); err != nil {
			adoptionRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(tmp, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture"); err != nil {
			adoptionRepoTpl.initErr = err
			return
		}
		adoptionRepoTpl.repo, adoptionRepoTpl.initErr = snapshotTestTree(tmp)
	})
	if adoptionRepoTpl.initErr != nil {
		return adoptionRepoTpl.initErr
	}
	return materializeTestTree(adoptionRepoTpl.repo, dst)
}

func cloneForkRepoAndWorktree(repoDir, wtDir string) error {
	forkRepoTpl.once.Do(func() {
		tmp, err := os.MkdirTemp("", "qm-tpl-fork-")
		if err != nil {
			forkRepoTpl.initErr = err
			return
		}
		defer os.RemoveAll(tmp)
		repo := filepath.Join(tmp, "repo")
		wt := filepath.Join(tmp, "worktree")
		if err := os.Mkdir(repo, 0o700); err != nil {
			forkRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "init", "-b", "tj/b-1-work"); err != nil {
			forkRepoTpl.initErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(repo, "tracked"), []byte("base\n"), 0o600); err != nil {
			forkRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "add", "tracked"); err != nil {
			forkRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@invalid", "-c", "commit.gpgsign=false", "commit", "-m", "fixture"); err != nil {
			forkRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "worktree", "add", "-b", "test/source", wt); err != nil {
			forkRepoTpl.initErr = err
			return
		}
		forkRepoTpl.wtName = "worktree"
		forkRepoTpl.repo, forkRepoTpl.initErr = snapshotTestTree(repo)
		if forkRepoTpl.initErr == nil {
			forkRepoTpl.wt, forkRepoTpl.initErr = snapshotTestTree(wt)
		}
	})
	if forkRepoTpl.initErr != nil {
		return forkRepoTpl.initErr
	}
	if err := materializeTestTree(forkRepoTpl.repo, repoDir); err != nil {
		return err
	}
	if err := materializeTestTree(forkRepoTpl.wt, wtDir); err != nil {
		return err
	}
	return linkClonedWorktree(repoDir, wtDir, forkRepoTpl.wtName)
}

func cloneMaintenanceRepoAndWorktree(repoDir, wtDir string) error {
	maintenanceRepoTpl.once.Do(func() {
		tmp, err := os.MkdirTemp("", "qm-tpl-maint-")
		if err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		defer os.RemoveAll(tmp)
		repo := filepath.Join(tmp, "repo")
		wt := filepath.Join(tmp, "worktree")
		if err := os.Mkdir(repo, 0o700); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "init", "-b", "main"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "config", "user.email", "fixture@example.invalid"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "config", "user.name", "Fixture"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "config", "commit.gpgsign", "false"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := os.WriteFile(filepath.Join(repo, "file"), []byte("tracked\n"), 0o600); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "add", "file"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "commit", "-m", "fixture"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		if err := runTemplateGit(repo, "worktree", "add", "-b", "fixture-work", wt, "main"); err != nil {
			maintenanceRepoTpl.initErr = err
			return
		}
		maintenanceRepoTpl.wtName = "worktree"
		maintenanceRepoTpl.repo, maintenanceRepoTpl.initErr = snapshotTestTree(repo)
		if maintenanceRepoTpl.initErr == nil {
			maintenanceRepoTpl.wt, maintenanceRepoTpl.initErr = snapshotTestTree(wt)
		}
	})
	if maintenanceRepoTpl.initErr != nil {
		return maintenanceRepoTpl.initErr
	}
	if err := materializeTestTree(maintenanceRepoTpl.repo, repoDir); err != nil {
		return err
	}
	if err := materializeTestTree(maintenanceRepoTpl.wt, wtDir); err != nil {
		return err
	}
	return linkClonedWorktree(repoDir, wtDir, maintenanceRepoTpl.wtName)
}

func cloneForgeRepo(dst, originURL string) error {
	forgeRepoTpl.once.Do(func() {
		tmp, err := os.MkdirTemp("", "qm-tpl-forge-")
		if err != nil {
			forgeRepoTpl.initErr = err
			return
		}
		defer os.RemoveAll(tmp)
		if err := runTemplateGit(tmp, "init", "-b", "main"); err != nil {
			forgeRepoTpl.initErr = err
			return
		}
		forgeRepoTpl.repo, forgeRepoTpl.initErr = snapshotTestTree(tmp)
	})
	if forgeRepoTpl.initErr != nil {
		return forgeRepoTpl.initErr
	}
	if err := materializeTestTree(forgeRepoTpl.repo, dst); err != nil {
		return err
	}
	if originURL != "" {
		cfgPath := filepath.Join(dst, ".git", "config")
		f, err := os.OpenFile(cfgPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = f.WriteString("[remote \"origin\"]\n\turl = " + originURL + "\n\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		return err
	}
	return nil
}
