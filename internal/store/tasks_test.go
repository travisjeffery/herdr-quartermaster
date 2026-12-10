package store_test

import (
	"regexp"
	"strings"
	"testing"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func TestNormalizeTaskIDPrefix(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"", ""},
		{"main", "main"},
		{"Org_A.Widgets", "org-a-widgets"},
		{"  My Repo  ", "my-repo"},
		{"--a--b--", "a-b"},
		{"123repo", "repo"},
		{"9-9-x9", "x9"},
		{"___", ""},
		{"42", ""},
		{"Ünïcode", "n-code"},
		{"a/b:c", "a-b-c"},
		{strings.Repeat("abcde-", 10), "abcde-abcde-abcde-abcde"},
	}
	agentName := regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	for _, tc := range cases {
		got := store.NormalizeTaskIDPrefix(tc.raw)
		if got != tc.want {
			t.Errorf("NormalizeTaskIDPrefix(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if got != "" && (!agentName.MatchString(got) || len(got) > store.MaxTaskIDPrefixLen || strings.HasSuffix(got, "-")) {
			t.Errorf("NormalizeTaskIDPrefix(%q) = %q is not a bounded agent-name prefix", tc.raw, got)
		}
		if again := store.NormalizeTaskIDPrefix(got); again != got {
			t.Errorf("NormalizeTaskIDPrefix not idempotent: %q -> %q", got, again)
		}
	}
	if store.NormalizeTaskIDPrefix(store.FallbackTaskIDPrefix) != store.FallbackTaskIDPrefix {
		t.Fatalf("fallback prefix is not normalized")
	}
	// <prefix>-<5-char short id> fits a 32-byte agent name.
	if store.MaxTaskIDPrefixLen+1+5 > 32 {
		t.Fatalf("MaxTaskIDPrefixLen %d too long for 32-byte agent names", store.MaxTaskIDPrefixLen)
	}
}
