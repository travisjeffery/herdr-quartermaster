package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func mem(key, value string) store.Memory { return store.Memory{Key: key, Value: value} }

func offerKeys(offer []taskMemoryMatch) []string {
	var out []string
	for _, m := range offer {
		out = append(out, m.mem.Key)
	}
	return out
}

// A lesson whose key names the repository and one title term should beat a
// lesson that merely contains several common title words in its body. That
// ordering is the whole point: the old rule counted matched terms first, so
// the body-word lesson won.
func TestTaskMemoryRankingPrefersNamedRepository(t *testing.T) {
	mems := []store.Memory{
		mem("alpha-outbox-delivery", "The outbox commits before it delivers."),
		mem("unrelated-notes", "Deliver the bounded quiet updates view with care and commit it."),
		mem("beta-outbox", "A different repository's outbox."),
	}
	// The common title words are common because the store is full of them,
	// which is what makes weighing terms differ from counting them.
	for i := range 60 {
		mems = append(mems, mem(fmt.Sprintf("bulk-%d", i), "bounded quiet updates view deliver care"))
	}
	ix := indexMemories(mems)
	title := "Deliver bounded quiet updates through the outbox"
	offer := ix.offerTaskMemories(title, []string{"repo:alpha", "personal"})
	if len(offer) == 0 || offer[0].mem.Key != "alpha-outbox-delivery" {
		t.Fatalf("offer = %v, want alpha-outbox-delivery first", offerKeys(offer))
	}
	if !offer[0].repoInKey || !offer[0].body {
		t.Fatalf("top match = %+v, want repository in key with a body", offer[0])
	}
	// Without the repository label there's no repository signal to use, and
	// prime doesn't guess one from the configuration.
	for _, m := range ix.offerTaskMemories(title, nil) {
		if m.repoInKey || m.repoInBody {
			t.Fatalf("unlabelled task got a repository signal: %+v", m)
		}
	}
}

// Two signals agreeing is enough where the title alone wasn't: one title term
// plus the repository in the key, or one title term plus a topical label.
func TestTaskMemoryEligibilityNeedsTwoSignals(t *testing.T) {
	mems := []store.Memory{
		mem("alpha-fencing", "Fencing tokens must increase."),
		mem("raft-election", "Elections need a quorum."),
		mem("cooking", "Salt the water."),
	}
	ix := indexMemories(mems)
	if got := offerKeys(ix.offerTaskMemories("Fencing", []string{"repo:alpha"})); len(got) != 1 || got[0] != "alpha-fencing" {
		t.Fatalf("repository plus one title term = %v", got)
	}
	if got := offerKeys(ix.offerTaskMemories("Election", []string{"role:raft"})); len(got) != 1 || got[0] != "raft-election" {
		t.Fatalf("label plus one title term = %v", got)
	}
	// One title term on its own still isn't a match, and a workflow label
	// doesn't count as a second signal.
	if got := ix.offerTaskMemories("Fencing", []string{"auto-dispatched", "lock:alpha", "review:required"}); len(got) != 0 {
		t.Fatalf("one title term with workflow labels offered %v", offerKeys(got))
	}
}

// A title that already names the repository shouldn't pay for that term twice,
// or every lesson from the repository outranks the lesson about the work.
func TestTaskMemoryRepoTermInTitleIsntCountedTwice(t *testing.T) {
	mems := []store.Memory{
		mem("alpha-unrelated", "Something about alpha entirely."),
		mem("release-changelog-version", "Bump the version, write the changelog, tag the release."),
	}
	ix := indexMemories(mems)
	offer := ix.offerTaskMemories("Alpha release: version bump and changelog", []string{"repo:alpha"})
	if len(offer) == 0 || offer[0].mem.Key != "release-changelog-version" {
		t.Fatalf("offer = %v, want the release lesson first", offerKeys(offer))
	}
	if !offer[1].repoInKey {
		t.Fatalf("repository affinity should still be recorded: %+v", offer[1])
	}
}

func TestTaskLabelTermsDropsWorkflow(t *testing.T) {
	got := taskLabelTerms([]string{
		"repo:alpha", "lock:cpu", "intake:personal", "review:required", "personal",
		"auto-dispatched", "role:security-review", "schedule:daily-report", "security",
	}, []string{"security"})
	want := []string{"review", "daily", "report"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("label terms = %v, want %v", got, want)
	}
}

