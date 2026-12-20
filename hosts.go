package main

import (
	"bufio"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// localHost is the machine the coordinator runs on. It is always in the
// registry; [hosts.local] only overrides its defaults.
const localHost = "local"

// HostConfig is one [hosts.<name>] table: a machine workers can run on.
type HostConfig struct {
	// Machine is the herdr machine label (herdr machine add --label <it>).
	// Empty on local.
	Machine string `toml:"machine"`
	// SSH is the target for work outside herdr (hostExec, probes, bootstrap).
	SSH    string `toml:"ssh"`
	Cores  int    `toml:"cores"`
	RAMGiB int    `toml:"ram_gib"`
	// Slots caps concurrent workers; 0 derives it from cores and RAM.
	Slots           int      `toml:"slots"`
	CoresPerWorker  int      `toml:"cores_per_worker"`
	RAMPerWorkerGiB int      `toml:"ram_per_worker_gib"`
	ReserveGiB      int      `toml:"reserve_gib"`
	Labels          []string `toml:"labels"`
	// Repos maps a repo name to its path on the host, ~ meaning the host
	// user's home. A repo missing here is never dispatched to the host.
	Repos     map[string]string `toml:"repos"`
	Worktrees string            `toml:"worktrees"`
	Image     string            `toml:"image"`
	// Runtime runs the worker container: podman or docker.
	Runtime string `toml:"runtime"`
	// Container is the worker container's name, qm-worker by default.
	Container string `toml:"container"`
	// Enabled defaults to true; false keeps the host in config but out of use.
	Enabled *bool `toml:"enabled"`
	// StoreAccess is how the host's workers reach tasks once [store] backend
	// = "postgres". There's one way now: "tailnet-mtls", straight to the
	// desktop's Postgres over the Tailnet with TLS 1.3 and a per-host client
	// certificate that maps to qm_worker (quartermaster store tls), which is
	// also what an unset value means. The forced-command SSH proxy went with
	// the bd shim in step C of issue 434, so "bd-proxy" is refused by name
	// rather than quietly reinterpreted. Local always uses the Unix socket
	// and takes no store_access.
	StoreAccess string `toml:"store_access"`
	// TailnetNode is the host's Tailscale node name as `tailscale status`
	// lists it ("server") or its MagicDNS name
	// ("server.example-tailnet.ts.net"). It is the one field that names a
	// worker host's tailnet node: a worker host runs agents, so [tap]
	// validation refuses its node in [tap] devices and
	// exclusive_non_agent_devices. Optional, and never derived from machine,
	// ssh or the table name, which are labels and connection details rather
	// than node identities. Local takes none: the tap's self-host exclusion
	// covers this machine.
	TailnetNode string `toml:"tailnet_node"`
}

const (
	scheduleManual = "manual"
	scheduleAuto   = "auto"
	hostLabel      = "host:"
	needsLabel     = "needs:"

	// storeAccessTailnetMTLS is the one value of [hosts.<name>] store_access.
	// storeAccessRetiredBDProxy is the removed one, kept so a config that
	// still names it gets told what to do instead of a typo error.
	storeAccessTailnetMTLS    = "tailnet-mtls"
	storeAccessRetiredBDProxy = "bd-proxy"
	// storeHostCNPrefix starts the subject CN of a host's Postgres client
	// certificate, qm-host-<name>; pg_ident.conf maps that CN to qm_worker.
	storeHostCNPrefix = "qm-host-"
)

var hostKeyRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

// validateHosts checks the registry once at load, so a typo fails loudly
// instead of sending a worker nowhere.
func (c Config) validateHosts() error {
	switch c.Schedule {
	case "", scheduleManual:
	case scheduleAuto:
		return fmt.Errorf(`schedule = "auto" is not implemented yet; use "manual"`)
	default:
		return fmt.Errorf("schedule = %q: want %q or %q", c.Schedule, scheduleManual, scheduleAuto)
	}
	for _, name := range slices.Sorted(maps.Keys(c.Hosts)) {
		h := c.Hosts[name]
		if !hostKeyRE.MatchString(name) {
			return fmt.Errorf("hosts.%s: a host name is lowercase letters, digits and dashes", name)
		}
		if name == localHost {
			if h.Machine != "" || h.SSH != "" {
				return fmt.Errorf("hosts.local: local takes no machine or ssh")
			}
			if h.StoreAccess != "" {
				return fmt.Errorf("hosts.local: local takes no store_access; it reaches the store over its Unix socket")
			}
			if h.TailnetNode != "" {
				return fmt.Errorf("hosts.local: local takes no tailnet_node; the tap's self-host exclusion already refuses this machine's own node")
			}
			continue
		}
		if err := validateRemoteHost(name, h); err != nil {
			return err
		}
	}
	return nil
}

// validateRemoteHost checks one [hosts.<name>] table other than local.
func validateRemoteHost(name string, h HostConfig) error {
	if h.Machine == "" || h.SSH == "" {
		return fmt.Errorf("hosts.%s: set machine (the herdr machine label) and ssh", name)
	}
	switch h.Runtime {
	case "", "podman", "docker":
	default:
		return fmt.Errorf("hosts.%s: runtime = %q: want podman or docker", name, h.Runtime)
	}
	switch h.StoreAccess {
	case "", storeAccessTailnetMTLS:
	case storeAccessRetiredBDProxy:
		return fmt.Errorf("hosts.%s: store_access = %q went with the bd shim (issue 434, step C); give the host direct store access with store_access = %q and `quartermaster store tls issue --host %s --out <dir>`", name, h.StoreAccess, storeAccessTailnetMTLS, name)
	default:
		return fmt.Errorf("hosts.%s: store_access = %q: want %q", name, h.StoreAccess, storeAccessTailnetMTLS)
	}
	if h.TailnetNode != "" && !validTailnetNode(h.TailnetNode) {
		return fmt.Errorf("hosts.%s: tailnet_node = %q: want the host's Tailscale node name as `tailscale status` lists it, or its MagicDNS name (no address, user@, port or scheme)", name, h.TailnetNode)
	}
	for repo, path := range h.Repos {
		if !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "~/") {
			return fmt.Errorf("hosts.%s: repos.%s = %q: herdr needs an absolute or ~/ path on the host", name, repo, path)
		}
	}
	return nil
}

