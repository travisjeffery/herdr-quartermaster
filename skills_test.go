package main

import (
	"os"
	"strings"
	"testing"
)

func TestWriteBakedSkillsWritesCouncilAndGuidesPointAtIt(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := writeBakedSkills(); err != nil {
		t.Fatal(err)
	}
	path := bakedSkillPath("council")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want, err := bakedSkills.ReadFile("skills/council/SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	// The council checks quota in the machine-readable form router status has.
	if !strings.Contains(string(want), "quartermaster router status --json") {
		t.Error("council skill does not check quota with router status --json")
	}
	if string(got) != string(want) || !strings.HasPrefix(string(got), "---\nname: council\n") {
		t.Fatalf("written council skill does not match the embedded one:\n%s", got)
	}
	// A stale file is brought back to the binary's copy.
	if err := os.WriteFile(path, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeBakedSkills(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != string(want) {
		t.Fatal("writeBakedSkills left a stale skill file")
	}

	cfg := defaultConfig()
	for _, name := range []string{"council", "distill"} {
		p := bakedSkillPath(name)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("skill %s not written: %v", name, err)
		}
		if g := coordinatorGuide(cfg); !strings.Contains(g, p) {
			t.Errorf("coordinator guide does not reference %s", p)
		}
	}
	if g := deskGuide(cfg); !strings.Contains(g, `quartermaster desk ask "council: <topic>"`) {
		t.Errorf("desk guide does not delegate councils:\n%s", g)
	}
}
