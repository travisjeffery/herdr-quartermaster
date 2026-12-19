package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPiModel(t *testing.T) {
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"--approve", "--model", "anthropic/claude-opus-5-5"}, "anthropic/claude-opus-5-5"},
		{[]string{"--model=anthropic/claude-fable-5-2:high"}, "anthropic/claude-fable-5-2"},
		{[]string{"--model", "sonnet:high"}, "sonnet"},
		{[]string{"--approve"}, ""},
		{[]string{"--model"}, ""},
	} {
		if got := piModel(c.args); got != c.want {
			t.Errorf("piModel(%q) = %q, want %q", c.args, got, c.want)
		}
	}
}

const piListing = `provider  model                 context  max-out  thinking  images
meta      muse-wonder-full-1.0  1M       131.1K   yes       yes
`

// fakePi answers --list-models with listing and auth check with code.
func fakePi(listing string, authCode int, calls *[]string) piRunner {
	return func(args ...string) ([]byte, int, error) {
		*calls = append(*calls, strings.Join(args, " "))
		if slices.Contains(args, "--list-models") {
			return []byte(listing), 0, nil
		}
		return nil, authCode, nil
	}
}

func TestCheckPiModel(t *testing.T) {
	cfg := defaultConfig()
	var calls []string
	if err := cfg.checkPiModel(fakePi(piListing, 0, &calls), []string{"--model", "meta/muse-wonder-full-1.0"}, "worker"); err != nil {
		t.Fatalf("a listed model failed: %v", err)
	}
	if err := cfg.checkPiModel(fakePi(piListing, 0, &calls), []string{"--model", "muse-wonder-full-1.0"}, "worker"); err != nil {
		t.Fatalf("a listed model without a provider failed: %v", err)
	}
	if err := cfg.checkPiModel(fakePi("", 0, &calls), []string{"--approve"}, "worker"); err != nil {
		t.Fatalf("no --model is pi's default and isn't checked: %v", err)
	}

	err := cfg.checkPiModel(fakePi(piListing, 1, &calls), []string{"--model", piWorkerModel}, "worker")
	if err == nil || !strings.Contains(err.Error(), "no credentials for anthropic") || !strings.Contains(err.Error(), "pi auth login anthropic") {
		t.Fatalf("missing sign-in: %v", err)
	}
	err = cfg.checkPiModel(fakePi(piListing, 0, &calls), []string{"--model", piCoordinatorModel}, "coordinator")
	if err == nil || !strings.Contains(err.Error(), "no model anthropic/claude-fable-5-2") || !strings.Contains(err.Error(), "coordinator_args") {
		t.Fatalf("a model pi doesn't know, with credentials: %v", err)
	}
	// Another provider's model of the same id doesn't count.
	err = cfg.checkPiModel(fakePi(piListing, 0, &calls), []string{"--model", "other/muse-wonder-full-1.0"}, "worker")
	if err == nil {
		t.Fatal("matched a model under the wrong provider")
	}
	calls = nil
	if err := cfg.checkPiModel(fakePi(piListing, 0, &calls), []string{"-e", "/x/provider.ts", "--model", "meta/muse-wonder-full-1.0"}, "worker"); err != nil || calls[0] != "-e /x/provider.ts --list-models muse-wonder-full-1.0" {
		t.Errorf("an extension's models aren't listed: %q, %v", calls, err)
	}
	for _, c := range calls {
		if strings.Contains(c, "print-") {
			t.Fatalf("read a credential: %q", c)
		}
	}
}

// piAutoListingAgyRow is pi's row for the default chain's Antigravity model:
// the tierless id, listed once, with thinking levels chosen by a :suffix.
const piAutoListingAgyRow = "antigravity    gemini-4-neon         1M       65.5K    yes       yes\n"

const piAutoListing = `provider       model                 context  max-out  thinking  images
quartermaster  worker-auto           272K     65.5K    yes       yes
quartermaster  coordinator-auto      272K     65.5K    yes       yes
` + piAutoListingAgyRow + `anthropic      claude-opus-5-5       1M       128K     yes       yes
anthropic      claude-fable-5-2      1M       128K     yes       yes
openai-codex   gpt-6.2-astra         272K     128K     yes       yes
`

