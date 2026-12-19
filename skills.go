package main

import (
	"bytes"
	"embed"
	"io/fs"
	"os"
	"path/filepath"
)

// bakedSkills are the agent skills that ship inside the binary
// (skills/<name>/SKILL.md). They hold orchestration that belongs in a prompt
// rather than in code: the coordinator and desk guides point at them, and
// writeBakedSkills puts them on disk so any agent kind can read them.
//
//go:embed skills
var bakedSkills embed.FS

// bakedSkillsDir is where writeBakedSkills writes the embedded skills.
func bakedSkillsDir() string { return filepath.Join(stateDir(), "skills") }

// bakedSkillPath is the on-disk SKILL.md of the named baked skill.
func bakedSkillPath(name string) string {
	return filepath.Join(bakedSkillsDir(), name, "SKILL.md")
}

// writeBakedSkills writes every embedded skill file under bakedSkillsDir,
// skipping files that already match, so the skills always match the binary.
// Callers write it beside the guide files that reference it.
func writeBakedSkills() error {
	return fs.WalkDir(bakedSkills, "skills", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := bakedSkills.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel("skills", filepath.FromSlash(path))
		if err != nil {
			return err
		}
		dst := filepath.Join(bakedSkillsDir(), rel)
		if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, content) {
			return nil
		}
		return writeAtomic(dst, content)
	})
}
