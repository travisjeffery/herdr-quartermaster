package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRunQMCommandProbeDistinguishesRefusalFromTimeout(t *testing.T) {
	dir := t.TempDir()

	writeScript := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// 1. Fast non-zero exit is classified as a genuine refusal.
	refuseBin := writeScript("refuse.sh", `echo "quartermaster: b-1 already has a supervisor or pi holding its session lease" >&2; exit 1`)
	envRefuse, err := newSandboxEnv(filepath.Join(dir, "s1"), "", refuseBin, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := envRefuse.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	out, refused, timedOut, _ := runQMCommandProbe(envRefuse, 2*time.Second)
	if !refused || timedOut || !isLeaseRefusalOutput(out) {
		t.Fatalf("refuse probe = refused:%v timedOut:%v out:%q, want refused=true timedOut=false lease output", refused, timedOut, string(out))
	}

	// 2. Foreground process that keeps running until timeout is NEVER classified as refused.
	hangBin := writeScript("hang.sh", `sleep 5`)
	envHang, err := newSandboxEnv(filepath.Join(dir, "s2"), "", hangBin, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := envHang.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	_, refused, timedOut, _ = runQMCommandProbe(envHang, 150*time.Millisecond)
	if refused || !timedOut {
		t.Fatalf("hang probe = refused:%v timedOut:%v, want refused=false timedOut=true", refused, timedOut)
	}

	// 3. Clean zero exit is NOT classified as refused.
	okBin := writeScript("ok.sh", `exit 0`)
	envOK, err := newSandboxEnv(filepath.Join(dir, "s3"), "", okBin, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := envOK.ensureLayout(); err != nil {
		t.Fatal(err)
	}
	_, refused, timedOut, _ = runQMCommandProbe(envOK, 2*time.Second)
	if refused || timedOut {
		t.Fatalf("ok probe = refused:%v timedOut:%v, want refused=false timedOut=false", refused, timedOut)
	}
}

func TestCanonicalEffectKeyPreservesOrdinaryDupNames(t *testing.T) {
	cases := []struct {
		id   string
		want string
	}{
		{id: "req-dup-1", want: "req-dup-1"},
		{id: "desk-input-web-dup-1", want: "web-dup-1"},
		{id: "req-dup-1-deeprel-dup-98765", want: "req-dup-1"},
		{id: "desk-input-web-dup-1-deeprel-dup-54321", want: "web-dup-1"},
	}
	for _, tc := range cases {
		got := canonicalEffectKey(stubPromptRecord{ID: tc.id})
		if got != tc.want {
			t.Errorf("canonicalEffectKey(%q) = %q, want %q", tc.id, got, tc.want)
		}
	}
}
