package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Synthetic fixtures only: invented node names, no tailnet, no listener.

func workerHostOn(node string) HostConfig {
	h := serverHost()
	h.TailnetNode = node
	return h
}

func TestHostTailnetNodeValidation(t *testing.T) {
	for _, node := range []string{
		"build-box",
		"Build-Box",
		"build01",
		"build-box.example-tailnet.ts.net",
		"build-box.example-tailnet.ts.net.",
		"100",
		strings.Repeat("a", 63),
		strings.Repeat("a.", 125) + "ts",
	} {
		cfg := hostsConfig()
		cfg.Hosts["server"] = workerHostOn(node)
		if err := cfg.validateHosts(); err != nil {
			t.Errorf("tailnet_node %q: %v", node, err)
		}
	}
	for _, node := range []string{
		"tj@build-box",
		"build-box:22",
		"ssh://build-box",
		"100.64.0.7",
		"fd7a:115c:a1e0::7",
		" build-box",
		"build-box ",
		".",
		"-build-box",
		"build-box-",
		"build..ts.net",
		"build_box",
		"build box",
		strings.Repeat("a", 64),
		strings.Repeat("a.", 126) + "ts",
		"build-box..",
		"build-\u0130", // lowercases to ASCII i
		"build-\u212a", // Kelvin sign, folds to k
		"100.64.0.7.",
		"100.064.0.7",
		"100.64.7",
		"100.64.0.256",
	} {
		cfg := hostsConfig()
		cfg.Hosts["server"] = workerHostOn(node)
		if err := cfg.validateHosts(); err == nil || !strings.Contains(err.Error(), "tailnet_node") {
			t.Errorf("tailnet_node %q: err = %v, want a tailnet_node refusal", node, err)
		}
	}
	cfg := hostsConfig()
	cfg.Hosts["local"] = HostConfig{TailnetNode: "desk"}
	if err := cfg.validateHosts(); err == nil || !strings.Contains(err.Error(), "local takes no tailnet_node") {
		t.Errorf("local with tailnet_node: err = %v", err)
	}
}

func TestTapRefusesWorkerHostNodes(t *testing.T) {
	off := false
	tapOn := func(devices, exclusive []string) TapConfig {
		return TapConfig{Enabled: true, Devices: devices, ExclusiveNonAgentDevices: exclusive}
	}
	for _, c := range []struct {
		name  string
		hosts map[string]HostConfig
		tap   TapConfig
		want  string // "" is valid; else substrings of the error
	}{
		{
			name:  "human-only devices",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"phone-1", "tablet-2"}, []string{"phone-1"}),
		},
		{
			name:  "no worker hosts",
			hosts: map[string]HostConfig{},
			tap:   tapOn([]string{"phone-1"}, []string{"phone-1"}),
		},
		{
			name:  "near-miss names are other nodes",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"build", "build-box-2", "build-boxes.example-tailnet.ts.net"}, nil),
		},
		{
			// Only tailnet_node names a node; the host key, herdr machine
			// label and ssh target (even a MagicDNS one) are not inferred.
			name: "no tailnet_node: labels and ssh are not node identities",
			hosts: map[string]HostConfig{"server": {
				Machine: "server", SSH: "tj@server.example-tailnet.ts.net",
				Repos: map[string]string{"herdr-quartermaster": "~/src/herdr-quartermaster"},
			}},
			tap: tapOn([]string{"server"}, []string{"server"}),
		},
		{
			name:  "worker node in devices",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"build-box"}, nil),
			want:  `[tap] devices entry "build-box" is worker host "server"'s tailnet node`,
		},
		{
			name:  "mixed list",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"phone-1", "build-box", "tablet-2"}, []string{"phone-1"}),
			want:  `devices entry "build-box"`,
		},
		{
			name:  "MagicDNS device, short tailnet_node",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"phone-1", "build-box.example-tailnet.ts.net"}, nil),
			want:  `devices entry "build-box.example-tailnet.ts.net"`,
		},
		{
			name:  "case and trailing dot",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"BUILD-BOX.Example-Tailnet.ts.net."}, nil),
			want:  `devices entry "BUILD-BOX.Example-Tailnet.ts.net."`,
		},
		{
			name:  "MagicDNS tailnet_node, short device",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box.example-tailnet.ts.net")},
			tap:   tapOn([]string{"build-box"}, nil),
			want:  `hosts.server.tailnet_node = "build-box.example-tailnet.ts.net"`,
		},
		{
			// The tap matches whois nodes by short name, so a same-named
			// node under another domain is the same allowlist entry.
			name:  "short name matches across domains",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box.tailnet-a.ts.net")},
			tap:   tapOn([]string{"build-box.tailnet-b.ts.net"}, nil),
			want:  `devices entry "build-box.tailnet-b.ts.net"`,
		},
		{
			// tapDeviceAllowed compares with strings.EqualFold, which folds
			// U+017F long s to s and U+212A Kelvin to k.
			name:  "unicode folding the tap would accept",
			hosts: map[string]HostConfig{"server": workerHostOn("server")},
			tap:   tapOn([]string{"\u017ferver"}, nil),
			want:  `worker host "server"`,
		},
		{
			name:  "kelvin sign folds to k",
			hosts: map[string]HostConfig{"server": workerHostOn("king")},
			tap:   tapOn([]string{"\u212aing.example-tailnet.ts.net"}, nil),
			want:  `worker host "server"`,
		},
		{
			name:  "padded MagicDNS entry",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   tapOn([]string{"build-box.example-tailnet.ts.net ", " build-box"}, nil),
			want:  `worker host "server"`,
		},
		{
			name:  "worker node in exclusive_non_agent_devices",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   TapConfig{ExclusiveNonAgentDevices: []string{"build-box"}},
			want:  `[tap] exclusive_non_agent_devices entry "build-box"`,
		},
		{
			name:  "disabled worker host",
			hosts: map[string]HostConfig{"server": func() HostConfig { h := workerHostOn("build-box"); h.Enabled = &off; return h }()},
			tap:   tapOn([]string{"phone-1", "build-box"}, nil),
			want:  `worker host "server"`,
		},
		{
			name:  "tap disabled still refuses",
			hosts: map[string]HostConfig{"server": workerHostOn("build-box")},
			tap:   TapConfig{Devices: []string{"build-box"}},
			want:  `devices entry "build-box"`,
		},
		{
			name: "second worker host",
			hosts: map[string]HostConfig{
				"server": workerHostOn("build-box"),
				"edge":   workerHostOn("edge-node"),
			},
			tap:  tapOn([]string{"phone-1", "edge-node"}, []string{"phone-1"}),
			want: `worker host "edge"`,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := hostsConfig()
			cfg.Hosts = c.hosts
			cfg.Tap = c.tap
			if err := cfg.validateHosts(); err != nil {
				t.Fatalf("validateHosts: %v", err)
			}
			err := cfg.validateTap()
			if c.want == "" {
				if err != nil {
					t.Fatalf("validateTap() = %v, want valid", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("validateTap() = %v, want error containing %q", err, c.want)
			}
			if !strings.Contains(err.Error(), "human-only") {
				t.Errorf("validateTap() = %v, want it to say why", err)
			}
		})
	}
}