// tailnetLabelRE is one ASCII DNS label of a Tailscale node or MagicDNS
// name, either case.
var tailnetLabelRE = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)

// validTailnetNode reports whether raw is a Tailscale node name: a short
// name or a MagicDNS name of ASCII labels, with an optional trailing dot.
// Padding, non-ASCII, user@, a port or a scheme fails the label check. An IP
// address is not a node name, nor is anything whose last label is all
// digits ("100.64.7", "100.064.0.7"), which is an address-like typo that
// would otherwise name node "100".
func validTailnetNode(raw string) bool {
	name := strings.TrimSuffix(raw, ".")
	if len(name) > 253 || net.ParseIP(name) != nil {
		return false
	}
	labels := strings.Split(name, ".")
	for _, label := range labels {
		if !tailnetLabelRE.MatchString(label) {
			return false
		}
	}
	last := labels[len(labels)-1]
	return len(labels) == 1 || strings.Trim(last, "0123456789") != ""
}

// workerHostOnNode names the configured host whose tailnet_node is device's
// tailnet node. Nodes compare by short name with strings.EqualFold, exactly
// as the tap matches a `tailscale whois` node against [tap] devices
// (tapDeviceAllowed), so "server", "SERVER" and
// "server.example-tailnet.ts.net." are one node, and so is any entry that
// Unicode case folding makes equal. Padding is trimmed first, which can only
// refuse more. Disabled hosts count: disabling a host stops dispatch to it,
// not the agents its node can run. Only tailnet_node is consulted; a host
// without one is unknown here.
func (c Config) workerHostOnNode(device string) (string, bool) {
	want := nodeShortName(strings.TrimSpace(device))
	if want == "" {
		return "", false
	}
	for _, name := range slices.Sorted(maps.Keys(c.Hosts)) {
		node := nodeShortName(strings.TrimSpace(c.Hosts[name].TailnetNode))
		if node != "" && strings.EqualFold(node, want) {
			return name, true
		}
	}
	return "", false
}

// host is the named host's config, with local always present.
func (c Config) host(name string) (HostConfig, bool) {
	h, ok := c.Hosts[name]
	if name == localHost {
		return h, true
	}
	return h, ok
}

// hostNames is every registered host, local first.
func (c Config) hostNames() []string {
	names := []string{localHost}
	for _, n := range slices.Sorted(maps.Keys(c.Hosts)) {
		if n != localHost {
			names = append(names, n)
		}
	}
	return names
}

func (h HostConfig) enabled() bool { return h.Enabled == nil || *h.Enabled }

func (h HostConfig) container() string {
	if h.Container != "" {
		return h.Container
	}
	return "qm-worker"
}

func (h HostConfig) runtime() string {
	if h.Runtime != "" {
		return h.Runtime
	}
	return "podman"
}

// storeAccess is how a remote host reaches tasks under the Postgres store:
// tailnet-mtls, set or not. Local has none.
func (c Config) storeAccess(name string) string {
	if name == localHost {
		return ""
	}
	h, _ := c.host(name)
	if h.StoreAccess != "" {
		return h.StoreAccess
	}
	return storeAccessTailnetMTLS
}