func TestCheckPiVirtualModel(t *testing.T) {
	cfg := defaultConfig()
	var calls []string
	auto := []string{"--model", piWorkerVirtualModel, "-e", "/x/quartermaster.ts"}
	if err := cfg.checkPiModel(fakePi(piAutoListing, 0, &calls), auto, "worker"); err != nil {
		t.Fatalf("virtual model with full chain listed: %v", err)
	}
	if err := cfg.checkPiModel(fakePi(piAutoListing, 0, &calls), []string{"--model", piCoordinatorVirtualModel, "-e", "/x/qm.ts"}, "coordinator"); err != nil {
		t.Fatalf("coordinator virtual model: %v", err)
	}
	// Subset: Claude + OpenAI without Antigravity bridge still passes in a single --list-models call.
	calls = nil
	noAgy := strings.ReplaceAll(piAutoListing, piAutoListingAgyRow, "")
	if err := cfg.checkPiModel(fakePi(noAgy, 0, &calls), auto, "worker"); err != nil {
		t.Fatalf("virtual model without Antigravity bridge: %v", err)
	}
	if len(calls) != 1 || calls[0] != "-e /x/quartermaster.ts --list-models" {
		t.Errorf("virtual model fallback should invoke --list-models once, got %q", calls)
	}
	// Subset: Antigravity alone (when Claude and OpenAI are unavailable) still passes.
	onlyAgy := "provider       model                 context  max-out  thinking  images\nquartermaster  worker-auto           272K     65.5K    yes       yes\n" + piAutoListingAgyRow
	if err := cfg.checkPiModel(fakePi(onlyAgy, 1, &calls), auto, "worker"); err != nil {
		t.Fatalf("virtual model with only Antigravity listed: %v", err)
	}
	// No extension on the command line: a remote start, where the virtual
	// model is never registered.
	err := cfg.checkPiModel(fakePi(piAutoListing, 0, &calls), []string{"--model", piWorkerVirtualModel}, "worker")
	if err == nil || !strings.Contains(err.Error(), "only a pi start on this machine loads") {
		t.Fatalf("virtual model without the extension: %v", err)
	}
	// The extension loads but pi doesn't list the virtual model (old pi).
	err = cfg.checkPiModel(fakePi(piListing, 0, &calls), auto, "worker")
	if err == nil || !strings.Contains(err.Error(), "doesn't list") {
		t.Fatalf("virtual model not listed: %v", err)
	}
	// No physical model in the chain is usable: fail closed with actionable errors.
	onlyVirtual := "provider       model             context  max-out  thinking  images\nquartermaster  worker-auto       272K     65.5K    yes       yes\n"
	err = cfg.checkPiModel(fakePi(onlyVirtual, 1, &calls), auto, "worker")
	if err == nil || !strings.Contains(err.Error(), "no usable physical model") || !strings.Contains(err.Error(), piAntigravityModel) || !strings.Contains(err.Error(), "pi auth login anthropic") {
		t.Fatalf("virtual model with no usable physical model: %v", err)
	}
	// A configured chain with no usable model fails closed naming it.
	cfg.Agents = map[string]AgentConfig{"pi": {RouterWorkerModels: []string{"meta/muse-wonder-full-1.0"}}}
	err = cfg.checkPiModel(fakePi(piAutoListing, 0, &calls), auto, "worker")
	if err == nil || !strings.Contains(err.Error(), "meta/muse-wonder-full-1.0") {
		t.Fatalf("configured router chain missing: %v", err)
	}
	// Configured chain with :thinking suffixes strips :thinking when matching --list-models and auth check.
	calls = nil
	cfg.Agents = map[string]AgentConfig{"pi": {RouterWorkerModels: []string{"anthropic/claude-opus-5-5:high", "openai-codex/gpt-6.2-astra:xhigh"}}}
	if err := cfg.checkPiModel(fakePi(piAutoListing, 0, &calls), auto, "worker"); err != nil {
		t.Fatalf("virtual model with :thinking chain failed: %v", err)
	}
	if len(calls) != 1 || calls[0] != "-e /x/quartermaster.ts --list-models" {
		t.Errorf("expected single unfiltered --list-models call, got calls: %q", calls)
	}
	calls = nil
	cfg.Agents = map[string]AgentConfig{"pi": {RouterWorkerModels: []string{"anthropic/claude-opus-5-5:high"}}}
	err = cfg.checkPiModel(fakePi(onlyVirtual, 1, &calls), auto, "worker")
	if err == nil || !strings.Contains(err.Error(), "pi auth login anthropic") || !slices.Contains(calls, "auth check --provider anthropic") {
		t.Fatalf("missing :thinking model auth check: err=%v calls=%q", err, calls)
	}
}

