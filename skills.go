package main

import (
	"bytes"
	"embed"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"text/template"
)

// bakedSkills are the agent skills that ship inside the binary
// (skills/<name>/SKILL.md). They hold orchestration that belongs in a prompt
// rather than in code: the coordinator and desk guides point at them, and
// writeBakedSkills puts them on disk so any agent kind can read them.
//
//go:embed skills
var bakedSkills embed.FS

// promptFiles are the prompt texts that ship inside the binary: the
// coordinator and desk guides (prompts/*.md) and the worker role briefs
// (prompts/briefs/*.md), as text/template files. Unlike the skills they are
// rendered in process, never written to disk.
//
//go:embed prompts
var promptFiles embed.FS

var promptTemplates = template.Must(template.New("prompts").ParseFS(promptFiles, "prompts/*.md", "prompts/briefs/*.md"))

// renderPrompt renders the embedded prompt template name (its file name,
// such as "coordinator-guide.md") with data. The templates are fixed at
// build time and tests render each one, so a failure is a programming error.
func renderPrompt(name string, data any) string {
	var b strings.Builder
	if err := promptTemplates.ExecuteTemplate(&b, name, data); err != nil {
		panic("prompt " + name + ": " + err.Error())
	}
	return b.String()
}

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
		return writeSkillFile(dst, content)
	})
}

// writeSkillFile replaces path with data through a temp file of its own, so
// the coordinator, the desk and their lanes can write the skills at the same
// time.
func writeSkillFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	cerr := f.Close()
	if err := errors.Join(werr, cerr, os.Chmod(tmp, 0o644)); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