// storeHostCN is the client-certificate subject CN for a worker host's
// direct Postgres access, the name pg_ident.conf's qm_hosts map knows it by.
func storeHostCN(name string) string { return storeHostCNPrefix + name }

// tailnetStoreHosts are the enabled remote hosts set to reach Postgres
// directly over the Tailnet, sorted.
func (c Config) tailnetStoreHosts() []string {
	var out []string
	for _, name := range c.hostNames() {
		h, _ := c.host(name)
		if name != localHost && h.enabled() && c.storeAccess(name) == storeAccessTailnetMTLS {
			out = append(out, name)
		}
	}
	return out
}

// slots is the cap on concurrent workers: the configured value, else
// min(cores / cores_per_worker, (RAM - reserve) / ram_per_worker), never
// below one. Unset knobs fall back to the global ones, then to 4 cores and
// 4 GiB a worker with 3 GiB reserved (8 on local, which is also a desktop).
// Cores and RAM default to this machine's on local.
func (c Config) slots(name string) int {
	h, _ := c.host(name)
	if h.Slots > 0 {
		return h.Slots
	}
	pick := func(vals ...int) int {
		for _, v := range vals {
			if v > 0 {
				return v
			}
		}
		return 0
	}
	reserve := 3
	cores, ram := h.Cores, h.RAMGiB
	if name == localHost {
		reserve = 8
		cores = pick(cores, runtime.NumCPU())
		ram = pick(ram, memTotalGiB())
	}
	cpw := pick(h.CoresPerWorker, c.CoresPerWorker, 4)
	rpw := pick(h.RAMPerWorkerGiB, c.RAMPerWorkerGiB, 4)
	reserve = pick(h.ReserveGiB, c.ReserveGiB, reserve)
	if cores == 0 || ram == 0 {
		return 1
	}
	return max(1, min(cores/cpw, (ram-reserve)/rpw))
}

// memTotalGiB is this machine's RAM, 0 where /proc/meminfo is missing.
func memTotalGiB() int {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if rest, ok := strings.CutPrefix(s.Text(), "MemTotal:"); ok {
			kb, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(rest), " kB"))
			return kb / (1024 * 1024)
		}
	}
	return 0
}

// herdrOn is h aimed at the named host's herdr server: local's own, or a
// remote one through herdr's machine forwarding. Agents it lists carry the
// host's name.
func (c Config) herdrOn(h Herdr, name string) Herdr {
	hc, _ := c.host(name)
	h = h.onMachine(hc.Machine)
	h.host = name
	return h
}

// repoKey names a task's repo in a host's repos table: its repo: label, or
// the default repo's directory name.
func (c Config) repoKey(b Task) string {
	if name, ok := c.repoName(b); ok && name != "" {
		return name
	}
	return filepath.Base(filepath.Clean(c.Repo))
}

// repoOn is the task's repo path on a host. Local uses the coordinator's
// paths; a remote host must list the repo.
func (c Config) repoOn(name string, b Task) (string, bool) {
	if name == localHost {
		return c.repoFor(b), true
	}
	hc, _ := c.host(name)
	p, ok := hc.Repos[c.repoKey(b)]
	return p, ok
}

// taskHost is the host a task's host: label names, "" when it has none.
func taskHost(b Task) string {
	for _, l := range b.Labels {
		if h, ok := strings.CutPrefix(l, hostLabel); ok {
			return h
		}
	}
	return ""
}