// piAntigravityListing is what pi lists for the Antigravity provider: Neon
// under its tierless id only, so the thinking level is a :suffix.
const piAntigravityListing = `provider     model                          context  max-out  thinking  images
antigravity  claude-opus-5-5                1M       65.5K    yes       yes
antigravity  gemini-4-carbon                1M       65.5K    yes       yes
antigravity  gemini-4-hydrogen              1M       65.5K    yes       yes
antigravity  gemini-4-neon                  1M       65.5K    yes       yes
anthropic    claude-opus-5-5                1M       128K     yes       yes
`

// fakePiSearch answers like pi: `--list-models <search>` prints the rows
// whose "provider id" contains search (pi's fuzzy match, simplified), or
// `No models matching "<search>"`; a bare --list-models prints every row;
// auth check exits authCode.
func fakePiSearch(listing string, authCode int, calls *[]string) piRunner {
	return func(args ...string) ([]byte, int, error) {
		*calls = append(*calls, strings.Join(args, " "))
		i := slices.Index(args, "--list-models")
		if i < 0 {
			return nil, authCode, nil
		}
		if i+1 >= len(args) {
			return []byte(listing), 0, nil
		}
		search := args[i+1]
		header, rows, _ := strings.Cut(listing, "\n")
		var out strings.Builder
		for _, row := range strings.SplitAfter(rows, "\n") {
			if f := strings.Fields(row); len(f) >= 2 && strings.Contains(f[0]+" "+f[1], search) {
				out.WriteString(row)
			}
		}
		if out.Len() == 0 {
			return []byte("No models matching \"" + search + "\"\n"), 0, nil
		}
		return []byte(header + "\n" + out.String()), 0, nil
	}
}

// A model id pi doesn't list, from a provider that lists others, is a wrong
// id, not a missing sign-in: the error says it is not listed and names what
// the provider lists, even though `pi auth check` reports the provider not
// ready (as it can for a provider an extension or bridge supplies).
func TestCheckPiModelNotListed(t *testing.T) {
	cfg := defaultConfig()
	var calls []string
	err := cfg.checkPiModel(fakePiSearch(piAntigravityListing, 1, &calls), []string{"--model", "antigravity/gemini-4-neon-xhigh"}, "worker")
	if err == nil {
		t.Fatal("an unlisted id passed")
	}
	msg := err.Error()
	for _, want := range []string{
		"antigravity/gemini-4-neon-xhigh is not listed",
		"antigravity/gemini-4-neon for antigravity",
		"antigravity/gemini-4-carbon",
		"name it antigravity/gemini-4-neon:xhigh",
		"[agents.pi] args",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error lacks %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "no credentials") || strings.Contains(msg, "anthropic/") {
		t.Errorf("error blames credentials or names another provider's models: %s", msg)
	}
	if !slices.Equal(calls, []string{"--list-models gemini-4-neon-xhigh", "--list-models antigravity"}) {
		t.Errorf("calls = %q", calls)
	}

	// The tierless id with a thinking suffix is the listed model.
	calls = nil
	if err := cfg.checkPiModel(fakePiSearch(piAntigravityListing, 1, &calls), []string{"--model", piAntigravityModel}, "coordinator"); err != nil {
		t.Fatalf("%s: %v", piAntigravityModel, err)
	}

	// A model the provider's catalog lacks, with the provider signed in,
	// still points at models.json.
	err = cfg.checkPiModel(fakePiSearch(piAntigravityListing, 0, &calls), []string{"--model", piCoordinatorModel}, "coordinator")
	if err == nil || !strings.Contains(err.Error(), "anthropic/claude-fable-5-2 is not listed") || !strings.Contains(err.Error(), "anthropic/claude-opus-5-5 for anthropic") ||
		!strings.Contains(err.Error(), "~/.pi/agent/models.json") || strings.Contains(err.Error(), "antigravity/") {
		t.Errorf("catalog-missing model: %v", err)
	}

	// A coordinator's error names its own setting; an id with no fused
	// thinking level gets no suffix hint.
	err = cfg.checkPiModel(fakePiSearch(piAntigravityListing, 1, &calls), []string{"--model", "antigravity/gemini-5"}, "coordinator")
	if err == nil || !strings.Contains(err.Error(), "is not listed") || !strings.Contains(err.Error(), "coordinator_args") || strings.Contains(err.Error(), "name it") {
		t.Errorf("coordinator not-listed error: %v", err)
	}

	// Nothing listed for the provider and pi auth check failing: still a
	// missing sign-in.
	calls = nil
	err = cfg.checkPiModel(fakePiSearch("provider  model  context  max-out  thinking  images\n", 1, &calls), []string{"--model", "antigravity/gemini-4-neon-xhigh"}, "worker")
	if err == nil || !strings.Contains(err.Error(), "no credentials for antigravity") || !strings.Contains(err.Error(), "pi auth login antigravity") || strings.Contains(err.Error(), "not listed") {
		t.Fatalf("missing sign-in: %v", err)
	}
	if !slices.Contains(calls, "auth check --provider antigravity") {
		t.Errorf("no auth check: %q", calls)
	}
	// The provider lists nothing and is signed in: pi has no such model.
	err = cfg.checkPiModel(fakePiSearch(piAntigravityListing, 0, &calls), []string{"--model", "meta/muse-wonder-full-1.0"}, "worker")
	if err == nil || !strings.Contains(err.Error(), "no model meta/muse-wonder-full-1.0") {
		t.Fatalf("unknown model: %v", err)
	}
	// pi failing on the provider search falls back to the auth check.
	failSearch := func(args ...string) ([]byte, int, error) {
		if slices.Contains(args, "--list-models") && slices.Contains(args, "antigravity") {
			return nil, 0, errors.New("exec: killed")
		}
		return fakePiSearch(piAntigravityListing, 1, &calls)(args...)
	}
	if err := cfg.checkPiModel(failSearch, []string{"--model", "antigravity/gemini-4-neon-xhigh"}, "worker"); err == nil || !strings.Contains(err.Error(), "no credentials for antigravity") {
		t.Errorf("provider search failing: %v", err)
	}
	for _, c := range calls {
		if strings.Contains(c, "print-") {
			t.Fatalf("read a credential: %q", c)
		}
	}
}