// Every entry the tap's runtime allowlist would accept for a worker host's
// node (tapDeviceAllowed against the whois short name) must be refused here.
func TestTapWorkerHostRefusalCoversRuntimeMatch(t *testing.T) {
	entries := []string{
		"build-box", "Build-Box", "BUILD-BOX", "build-box.", "build-box.example-tailnet.ts.net",
		"build-box.other.ts.net.", "build-box.example-tailnet.ts.net ", " build-box", "build-box ",
		"\u017ferver", "\u212aing", "server", "king", "build", "build-box-2", "phone-1", "", ".",
	}
	for _, node := range []string{"build-box", "build-box.example-tailnet.ts.net", "server", "king"} {
		cfg := hostsConfig()
		cfg.Hosts["server"] = workerHostOn(node)
		whois := nodeShortName(node)
		for _, e := range entries {
			cfg.Tap = TapConfig{Devices: []string{e}}
			if tapDeviceAllowed(cfg.Tap.Devices, whois) && cfg.validateTap() == nil {
				t.Errorf("tailnet_node %q: entry %q admits the node at runtime but passes validation", node, e)
			}
		}
	}
}

// writeTapHostsConfig writes a synthetic config.toml into a fresh config dir.
func writeTapHostsConfig(t *testing.T, devices string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("QUARTERMASTER_CONFIG_DIR", dir)
	raw := `
repo = "/tmp/repo"

[hosts.server]
machine = "server"
ssh = "server.local"
tailnet_node = "build-box"
repos = { herdr-quartermaster = "~/src/herdr-quartermaster" }

[tap]
enabled = true
devices = ` + devices + `
exclusive_non_agent_devices = ["phone-1"]
`
	if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestTapWorkerHostRefusedBeforeActivation(t *testing.T) {
	writeTapHostsConfig(t, `["phone-1", "tablet-2"]`)
	loaded, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig human-only devices: %v", err)
	}
	if got := loaded.Hosts["server"].TailnetNode; got != "build-box" {
		t.Fatalf("loaded tailnet_node = %q", got)
	}

	writeTapHostsConfig(t, `["phone-1", "Build-Box.example-tailnet.ts.net"]`)
	if _, err := loadConfig(); err == nil || !strings.Contains(err.Error(), `worker host "server"`) {
		t.Fatalf("loadConfig with a worker node in [tap] devices: err = %v, want refusal", err)
	}

	// A config that skipped loadConfig is refused again before the listener
	// binds, a link is minted or the inbox URL is printed.
	cfg := hostsConfig()
	cfg.Hosts["server"] = workerHostOn("build-box")
	cfg.Tap = TapConfig{Enabled: true, Devices: []string{"phone-1", "build-box"}}
	old := tapOwnIP
	bound := false
	tapOwnIP = func() (string, error) { bound = true; return "", errors.New("synthetic: no tailnet") }
	t.Cleanup(func() { tapOwnIP = old })
	if ln, err := startTapServerWithConfig(cfg, promptEnv{cfg: cfg}, nil, nil); err == nil || !strings.Contains(err.Error(), "human-only") {
		if ln != nil {
			ln.Close()
		}
		t.Fatalf("startTapServerWithConfig: err = %v, want worker-host refusal", err)
	}
	if bound {
		t.Fatal("startTapServerWithConfig resolved a listen address before refusing")
	}
	if _, err := tapLinksText(cfg, promptEnv{cfg: cfg}, "work-1", time.Now()); err == nil || !strings.Contains(err.Error(), "human-only") {
		t.Fatalf("tapLinksText: err = %v, want worker-host refusal", err)
	}
	if _, err := tapInboxURL(cfg); err == nil || !strings.Contains(err.Error(), "human-only") {
		t.Fatalf("tapInboxURL: err = %v, want worker-host refusal", err)
	}
	if bound {
		t.Fatal("a refused config resolved a listen address")
	}
}