// requiredLabels is every host label a task needs: its needs:<label>
// labels and its repo's repo_needs.
func (c Config) requiredLabels(b Task) []string {
	var out []string
	for _, l := range b.Labels {
		if n, ok := strings.CutPrefix(l, needsLabel); ok && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	for _, n := range c.RepoNeeds[c.repoKey(b)] {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// hostFor picks the host a dispatch runs on and says why another would not
// do. Scheduling is manual: --host, else the task's sticky host: label, else
// local. Constraints (enabled, repo present, labels) apply to whichever host
// is picked; force skips the label check only.
func (c Config) hostFor(b Task, explicit string, force bool) (string, error) {
	name := explicit
	if name == "" {
		name = taskHost(b)
	}
	if name == "" {
		name = localHost
	}
	hc, ok := c.host(name)
	if !ok {
		return "", fmt.Errorf("no host %q (hosts: %s)", name, strings.Join(c.hostNames(), ", "))
	}
	if !hc.enabled() {
		return "", fmt.Errorf("%s: disabled", name)
	}
	if _, ok := c.repoOn(name, b); !ok {
		return "", fmt.Errorf("%s: no repo %s (add it to hosts.%s.repos)", name, c.repoKey(b), name)
	}
	// local carries every label unless its table lists them.
	if !force && (name != localHost || hc.Labels != nil) {
		for _, need := range c.requiredLabels(b) {
			if !slices.Contains(hc.Labels, need) {
				return "", fmt.Errorf("%s: lacks label %s, which %s needs (--force to dispatch anyway)", name, need, b.ID)
			}
		}
	}
	return name, nil
}

// setHostLabel records on the task where its worker runs, dropping any other
// host: label. A task going to local without one gets none.
func setHostLabel(bd Tasks, b Task, name string) error {
	had := false
	for _, l := range b.Labels {
		h, ok := strings.CutPrefix(l, hostLabel)
		if !ok {
			continue
		}
		had = true
		if h != name {
			if err := bd.SetLabel(b.ID, l, false); err != nil {
				return err
			}
		}
	}
	if (name == localHost && !had) || b.HasLabel(hostLabel+name) {
		return nil
	}
	return bd.SetLabel(b.ID, hostLabel+name, true)
}

// hostExec is a command run on a host: directly on local, else through ssh
// into the host's worker container, where repos and worktrees live. Over
// ssh every argument is quoted for the host's shell, except that a leading
// ~/ is left for it to expand: the container mounts the same $HOME.
func (c Config) hostExec(name string, args ...string) *exec.Cmd {
	if name == localHost {
		return exec.Command(args[0], args[1:]...)
	}
	hc, _ := c.host(name)
	remote := []string{hc.runtime(), "exec", "-i", shellQuote(hc.container())}
	for _, a := range args {
		remote = append(remote, quoteHome(a))
	}
	return exec.Command("ssh", "-o", "BatchMode=yes", hc.SSH, strings.Join(remote, " "))
}

func quoteHome(s string) string {
	if rest, ok := strings.CutPrefix(s, "~/"); ok {
		return "~/" + shellQuote(rest)
	}
	return shellQuote(s)
}

// hostSummary is one worker host, for `host list` in either rendering.
type hostSummary struct {
	Name    string   `json:"name"`
	Machine string   `json:"machine,omitempty"`
	Slots   int      `json:"slots"`
	Enabled bool     `json:"enabled"`
	Labels  []string `json:"labels,omitempty"` // the needs: labels it can satisfy
	Repos   []string `json:"repos,omitempty"`  // empty on local means every repo
	Store   string   `json:"store"`
}

func (c Config) hostSummaries() []hostSummary {
	var out []hostSummary
	for _, name := range c.hostNames() {
		hc, _ := c.host(name)
		h := hostSummary{Name: name, Machine: hc.Machine, Slots: c.slots(name), Enabled: hc.enabled(), Labels: hc.Labels, Store: "socket"}
		if name != localHost {
			h.Repos = slices.Sorted(maps.Keys(hc.Repos))
			h.Store = c.storeAccess(name)
		}
		out = append(out, h)
	}
	return out
}

// hostList is `quartermaster host list`: where workers can run, and what
// each machine takes. The defaults say nothing, so they're left out; --json
// carries every field, store access included.
func hostList(c Config) string {
	var s strings.Builder
	for _, h := range c.hostSummaries() {
		parts := []string{fmt.Sprintf("%d worker %s", h.Slots, plural(h.Slots, "slot"))}
		if !h.Enabled {
			parts = append(parts, "disabled")
		}
		if h.Name == localHost {
			parts = append(parts, "this machine")
		} else if h.Machine != "" && h.Machine != h.Name {
			parts = append(parts, "herdr machine "+h.Machine)
		}
		if len(h.Labels) > 0 {
			parts = append(parts, "offers "+strings.Join(h.Labels, ", "))
		}
		if h.Name != localHost {
			if len(h.Repos) == 0 {
				parts = append(parts, "no repos, so nothing dispatches there")
			} else {
				parts = append(parts, "repos: "+strings.Join(h.Repos, ", "))
			}
		}
		fmt.Fprintf(&s, "%s: %s\n", h.Name, strings.Join(parts, " · "))
	}
	return s.String()
}

// `quartermaster host`, moved from main.go: it parses the shared flags
// (genericflags.go) and runs as main.go ran it.
func init() {
	registerCommand(registeredCommand{Name: "host", documented: true, Run: func(env commandEnv, args []string) error {
		cfg := env.Cfg
		g, _, pos, err := parseGenericFlags(env.Name, args)
		if err != nil {
			return err
		}
		if len(pos) != 1 || pos[0] != "list" {
			return fmt.Errorf("usage: quartermaster host list [--json]")
		}
		if *g.jsonFlag {
			return writeJSONIndent(os.Stdout, cfg.hostSummaries())
		}
		fmt.Print(hostList(cfg))
		return nil
	}})
}
