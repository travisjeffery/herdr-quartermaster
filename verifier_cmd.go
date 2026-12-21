package main

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

// `quartermaster verifier dry-run <task>` runs the close verifier chain on a
// task exactly as `quartermaster close` would: the same prompts, backends,
// fallbacks, boundaries and [verifier] env. It records nothing. There is no
// journal record (so no round spent and no pass a later close could reuse),
// no note, status, label or inbox item, and no close. Use it to check a
// [verifier] change against a real task's acceptance criteria.

func init() {
	registerCommand(registeredCommand{
		Name:  "verifier",
		Usage: "dry-run <task>   run the close verifier on a task without recording or closing anything",
		Run: func(env commandEnv, args []string) error {
			return verifierCmd(env.Cfg, Tasks{}.Show, liveVerifierDryRunEnv(env.Cfg), args, env.Stdout)
		},
	})
}

const verifierUsage = "usage: quartermaster verifier dry-run <task>"

// errVerifierDryRunNotPassed is a dry run that ended without a pass; the
// output says how.
var errVerifierDryRunNotPassed = errors.New("verifier dry run did not pass")

// liveVerifierDryRunEnv is the part of closeEnv a dry run uses: running the
// verifier backends and finding them. Every field that writes is left nil.
func liveVerifierDryRunEnv(cfg Config) closeEnv {
	return closeEnv{
		verify:            func(dir, prompt string) (string, error) { return runVerifier(cfg.Verifier, dir, prompt) },
		verifyFallback:    runVerifier,
		verifierInstalled: verifierInstalledHere,
		now:               time.Now,
	}
}

func verifierCmd(cfg Config, show func(string) (Task, error), env closeEnv, args []string, w io.Writer) error {
	if len(args) != 2 || args[0] != "dry-run" || strings.HasPrefix(args[1], "-") {
		return errors.New(verifierUsage)
	}
	b, err := show(args[1])
	if err != nil {
		return err
	}
	return verifierDryRun(cfg, env, b, w)
}

// verifierDryRun runs the chain on b and prints each attempt and the outcome
// a close would have recorded. It returns nil only on a pass.
func verifierDryRun(cfg Config, env closeEnv, b Task, w io.Writer) error {
	if _, err := cfg.Verifier.command(); err != nil {
		return err
	}
	now := time.Now()
	if env.now != nil {
		now = env.now()
	}
	chain := verifierChain(cfg, env, b)
	chainContext := chainVerifierContext(chain)
	verifierContext := closeVerifierContext(cfg, chain, chainContext)
	absent := absentFallbacks(env, chain)
	fmt.Fprintf(w, "%s: verifier dry run: nothing is recorded, noted or closed.\n", b.ID)
	for i, l := range chain {
		fmt.Fprintf(w, "%s: chain[%d] %s\n", b.ID, i, describeVerifierLink(l.cfg, slices.Contains(absent, l.cfg.backendName()) && i > 0))
	}
	attempts, covErr := runVerifierChain(cfg, b, chain, absent, verifierContext, now, w)
	if covErr != nil {
		fmt.Fprintf(w, "%s: candidate pass rejected at the coverage boundary: %s\n", b.ID, covErr.Message)
		return fmt.Errorf("%w: %w", errVerifyCoverageRejected, covErr)
	}
	for i, a := range attempts {
		switch a.outcome {
		case verifierInfra, verifierAbsent:
			fmt.Fprintf(w, "%s: attempt %d %s: %s: %v\n", b.ID, i, a.backend, a.outcome, a.err)
		default:
			fmt.Fprintf(w, "%s: attempt %d %s: %s\n", b.ID, i, a.backend, a.outcome)
			for _, c := range a.res.Criteria {
				fmt.Fprintf(w, "  %s\n", c.formatLine())
			}
			writeWeakness(w, b.ID, a.res.CriteriaWeak)
		}
	}
	outcome := chainOutcome(attempts)
	summary := "no verifier could run: " + chainReasons(attempts)
	if n := verdictAttempt(attempts); n >= 0 {
		summary = attempts[n].summary + fallbackAudit(attempts)
	}
	if outcome == verifierUnverifiable {
		summary = couldNotCheck(attempts) + " " + summary
	}
	fmt.Fprintf(w, "%s: outcome %s (a close would record: %s)\n", b.ID, outcome, summary)
	if outcome != verifierPass {
		return fmt.Errorf("%s: %w (%s)", b.ID, errVerifierDryRunNotPassed, outcome)
	}
	return nil
}

// describeVerifierLink is one chain link in a line: backend, model, mode,
// time limit, how many allowlist entries it has and the env keys it sets.
// Env values are left out: they may name credentials.
func describeVerifierLink(v VerifierConfig, absent bool) string {
	parts := []string{"backend=" + v.backendName(), "mode=" + v.effectiveMode()}
	switch {
	case v.Model != "":
		parts = append(parts, "model="+v.Model)
	case len(v.ModelFamilies) > 0:
		parts = append(parts, "model_families="+strings.Join(v.ModelFamilies, ","))
	}
	parts = append(parts, fmt.Sprintf("minutes=%d", int(v.timeout()/time.Minute)))
	if n := len(v.AllowCommands); n > 0 {
		parts = append(parts, fmt.Sprintf("allow_commands=%d", n))
	}
	if n := len(v.AllowMCP); n > 0 {
		parts = append(parts, fmt.Sprintf("allow_mcp=%d", n))
	}
	if len(v.Env) > 0 {
		parts = append(parts, "env="+strings.Join(slices.Sorted(maps.Keys(v.Env)), ","))
	}
	if absent {
		parts = append(parts, "(not installed here)")
	}
	return strings.Join(parts, " ")
}