// A virtual model whose chain has no usable model says, per entry, that an
// id is not listed where its provider lists others, and blames credentials
// only for a provider that lists nothing.
func TestCheckPiVirtualModelNotListed(t *testing.T) {
	cfg := defaultConfig()
	auto := []string{"--model", piWorkerVirtualModel, "-e", "/x/quartermaster.ts"}
	listing := "provider       model             context  max-out  thinking  images\nquartermaster  worker-auto       272K     65.5K    yes       yes\nantigravity    gemini-4-carbon   1M       65.5K    yes       yes\n"
	var calls []string
	err := cfg.checkPiModel(fakePiSearch(listing, 1, &calls), auto, "worker")
	if err == nil {
		t.Fatal("no usable chain model passed")
	}
	msg := err.Error()
	if !strings.Contains(msg, piAntigravityModel+": the worker model antigravity/gemini-4-neon is not listed by pi, which lists antigravity/gemini-4-carbon for antigravity") ||
		!strings.Contains(msg, "no credentials for anthropic") || !strings.Contains(msg, "no credentials for openai-codex") ||
		strings.Contains(msg, "no credentials for antigravity") {
		t.Errorf("chain error = %s", msg)
	}
	if slices.Contains(calls, "auth check --provider antigravity") {
		t.Errorf("checked credentials for a provider that lists models: %q", calls)
	}
	// A configured chain naming the tiered id points at the tierless one.
	cfg.Agents = map[string]AgentConfig{"pi": {RouterWorkerModels: []string{"antigravity/gemini-4-neon-xhigh"}}}
	err = cfg.checkPiModel(fakePiSearch("provider       model             context  max-out  thinking  images\nquartermaster  worker-auto       272K     65.5K    yes       yes\n"+piAutoListingAgyRow, 1, &calls), auto, "worker")
	if err == nil || !strings.Contains(err.Error(), "is not listed") || !strings.Contains(err.Error(), "name it antigravity/gemini-4-neon:xhigh") || strings.Contains(err.Error(), "no credentials") {
		t.Errorf("configured tiered id: %v", err)
	}
}