// Bodies follow confidence and stay inside one bound across the whole offer,
// since prime is paid for again after every compaction.
func TestTaskMemoryBodiesAreBoundedAndEarned(t *testing.T) {
	long := strings.Repeat("lesson words here ", 200)
	mems := []store.Memory{
		mem("alpha-outbox-delivery", long),
		mem("alpha-outbox-crash", long),
		mem("alpha-outbox-tests", long),
		mem("body-only", "outbox delivery crash tests all appear in this body"),
	}
	ix := indexMemories(mems)
	offer := ix.offerTaskMemories("Outbox delivery after a crash", []string{"repo:alpha"})
	bodies := 0
	for _, m := range offer {
		if m.body {
			bodies++
			if m.mem.Key == "body-only" {
				t.Fatalf("a body-word match earned a paragraph: %+v", m)
			}
		}
	}
	if bodies != primeTaskMemoryBodies {
		t.Fatalf("bodies = %d, want %d (%v)", bodies, primeTaskMemoryBodies, offerKeys(offer))
	}
	var b strings.Builder
	renderTaskMemories(&b, "t-1", offer)
	if n := len([]rune(b.String())); n > primeTaskMemoryBodyChars+400 {
		t.Fatalf("rendered offer = %d runes, want the bodies inside %d plus the framing:\n%s", n, primeTaskMemoryBodyChars, b.String())
	}
	if !strings.Contains(b.String(), "memory get") {
		t.Fatalf("a cut body should say where the rest is:\n%s", b.String())
	}
	// Every match the journal will call a body actually rendered one: the
	// first long lesson must not eat the whole shared budget.
	for _, m := range offer {
		if m.body && (m.bodyRune < 200 || !strings.Contains(b.String(), "`"+m.mem.Key+"`: ")) {
			t.Fatalf("journaled body for %s did not render (%d runes):\n%s", m.mem.Key, m.bodyRune, b.String())
		}
	}
}

// Nothing matching falls back to recent lessons from the repository, as keys,
// and says so rather than dressing recency up as relevance.
func TestTaskMemoryRepoOnlyFallback(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	mems := []store.Memory{
		{Key: "alpha-old", Value: "old", UpdatedAt: now.Add(-72 * time.Hour)},
		{Key: "alpha-new", Value: "new", UpdatedAt: now},
		{Key: "beta-new", Value: "other", UpdatedAt: now},
	}
	ix := indexMemories(mems)
	offer := ix.offerTaskMemories("Zebra quilting", []string{"repo:alpha"})
	if got := offerKeys(offer); len(got) != 2 || got[0] != "alpha-new" {
		t.Fatalf("fallback = %v, want the newest alpha lessons first", got)
	}
	var b strings.Builder
	renderTaskMemories(&b, "t-1", offer)
	if !strings.Contains(b.String(), "No stored lesson matches") || strings.Contains(b.String(), "new\n") {
		t.Fatalf("fallback rendering should name keys and admit it:\n%s", b.String())
	}
	if got := ix.offerTaskMemories("Zebra quilting", nil); len(got) != 0 {
		t.Fatalf("a task naming no repository has no fallback, got %v", offerKeys(got))
	}
}

// The replay's copy of the old rule has to be the old rule.
func TestLegacyTaskMemoriesMatchesSearch(t *testing.T) {
	mems := []store.Memory{
		mem("alpha-outbox", "delivery crash commit"),
		mem("beta-notes", "outbox delivery crash commit quiet bounded"),
		mem("gamma", "outbox"),
		mem("delta-outbox-delivery", "nothing else"),
		mem("epsilon", "quiet bounded updates"),
	}
	title := "Bounded quiet outbox delivery after a crash"
	var want []string
	for _, h := range searchMemories(mems, title, primeTaskMemoryLimit) {
		if h.matched >= 2 {
			want = append(want, h.mem.Key)
		}
	}
	var got []string
	for _, h := range indexMemories(mems).legacyTaskMemories(title) {
		got = append(got, h.mem.Key)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("legacy = %v, want %v", got, want)
	}
}

// A task only sees the lessons that existed when it was created, so a lesson
// written because of a task can't count as one retrieval would have found.
func TestReplayMemoryRetrievalIsAsOfTheTask(t *testing.T) {
	day := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	mems := []store.Memory{
		{Key: "alpha-outbox", Value: "outbox delivery", CreatedAt: day.Add(48 * time.Hour)},
	}
	tasks := []store.Task{
		{ID: "t-early", Title: "Outbox delivery", Labels: []string{"repo:alpha"}, CreatedAt: day},
		{ID: "t-late", Title: "Outbox delivery", Labels: []string{"repo:alpha"}, CreatedAt: day.Add(72 * time.Hour)},
	}
	rep := replayMemoryRetrieval(tasks, mems)
	if rep.PresentNone != 1 || rep.Current.Surfaced != 1 || rep.Legacy.Surfaced != 1 {
		t.Fatalf("replay = %+v", rep)
	}
	if rep.Recent == nil || rep.Recent.Tasks != 1 || rep.Recent.Current.Surfaced != 1 {
		t.Fatalf("recent cohort = %+v", rep.Recent)
	}
}

