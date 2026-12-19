package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// Built-in login recognisers (issue #435). With [login] enabled, a pending
// RUN: is a login when its whole command matches one of these or a
// [[logins]] entry. A recogniser is strict: the command is split on
// whitespace without a shell, and any shell metacharacter, an environment
// assignment, or a flag or argument not on the recogniser's list means the
// command is not a login and stays with the operator. No recogniser accepts
// a flag that carries a secret or a token on the command line.

// loginShellChars are characters a recognised login command never holds:
// pipes, redirections, substitutions, separators, quotes, globs, escapes.
const loginShellChars = "|&;<>()$`\\\"'*?[]{}~!#%^\n\r\t"

// loginValueRE is a flag value or positional argument a recogniser accepts.
var loginValueRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@:/+-]*$`)

// loginSecretFlags are never accepted, whatever a recogniser lists; they
// are named here so the refusal says why.
var loginSecretFlags = []string{"--with-token", "--token", "--password", "-p", "--client-secret", "--secret", "--access-token", "--refresh-token", "--federated-token", "--cred-file", "--key-file"}

// loginRecognizer is one built-in login command.
type loginRecognizer struct {
	Name   string
	Prefix []string
	// Values are flags that take one value; Bools take none.
	Values, Bools []string
	// Enums restrict a value flag to these values.
	Enums map[string][]string
	// MaxArgs is how many positional arguments may follow the prefix.
	MaxArgs int
	// Forms documents the accepted forms for `quartermaster login list`.
	Forms string
	// verify derives a read-only check that exits 0 when signed in and
	// prints no credential; nil when none can be derived.
	verify func(flags map[string]string, args []string) []string
	// NoVerify says why none is derived, for `login list` and docs.
	NoVerify string
}

var loginRecognizers = []loginRecognizer{
	{
		Name: "aws-sso", Prefix: []string{"aws", "sso", "login"},
		Values: []string{"--profile", "--sso-session"}, Bools: []string{"--no-browser", "--use-device-code"},
		Forms: "aws sso login [--profile NAME] [--sso-session NAME] [--no-browser] [--use-device-code]",
		verify: func(f map[string]string, _ []string) []string {
			if f["--sso-session"] != "" && f["--profile"] == "" {
				return nil // a session alone names no profile to check
			}
			v := []string{"aws", "sts", "get-caller-identity"}
			if p := f["--profile"]; p != "" {
				v = append(v, "--profile", p)
			}
			return v
		},
		NoVerify: "none with --sso-session and no --profile",
	},
	{
		Name: "gcloud", Prefix: []string{"gcloud", "auth", "login"},
		Bools: []string{"--no-browser", "--no-launch-browser"}, MaxArgs: 1,
		Forms:    "gcloud auth login [ACCOUNT] [--no-browser] [--no-launch-browser]",
		NoVerify: "none: gcloud has no read-only check that fails when signed out without printing a token",
	},
	{
		Name: "gcloud-adc", Prefix: []string{"gcloud", "auth", "application-default", "login"},
		Bools:    []string{"--no-browser", "--no-launch-browser"},
		Forms:    "gcloud auth application-default login [--no-browser] [--no-launch-browser]",
		NoVerify: "none: the only check prints an access token",
	},
	{
		Name: "gh", Prefix: []string{"gh", "auth", "login"},
		Values: []string{"--hostname", "--git-protocol"}, Bools: []string{"--web"},
		Enums: map[string][]string{"--git-protocol": {"https", "ssh"}},
		Forms: "gh auth login [--hostname HOST] [--web] [--git-protocol https|ssh]",
		verify: func(f map[string]string, _ []string) []string {
			v := []string{"gh", "auth", "status"}
			if h := f["--hostname"]; h != "" {
				v = append(v, "--hostname", h)
			}
			return v
		},
	},
	{
		Name: "az", Prefix: []string{"az", "login"},
		Values: []string{"--tenant"}, Bools: []string{"--use-device-code"},
		Forms:  "az login [--tenant TENANT] [--use-device-code]",
		verify: func(map[string]string, []string) []string { return []string{"az", "account", "show"} },
	},
}

// loginMatch is a recogniser's reading of a command.
type loginMatch struct {
	Recognizer string
	Verify     []string
}

// recognizeLogin reports whether cmd is, as a whole, a built-in login
// command, and if not, why not.
func recognizeLogin(cmd string) (loginMatch, string) {
	if strings.TrimSpace(cmd) == "" {
		return loginMatch{}, "empty command"
	}
	if i := strings.IndexAny(cmd, loginShellChars); i >= 0 {
		return loginMatch{}, fmt.Sprintf("it has the shell character %q", cmd[i])
	}
	toks := strings.Fields(cmd)
	if strings.Contains(toks[0], "=") {
		return loginMatch{}, "it starts with an environment assignment"
	}
	for _, r := range loginRecognizers {
		if len(toks) < len(r.Prefix) || !slices.Equal(toks[:len(r.Prefix)], r.Prefix) {
			continue
		}
		m, why := r.match(toks[len(r.Prefix):])
		if why != "" {
			return loginMatch{}, r.Name + ": " + why
		}
		return m, ""
	}
	return loginMatch{}, "no built-in recogniser for this command"
}

func (r loginRecognizer) match(rest []string) (loginMatch, string) {
	flags, args := map[string]string{}, []string(nil)
	seen := map[string]bool{}
	for i := 0; i < len(rest); i++ {
		t := rest[i]
		if !strings.HasPrefix(t, "-") {
			if len(args) >= r.MaxArgs {
				return loginMatch{}, fmt.Sprintf("unexpected argument %q", t)
			}
			if !loginValueRE.MatchString(t) {
				return loginMatch{}, fmt.Sprintf("argument %q is not a plain name", t)
			}
			args = append(args, t)
			continue
		}
		name, val, hasVal := strings.Cut(t, "=")
		if slices.Contains(loginSecretFlags, name) {
			return loginMatch{}, fmt.Sprintf("%s carries a secret on the command line", name)
		}
		if seen[name] {
			return loginMatch{}, fmt.Sprintf("%s given twice", name)
		}
		seen[name] = true
		switch {
		case slices.Contains(r.Bools, name):
			if hasVal {
				return loginMatch{}, fmt.Sprintf("%s takes no value", name)
			}
			flags[name] = "true"
		case slices.Contains(r.Values, name):
			if !hasVal {
				if i+1 >= len(rest) {
					return loginMatch{}, fmt.Sprintf("%s needs a value", name)
				}
				i++
				val = rest[i]
			}
			if !loginValueRE.MatchString(val) {
				return loginMatch{}, fmt.Sprintf("%s value %q is not a plain name", name, val)
			}
			if allowed, ok := r.Enums[name]; ok && !slices.Contains(allowed, val) {
				return loginMatch{}, fmt.Sprintf("%s must be one of %s", name, strings.Join(allowed, ", "))
			}
			flags[name] = val
		default:
			return loginMatch{}, fmt.Sprintf("flag %s is not on its list", name)
		}
	}
	m := loginMatch{Recognizer: r.Name}
	if r.verify != nil {
		m.Verify = r.verify(flags, args)
	}
	return m, ""
}

// loginKey is the label-safe key of a recognised command: one helper per
// distinct command.
func loginKey(recognizer, cmd string) string {
	sum := sha256.Sum256([]byte(normalizeRun(cmd)))
	return recognizer + "-" + hex.EncodeToString(sum[:4])
}

// loginBuiltinKeyRE matches a recognised command's key, which an entry name
// may not take.
var loginBuiltinKeyRE = regexp.MustCompile(`^(aws-sso|gcloud|gcloud-adc|gh|az)-[0-9a-f]{8}$`)