func TestPiModelListing(t *testing.T) {
	l := parsePiListing([]byte(piAntigravityListing + "No models matching \"x\"\n"))
	if got := l.providerModels("antigravity"); !slices.Equal(got, []string{"antigravity/claude-opus-5-5", "antigravity/gemini-4-carbon", "antigravity/gemini-4-hydrogen", "antigravity/gemini-4-neon"}) {
		t.Errorf("antigravity models = %q", got)
	}
	if l.has("provider", "model") || len(l.providerModels("provider")) != 0 || len(l.providerModels("")) != 0 {
		t.Error("the header row is a model")
	}
	var many []string
	for i := range piModelListMax + 2 {
		many = append(many, fmt.Sprintf("p/m%d", i))
	}
	if got := formatPiModelList("p", many); !strings.HasSuffix(got, "p/m9 and 2 more (`pi --list-models p`)") || strings.Contains(got, "p/m10") {
		t.Errorf("capped list = %q", got)
	}
	if got := formatPiModelList("p", many[:2]); got != "p/m0, p/m1" {
		t.Errorf("short list = %q", got)
	}
	for model, want := range map[string]string{
		"antigravity/gemini-4-neon-xhigh": "name it antigravity/gemini-4-neon:xhigh",
		"antigravity/gemini-4-neon-high":  "name it antigravity/gemini-4-neon:high",
		"antigravity/gemini-4-neon-turbo": "",
		"antigravity/gemini-5-xhigh":      "",
	} {
		if got := piThinkingSuffixHint(model, l.providerModels("antigravity")); (want == "") != (got == "") || !strings.Contains(got, want) {
			t.Errorf("hint(%s) = %q, want %q", model, got, want)
		}
	}
}

func TestPiDefaults(t *testing.T) {
	if piAntigravityModel != "antigravity/gemini-4-neon:xhigh" {
		t.Errorf("default Antigravity model = %q", piAntigravityModel)
	}
	rc := defaultConfig().routerConfig()
	if rc.WorkerModels[0] != piAntigravityModel || rc.CoordinatorModels[0] != piAntigravityModel || rc.WorkerModel != piAntigravityModel || rc.CoordinatorModel != piAntigravityModel {
		t.Errorf("default router chains = %+v", rc)
	}
	cfg := defaultConfig()
	if got := strings.Join(cfg.agentArgs("pi", false), " "); got != "--approve --model quartermaster/worker-auto" {
		t.Errorf("worker args = %q", got)
	}
	if got := strings.Join(cfg.coordinatorArgs("pi"), " "); got != "--approve --model quartermaster/coordinator-auto" {
		t.Errorf("coordinator args = %q", got)
	}
	if got := cfg.agentArgs("pi", true); slices.Contains(got, "--dangerously-skip-permissions") {
		t.Errorf("pi got another kind's bypass args: %q", got)
	}
	// A configured table replaces both; without coordinator_args the
	// coordinator runs what workers do.
	cfg.Agents = map[string]AgentConfig{"pi": {Args: []string{"--model", "openai/gpt-5.2"}}}
	if got := strings.Join(cfg.coordinatorArgs("pi"), " "); got != "--model openai/gpt-5.2" {
		t.Errorf("configured coordinator args = %q", got)
	}
	cfg.Agents["pi"] = AgentConfig{Args: []string{"--model", "a/w"}, CoordinatorArgs: []string{"--model", "a/c"}}
	if got := strings.Join(cfg.coordinatorArgs("pi"), " "); got != "--model a/c" {
		t.Errorf("coordinator_args = %q", got)
	}
	// Other kinds keep theirs.
	if got := defaultConfig().coordinatorArgs("claude"); len(got) != 0 {
		t.Errorf("claude coordinator args = %q", got)
	}
	if defaultConfig().WorkerAgent != "claude" || defaultConfig().CoordinatorAgent != "claude" {
		t.Error("pi became a default")
	}
}

func TestPiLaunch(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	cfg := defaultConfig()
	args, err := cfg.piLaunch(localHost, cfg.agentArgs("pi", false), "worker", "backend-ab12.1")
	if err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(stateDir(), "pi", "quartermaster.ts")
	if got, want := strings.Join(args, " "), "--approve --model quartermaster/worker-auto -e "+ext+" --quartermaster-router "+piRouterConfigPath()+" --quartermaster-control "+piControlSocket("backend-ab12-1")+" --session-id backend-ab12.1"; got != want {
		t.Errorf("worker args = %q, want %q", got, want)
	}
	if b, err := os.ReadFile(ext); err != nil || string(b) != string(piExtension) {
		t.Errorf("extension not written: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(stateDir(), "pi", "router.ts")); err != nil || string(b) != string(piRouterExtension) {
		t.Errorf("router extension not written: %v", err)
	}
	if _, err := os.Stat(piRouterConfigPath()); err != nil {
		t.Errorf("router config not written: %v", err)
	}
	if _, err := os.Stat(piQuotaSnapshotPath()); err != nil {
		t.Errorf("quota snapshot not written: %v", err)
	}
	// The control configuration starts asking about nothing.
	if b, err := os.ReadFile(filepath.Join(piControlDir(), "config.json")); err != nil || !strings.Contains(string(b), `"ask": []`) {
		t.Errorf("control config = %s, %v", b, err)
	}
	if fi, err := os.Stat(piControlDir()); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("control dir mode: %v %v", fi, err)
	}
	// The coordinator gets a separate inbox channel, not worker prompt access.
	// A remote worker gets neither file nor -e.
	fakePiTool(t, dir, piAutoListing, 0)
	args, err = cfg.piLaunch(localHost, cfg.coordinatorArgs("pi"), "coordinator", "")
	if err != nil || slices.Contains(args, "--session-id") || slices.Contains(args, "--quartermaster-control") || !slices.Contains(args, "--quartermaster-coordinator") || !slices.Contains(args, piCoordinatorSocket()) || !slices.Contains(args, ext) || !slices.Contains(args, "--quartermaster-router") {
		t.Errorf("coordinator args = %q, %v", args, err)
	}
}

