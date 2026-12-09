package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRPCLaunchArgsCalibratedRoleEffort(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)

	// Fake autoresearch extension so role:autoresearch preflight passes cleanly.
	arDir := t.TempDir()
	arExt := filepath.Join(arDir, "index.ts")
	if err := os.WriteFile(arExt, []byte("export default function() {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	thinkingFlagValue := func(args []string) (string, bool) {
		for i := 0; i < len(args); i++ {
			if args[i] == "--thinking" && i+1 < len(args) {
				return args[i+1], true
			}
			if v, ok := strings.CutPrefix(args[i], "--thinking="); ok {
				return v, true
			}
		}
		return "", false
	}

	baseCfg := func() Config {
		cfg := defaultConfig()
		cfg.Repo = "/r"
		cfg.WorkerAgent = "pi"
		cfg.Autoresearch.ExtensionPath = arExt
		return cfg
	}

	t.Run("rpcLaunchArgs inherits default implementer and respects [roles.implementer] effort", func(t *testing.T) {
		cfg := baseCfg()
		args, err := rpcLaunchArgs(cfg, "rpc-1")
		if err != nil {
			t.Fatalf("rpcLaunchArgs default: %v", err)
		}
		if v, ok := thinkingFlagValue(args); ok {
			t.Errorf("default rpcLaunchArgs unexpectedly set --thinking=%q: %q", v, args)
		}
		if !slices.Contains(args, "--mode") || !slices.Contains(args, "rpc") {
			t.Errorf("rpcLaunchArgs missing --mode rpc: %q", args)
		}

		cfg.Roles = map[string]RoleConfig{
			roleImplementer: {Effort: effortMedium},
		}
		args, err = rpcLaunchArgs(cfg, "rpc-1")
		if err != nil {
			t.Fatalf("rpcLaunchArgs with implementer effort: %v", err)
		}
		if v, ok := thinkingFlagValue(args); !ok || v != effortMedium {
			t.Errorf("rpcLaunchArgs --thinking = %q (%v), want %q in %q", v, ok, effortMedium, args)
		}
	})

	t.Run("rpcLaunchArgsForRole wires calibrated presets and custom defaults", func(t *testing.T) {
		cfg := baseCfg()
		cfg.Roles = map[string]RoleConfig{
			"security-review": {Worktree: boolPtr(false), Brief: roleReviewer},
			"housekeeping":    {Worktree: boolPtr(false)},
			"rev-inherit":     {Worktree: boolPtr(false), Brief: roleReviewer, Effort: effortInherit},
		}
		cases := []struct {
			role         string
			wantThinking string
		}{
			{roleImplementer, ""},
			{roleReviewer, effortHigh},
			{roleInvestigator, effortMedium},
			{roleRollout, effortLow},
			{roleAutoresearch, effortHigh},
			{"security-review", effortHigh},
			{"housekeeping", effortLow},
			{"rev-inherit", ""},
		}
		for _, tc := range cases {
			role, err := cfg.resolveRole(tc.role)
			if err != nil {
				t.Fatalf("resolveRole(%q): %v", tc.role, err)
			}
			args, err := rpcLaunchArgsForRole(cfg, "rpc-2", role)
			if err != nil {
				t.Fatalf("rpcLaunchArgsForRole(%q): %v", tc.role, err)
			}
			got, ok := thinkingFlagValue(args)
			if tc.wantThinking == "" {
				if ok {
					t.Errorf("role %q unexpectedly passed --thinking %q: %q", tc.role, got, args)
				}
			} else if !ok || got != tc.wantThinking {
				t.Errorf("role %q --thinking = %q (%v), want %q in %q", tc.role, got, ok, tc.wantThinking, args)
			}
		}
	})

	t.Run("rpcLaunchArgsForRole fails closed on invalid pi thinking level", func(t *testing.T) {
		cfg := baseCfg()
		bad := EffectiveRole{Name: "custom", Thinking: "turbo"}
		if _, err := rpcLaunchArgsForRole(cfg, "rpc-3", bad); err == nil || !strings.Contains(err.Error(), "invalid pi thinking level") {
			t.Fatalf("rpcLaunchArgsForRole(turbo) err = %v, want invalid pi thinking level", err)
		}
	})
}