// The report counts a task once however many times prime ran, and a fetch
// only counts against an offer that task had already seen.
func TestSummarizeMemoryJournal(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	offer := []taskMemoryMatch{
		{mem: mem("with-body", "x"), body: true, titleTerms: 3, titleKeyTerms: 2},
		{mem: mem("key-only", "x"), titleTerms: 2},
	}
	recs := []journalRecord{
		memoryFetchJournal("t-1", "key-only", now.Add(-time.Hour)), // before the offer
		memoryOfferJournal("t-1", offer, 100, []string{"repo:alpha"}, "Title", now),
		memoryOfferJournal("t-1", offer, 100, []string{"repo:alpha"}, "Title", now.Add(time.Hour)),
		memoryOfferJournal("t-2", nil, 100, nil, "Other", now),
		memoryFetchJournal("t-1", "key-only", now.Add(2*time.Hour)),
		memoryFetchJournal("t-1", "found-it-myself", now.Add(3*time.Hour)),
		memoryFetchJournal("", "key-only", now.Add(4*time.Hour)),
		{At: now, Kind: journalReview, Task: "t-1", Action: "request"},
	}
	rep := summarizeMemoryJournal(recs, now.Add(-24*time.Hour))
	if rep.Primes != 3 || rep.Tasks != 2 || rep.Surfaced != 1 || rep.Matched != 1 {
		t.Fatalf("offers = %+v", rep)
	}
	if rep.OfferedKeys != 2 || rep.OfferedBodies != 1 || rep.KeyOnlyKeys != 1 || rep.WithBody != 1 {
		t.Fatalf("offered = %+v", rep)
	}
	if rep.FetchedKeyOnly != 1 || rep.TasksThatFetch != 1 || rep.FetchedUnoffered != 2 {
		t.Fatalf("fetches = %+v", rep)
	}
	if rep.Fetches != 4 || rep.FetchesByTask != 3 {
		t.Fatalf("fetch counts = %+v", rep)
	}
	var b strings.Builder
	renderMemoryReport(&b, rep)
	if !strings.Contains(b.String(), "1/1 key-only") {
		t.Fatalf("report:\n%s", b.String())
	}
}

// Prime journals what it offered and `memory get` journals the fetch, which
// is what makes the rates measurable at all.
func TestPrimeAndFetchAreJournaled(t *testing.T) {
	h := newTaskHarness(storeBackendPG)
	var journal []journalRecord
	env := h.env(Config{}, map[string]string{"QUARTERMASTER_TASK": "t-1"})
	env.Journal = func(r journalRecord) error { journal = append(journal, r); return nil }
	h.fs.memories["alpha-outbox-delivery"] = mem("alpha-outbox-delivery", "Commit before delivering.")
	h.fs.tasks["t-1"] = &store.Task{
		ID: "t-1", Title: "Outbox delivery after a crash", Status: store.StatusInProgress,
		Labels: []string{"repo:alpha"},
	}
	if err := taskCmd(env, []string{"prime"}); err != nil {
		t.Fatalf("prime: %v", err)
	}
	if !strings.Contains(h.out.String(), "Commit before delivering.") {
		t.Fatalf("prime should carry the strong match's body:\n%s", h.out.String())
	}
	if err := memoryCLI(Config{}, env, []string{"get", "alpha-outbox-delivery"}, false); err != nil {
		t.Fatalf("memory get: %v", err)
	}
	if err := memoryCLI(Config{}, env, []string{"get", "no-such-key"}, false); err == nil {
		t.Fatal("a missing key should fail")
	}
	if len(journal) != 2 || journal[0].Action != "offer" || journal[1].Action != "fetch" {
		t.Fatalf("journal = %+v", journal)
	}
	if strings.Contains(journal[0].Text, "Commit before delivering") {
		t.Fatalf("the journal keeps keys and counts, not bodies: %s", journal[0].Text)
	}
	if journal[0].Task != "t-1" || journal[1].Task != "t-1" {
		t.Fatalf("journal tasks = %q, %q", journal[0].Task, journal[1].Task)
	}
}