// The delegated desk session starts with the coordinator's args but hears
// only its own channel: desk-inbox.sock, never the coordinator inbox or a
// worker's control socket.
func TestPiLaunchDeskRole(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	cfg := defaultConfig()
	args, err := cfg.piLaunch(localHost, cfg.coordinatorArgs("pi"), piDeskRole, "")
	if err != nil {
		t.Fatal(err)
	}
	i := slices.Index(args, "--quartermaster-desk")
	if i < 0 || i+1 >= len(args) || args[i+1] != piDeskSocket() {
		t.Fatalf("desk args = %q, want --quartermaster-desk %s", args, piDeskSocket())
	}
	for _, banned := range []string{"--quartermaster-coordinator", "--quartermaster-control", "--session-id"} {
		if slices.Contains(args, banned) {
			t.Errorf("desk args carry %s: %q", banned, args)
		}
	}
	if piArgsSetting(piDeskRole) != "coordinator_args" || piArgsSetting("coordinator") != "coordinator_args" || piArgsSetting("worker") != "args" {
		t.Error("model-check advice names the wrong [agents.pi] setting")
	}
}

// fakePiTool puts a pi on PATH that lists listing and logs its calls.
func fakePiTool(t *testing.T, dir, listing string, authCode int) {
	t.Helper()
	t.Setenv("FAKE_PI_LIST", listing)
	body := "#!/bin/sh\necho \"$*\" >> \"$LOG/pi.log\"\ncase \"$*\" in *--list-models*) printf '%s' \"$FAKE_PI_LIST\" ;; \"auth check\"*) exit " + string(rune('0'+authCode)) + " ;; esac\n"
	if err := os.WriteFile(filepath.Join(dir, "pi"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestDispatchPi(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, piAutoListing, 0)
	t.Setenv("FAKE_TASK", `[{"id":"b-1","title":"Do it","status":"open","labels":["next"]}]`)
	if _, err := dispatch(hostsConfig(), newHerdr(), "b-1", DispatchOpts{Kind: "pi"}); err != nil {
		t.Fatal(err)
	}
	if !hasLine(logLines(t, dir, "herdr"), "agent start b-1 --kind pi --pane w9:p1 --timeout 30000 -- --approve --model quartermaster/worker-auto -e "+filepath.Join(stateDir(), "pi", "quartermaster.ts")+" --quartermaster-router "+piRouterConfigPath()+" --quartermaster-control "+piControlSocket("b-1")+" --session-id b-1") {
		t.Errorf("pi not started on the task's session: %q", logLines(t, dir, "herdr"))
	}
}

func TestDispatchPiWithoutModelLeavesNothing(t *testing.T) {
	dir := fakeTools(t)
	fakePiTool(t, dir, "provider model\nquartermaster worker-auto\n", 1)
	t.Setenv("FAKE_TASK", `[{"id":"b-1","title":"Do it","status":"open","labels":["next"]}]`)
	_, err := dispatch(hostsConfig(), newHerdr(), "b-1", DispatchOpts{Kind: "pi"})
	if err == nil || !strings.Contains(err.Error(), "no usable physical model") || !strings.Contains(err.Error(), "pi auth login anthropic") {
		t.Fatalf("got %v", err)
	}
	if hasLine(logLines(t, dir, "herdr"), "worktree create") || hasLine(logLines(t, dir, "tasks"), "--claim") {
		t.Error("a failed model check still created a worktree or claimed the task")
	}
}
