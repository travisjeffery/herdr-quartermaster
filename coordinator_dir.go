package main

import (
	"bytes"
	"os"
	"path/filepath"
)

// findCoordinatorAgent returns the coordinator's agent, by its configured name
// or a legacy one.
func findCoordinatorAgent(cfg Config, agents map[string]Agent) (Agent, bool) {
	if len(agents) == 0 {
		return Agent{}, false
	}
	if coord, ok := agents[cfg.CoordinatorName]; ok {
		return coord, true
	}
	for _, legacy := range legacyNames {
		if coord, ok := agents[legacy]; ok {
			return coord, true
		}
	}
	return Agent{}, false
}

// ensureCoordinatorDir creates the coordinator's working directory and
// writes its guide (AGENTS.md, CLAUDE.md) and the baked skills it points at.
func ensureCoordinatorDir(cfg Config, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	guide := []byte(coordinatorGuide(cfg))
	for _, f := range []string{"AGENTS.md", "CLAUDE.md"} {
		p := filepath.Join(dir, f)
		if cur, err := os.ReadFile(p); err == nil && bytes.Equal(cur, guide) {
			continue
		}
		if err := writeAtomic(p, guide); err != nil {
			return err
		}
	}
	return writeBakedSkills()
}
