package main

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// What a worker's prime offers it from the stored memories, and the record
// that says whether the offer did any good.
//
// Prime used to rank on the task title alone, most matched terms first, and
// name three keys. Replaying that over a real store (memory replay) showed
// the hit rate was never the problem: with well over a thousand memories,
// almost any title shares two body words with something, so nearly every
// task surfaced three keys. What the replay did show is that the keys were
// often the wrong ones. Counting matched terms before weighing them lets a
// lesson that happens to contain six common words beat the lesson whose key
// names the system, and the title carries no signal about which repository
// or kind of work this is, even though the task states both.
//
// So retrieval scores three stated signals together and ranks by the score:
//
//   - the title, exactly as searchMemories weighs it (rare terms count for
//     more, a term in the key counts double);
//   - the repository the task names, when a memory's key names it too. A
//     body mention earns a fraction of that, because bodies mention
//     repositories in passing far more often than keys do;
//   - the task's topical labels, at three quarters weight. Labels that
//     describe workflow state rather than subject matter are dropped first.
//
// A memory is eligible when the title alone matches two terms, as before, or
// when two signals agree: the repository in the key plus a title or label
// term, or a title term plus a label term. When nothing is eligible and the
// task names a repository, prime falls back to the newest lessons whose keys
// name that repository, as keys only and said plainly, rather than dressing
// an arbitrary pick up as a match.
//
// Bodies follow confidence, not rank alone. The top matches arrive with
// their bodies only when the match is strong (see strongMemoryMatch), under
// a bound prime can afford to pay again after every compaction; everything
// else stays a key the worker can fetch. Every offer and every fetch is
// journaled, so `memory report` can answer how often a task surfaced
// anything and how often a worker read what it was offered, instead of the
// next tuning change having to guess.

const (
	// primeTaskMemoryOffer bounds how many memories a prime offers in all,
	// bodies and keys together.
	primeTaskMemoryOffer = 5
	// primeTaskMemoryBodies bounds how many of those carry their body.
	primeTaskMemoryBodies = 2
	// primeTaskMemoryBodyChars bounds the body text one prime inlines, in
	// runes across all bodies. A body that doesn't fit is cut at a word
	// boundary and points at `memory get` for the rest.
	primeTaskMemoryBodyChars = 1200
	// primeRepoOnlyLimit bounds the keys the repository-only fallback names.
	primeRepoOnlyLimit = 3

	// labelMatchWeight scales a label term against a title term. A label
	// names a kind of work, so it should break ties and pull the right shelf
	// forward without outvoting what this particular task says.
	labelMatchWeight = 0.75
	// repoBodyWeight scales a repository mentioned only in a body. Keys
	// name their subject; bodies mention neighbours, so this is a nudge.
	repoBodyWeight = 0.25
)

// workflowLabelPrefixes and workflowLabels are the labels that say where a
// task stands rather than what it's about. Matching them would surface
// lessons about the machinery of dispatch on every task the machinery
// touches, which is most of them.
var workflowLabelPrefixes = []string{
	"repo:", "lock:", "host:", "needs:", "intake:", "autonomy:", "review:", "rollout-target:",
}

var workflowLabels = map[string]bool{
	"next": true, "personal": true, "auto-dispatched": true, "stale-rejected": true,
	"proposed": true, "supervised": true, "needs-human": true, "multi-repo": true,
	"external-repo": true,
}

// taskRepoTerms is the repository a task names, split into terms. A task
// that names none gets no repository signal: routing sends it to the default
// repository, but plenty of unlabelled tasks aren't about that repository at
// all, and prime shouldn't guess on their behalf. Only the label's own name
// counts, not the configured path, since a directory can be called anything
// while the label is the name people write into keys.
func taskRepoTerms(labels []string) []string {
	for _, l := range labels {
		if name, ok := strings.CutPrefix(l, repoLabel); ok && strings.TrimSpace(name) != "" {
			return memoryTerms(name)
		}
	}
	return nil
}

// taskLabelTerms is a task's topical labels as terms: workflow labels
// dropped, a prefix like role: or schedule: stripped so the value is what
// matches, and anything the title already said left out so one word isn't
// counted twice for appearing in both places.
func taskLabelTerms(labels, titleTerms []string) []string {
	var out []string
	for _, l := range labels {
		if workflowLabels[l] || slices.ContainsFunc(workflowLabelPrefixes, func(p string) bool {
			return strings.HasPrefix(l, p)
		}) {
			continue
		}
		if _, value, ok := strings.Cut(l, ":"); ok {
			l = value
		}
		for _, w := range memoryTerms(l) {
			if !slices.Contains(out, w) && !slices.Contains(titleTerms, w) {
				out = append(out, w)
			}
		}
	}
	return out
}

// taskMemoryMatch is one offered memory and why it was offered. The counts
// ride along into the journal, since a hit rate without them can't tell a
// lesson that named the system from one that shared two body words.
type taskMemoryMatch struct {
	mem   store.Memory
	score float64
	// titleTerms and titleKeyTerms count the title terms the memory
	// contains anywhere, and in its key.
	titleTerms    int
	titleKeyTerms int
	labelTerms    int
	// repoInKey and repoInBody say the task's repository appears in the
	// key, or only in the body.
	repoInKey  bool
	repoInBody bool
	// repoOnly marks the fallback: nothing matched, so this is a recent
	// lesson from the repository rather than a match for the task.
	repoOnly bool
	// body is set once the offer decides this match carries its text,
	// and bodyText is that text as bounded. Deciding both at offer time
	// keeps the journal, the renderer and the replay from disagreeing
	// about what a worker actually saw.
	body     bool
	bodyText string
	bodyRune int
}

// strongMemoryMatch says a match is worth a paragraph of prime rather than a
// key. Either the key names two of the title's terms, which means the lesson
// is about this, or the key names the repository and the title agrees, or
// three title terms matched with at least one of them in the key. A match
// built only from body words never qualifies, however many there are.
func strongMemoryMatch(m taskMemoryMatch) bool {
	if m.repoOnly {
		return false
	}
	switch {
	case m.titleKeyTerms >= 2:
		return true
	case m.repoInKey && (m.titleKeyTerms >= 1 || m.titleTerms >= 2):
		return true
	case m.titleTerms >= 3 && m.titleKeyTerms >= 1:
		return true
	}
	return false
}

// memoryIndex is the memories with their word sets and document frequencies,
// built once so a replay over thousands of tasks doesn't re-split every body
// for each one.
type memoryIndex struct {
	mems   []store.Memory
	keys   []map[string]bool
	bodies []map[string]bool
	df     map[string]int
}

func indexMemories(mems []store.Memory) memoryIndex {
	ix := memoryIndex{mems: mems, df: map[string]int{}}
	ix.keys = make([]map[string]bool, len(mems))
	ix.bodies = make([]map[string]bool, len(mems))
	for i, m := range mems {
		ix.keys[i] = memoryWordSet(m.Key)
		ix.bodies[i] = memoryWordSet(m.Value)
		for w := range ix.keys[i] {
			ix.df[w]++
		}
		for w := range ix.bodies[i] {
			if !ix.keys[i][w] {
				ix.df[w]++
			}
		}
	}
	return ix
}

// idf weighs a term by how few memories contain it, as searchMemories does.
func (ix memoryIndex) idf(term string) float64 {
	df := ix.df[term]
	if df == 0 {
		return 0
	}
	return math.Log(1 + float64(len(ix.mems))/float64(df))
}

// match weighs terms against memory i: the score, how many terms it
// contains, and how many of those are in its key.
func (ix memoryIndex) match(i int, terms []string) (score float64, matched, inKey int) {
	for _, t := range terms {
		switch {
		case ix.keys[i][t]:
			score += keyMatchWeight * ix.idf(t)
			matched++
			inKey++
		case ix.bodies[i][t]:
			score += ix.idf(t)
			matched++
		}
	}
	return score, matched, inKey
}

// rankTaskMemories is every eligible memory for a task, best first, before
// the offer bounds it. Ties go to the key's alphabetical order so a prime
// doesn't reshuffle between compactions.
func (ix memoryIndex) rankTaskMemories(title string, labels []string) []taskMemoryMatch {
	titleTerms := memoryTerms(title)
	labelTerms := taskLabelTerms(labels, titleTerms)
	repoTerms := taskRepoTerms(labels)
	var out []taskMemoryMatch
	for i, m := range ix.mems {
		titleScore, tm, tkey := ix.match(i, titleTerms)
		labelScore, lm, _ := ix.match(i, labelTerms)
		var repoScore float64
		repoInKey, repoInBody := false, false
		for _, t := range repoTerms {
			// A title that already names the repository has been paid for
			// that term once. The label still confirms the affinity, which
			// eligibility and confidence use, but scoring it again would let
			// any lesson from the repository outrank the one about the work.
			stated := slices.Contains(titleTerms, t)
			switch {
			case ix.keys[i][t]:
				if !stated {
					repoScore += keyMatchWeight * ix.idf(t)
				}
				repoInKey = true
			case ix.bodies[i][t]:
				if !stated {
					repoScore += repoBodyWeight * keyMatchWeight * ix.idf(t)
				}
				repoInBody = true
			}
		}
		if !(tm >= 2 || (repoInKey && (tm >= 1 || lm >= 1)) || (tm >= 1 && lm >= 1)) {
			continue
		}
		out = append(out, taskMemoryMatch{
			mem:           m,
			score:         titleScore + labelMatchWeight*labelScore + repoScore,
			titleTerms:    tm,
			titleKeyTerms: tkey,
			labelTerms:    lm,
			repoInKey:     repoInKey,
			repoInBody:    repoInBody && !repoInKey,
		})
	}
	slices.SortFunc(out, func(a, b taskMemoryMatch) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.mem.Key, b.mem.Key)
	})
	return out
}

// repoOnlyMemories is the fallback for a task nothing matched: the newest
// lessons whose keys name its repository. Newest rather than best, since
// there's no signal left to rank by and a recent lesson is at least about
// the repository as it stands now.
func (ix memoryIndex) repoOnlyMemories(labels []string, limit int) []taskMemoryMatch {
	repoTerms := taskRepoTerms(labels)
	if len(repoTerms) == 0 {
		return nil
	}
	var out []taskMemoryMatch
	for i, m := range ix.mems {
		if slices.ContainsFunc(repoTerms, func(t string) bool { return ix.keys[i][t] }) {
			out = append(out, taskMemoryMatch{mem: m, repoInKey: true, repoOnly: true})
		}
	}
	slices.SortFunc(out, func(a, b taskMemoryMatch) int {
		if c := b.mem.UpdatedAt.Compare(a.mem.UpdatedAt); c != 0 {
			return c
		}
		if c := b.mem.CreatedAt.Compare(a.mem.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.mem.Key, b.mem.Key)
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// offerTaskMemories is what prime puts in front of a worker: the best matches
// up to the offer bound, with bodies marked on the strong ones at the top, or
// the repository-only fallback when nothing matched at all. A strong match
// below a weak one still gets its body if a body slot is left, since
// confidence is what the paragraph is buying.
func (ix memoryIndex) offerTaskMemories(title string, labels []string) []taskMemoryMatch {
	ranked := ix.rankTaskMemories(title, labels)
	if len(ranked) == 0 {
		return ix.repoOnlyMemories(labels, primeRepoOnlyLimit)
	}
	if len(ranked) > primeTaskMemoryOffer {
		ranked = ranked[:primeTaskMemoryOffer]
	}
	// The budget decides here, not at render time: the journal records
	// which lessons carried a body, and a match marked with one the
	// renderer then dropped for want of room would skew the key-only
	// fetch rate the report exists to measure. Strong matches share the
	// budget, so one long lesson can't eat the second one's paragraph;
	// room a short lesson doesn't use goes to the next.
	var strong []int
	for i := range ranked {
		if len(strong) < primeTaskMemoryBodies && strongMemoryMatch(ranked[i]) &&
			strings.TrimSpace(ranked[i].mem.Value) != "" {
			strong = append(strong, i)
		}
	}
	budget := primeTaskMemoryBodyChars
	for n, i := range strong {
		limit := budget / (len(strong) - n)
		text, spent := boundedMemoryBody(ranked[i].mem.Key, ranked[i].mem.Value, limit)
		if text == "" {
			continue
		}
		ranked[i].body, ranked[i].bodyText, ranked[i].bodyRune = true, text, spent
		budget -= spent
	}
	return ranked
}

// boundedMemoryBody cuts a body to at most limit runes at a word boundary,
// saying where the rest is. It returns the text and the runes it spent, so
// the caller can hold a bound across several bodies.
func boundedMemoryBody(key, value string, limit int) (string, int) {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if limit <= 0 {
		return "", 0
	}
	if len(runes) <= limit {
		return value, len(runes)
	}
	cut := string(runes[:limit])
	if i := strings.LastIndexAny(cut, " \n\t"); i > limit/2 {
		cut = cut[:i]
	}
	cut = strings.TrimSpace(cut)
	return fmt.Sprintf("%s… (cut here; `quartermaster memory get %s` has the rest)", cut, key), len([]rune(cut))
}

// renderTaskMemories writes an offer into prime. Bodies come first under
// their keys, then the keys worth fetching, and the fallback says outright
// that nothing matched so a worker doesn't read recency as relevance.
func renderTaskMemories(b *strings.Builder, task string, offer []taskMemoryMatch) {
	if len(offer) == 0 {
		return
	}
	if offer[0].repoOnly {
		keys := make([]string, 0, len(offer))
		for _, m := range offer {
			keys = append(keys, "`"+m.mem.Key+"`")
		}
		fmt.Fprintf(b, "- No stored lesson matches %s. The newest lessons from its repository are %s; they're recent, not necessarily relevant.\n",
			task, strings.Join(keys, ", "))
		return
	}
	var keys []string
	var bodies strings.Builder
	for _, m := range offer {
		if m.body && m.bodyText != "" {
			fmt.Fprintf(&bodies, "  - `%s`: %s\n", m.mem.Key, strings.ReplaceAll(m.bodyText, "\n", " "))
			continue
		}
		keys = append(keys, "`"+m.mem.Key+"`")
	}
	if bodies.Len() > 0 {
		fmt.Fprintf(b, "- Lessons that look like they apply to %s:\n%s", task, bodies.String())
	}
	if len(keys) > 0 {
		fmt.Fprintf(b, "- More lessons that may apply to %s: %s. Fetch one with `quartermaster memory get <key>`.\n",
			task, strings.Join(keys, ", "))
	}
}

// ---------------------------------------------------------------------------
// The journal record, and the rates it makes measurable
// ---------------------------------------------------------------------------

// memoryOfferRecord is one prime's offer, journaled as JSON in the record's
// text. Keys and counts only, never bodies: the journal is an audit trail,
// not a second copy of the memory store.
type memoryOfferRecord struct {
	Offered []memoryOfferedKey `json:"offered"`
	// Memories is how many were stored when prime ran, so a rate from a
	// small store isn't compared with one from a large store unknowingly.
	Memories int `json:"memories"`
	// Repo and Labels say which signals the task stated at all.
	Repo   bool `json:"repo,omitempty"`
	Labels int  `json:"label_terms,omitempty"`
}

type memoryOfferedKey struct {
	Key           string  `json:"key"`
	Body          bool    `json:"body,omitempty"`
	RepoOnly      bool    `json:"repo_only,omitempty"`
	RepoInKey     bool    `json:"repo_in_key,omitempty"`
	TitleTerms    int     `json:"title_terms"`
	TitleKeyTerms int     `json:"title_key_terms"`
	LabelTerms    int     `json:"label_terms,omitempty"`
	Score         float64 `json:"score,omitempty"`
}

func memoryOfferJournal(task string, offer []taskMemoryMatch, memories int, labels []string, title string, now time.Time) journalRecord {
	rec := memoryOfferRecord{
		Offered:  []memoryOfferedKey{},
		Memories: memories,
		Repo:     len(taskRepoTerms(labels)) > 0,
		Labels:   len(taskLabelTerms(labels, memoryTerms(title))),
	}
	for _, m := range offer {
		rec.Offered = append(rec.Offered, memoryOfferedKey{
			Key:           m.mem.Key,
			Body:          m.body,
			RepoOnly:      m.repoOnly,
			RepoInKey:     m.repoInKey,
			TitleTerms:    m.titleTerms,
			TitleKeyTerms: m.titleKeyTerms,
			LabelTerms:    m.labelTerms,
			Score:         math.Round(m.score*100) / 100,
		})
	}
	text, _ := json.Marshal(rec)
	return journalRecord{
		At: now, Kind: journalMemory, Task: task, Class: -1,
		Action: "offer", Pass: len(offer) > 0, Text: string(text),
	}
}

// memoryFetchJournal records a `memory get`. A fetch with no task is a person
// or a coordinator reading, and the report keeps it out of the worker rates.
func memoryFetchJournal(task, key string, now time.Time) journalRecord {
	text, _ := json.Marshal(map[string]string{"key": key})
	return journalRecord{
		At: now, Kind: journalMemory, Task: task, Class: -1,
		Action: "fetch", Pass: true, Text: string(text),
	}
}

// memoryReport is what the journal says about retrieval over a window. Prime
// runs again after every compaction, so the rates count a task once, on its
// first offer in the window, and Primes says how many times prime actually
// ran beside that.
type memoryReport struct {
	Since  time.Time `json:"since"`
	Primes int       `json:"primes"`
	Tasks  int       `json:"tasks"`
	// Surfaced counts tasks whose first offer wasn't empty, split by whether
	// anything actually matched or the repository fallback filled in.
	Surfaced       int `json:"surfaced"`
	Matched        int `json:"matched"`
	RepoOnly       int `json:"repo_only"`
	WithBody       int `json:"with_body"`
	OfferedKeys    int `json:"offered_keys"`
	OfferedBodies  int `json:"offered_bodies"`
	Fetches        int `json:"fetches"`
	FetchesByTask  int `json:"fetches_by_task"`
	FetchedOffered int `json:"fetched_offered_keys"`
	// FetchedKeyOnly is the same count over the keys that arrived without a
	// body, which is the fetch rate that means something: nobody needs to
	// fetch a lesson prime already printed.
	KeyOnlyKeys      int `json:"key_only_keys"`
	FetchedKeyOnly   int `json:"fetched_key_only_keys"`
	TasksThatFetch   int `json:"tasks_that_fetched_offered"`
	FetchedUnoffered int `json:"fetched_unoffered_keys"`
}

func summarizeMemoryJournal(recs []journalRecord, since time.Time) memoryReport {
	rep := memoryReport{Since: since}
	type offer struct {
		at   time.Time
		keys map[string]memoryOfferedKey
	}
	first := map[string]*offer{}
	var order []string
	type fetch struct {
		task, key string
		at        time.Time
	}
	var fetches []fetch
	for _, r := range recs {
		if r.Kind != journalMemory {
			continue
		}
		switch r.Action {
		case "offer":
			rep.Primes++
			if r.Task == "" {
				continue
			}
			var rec memoryOfferRecord
			if json.Unmarshal([]byte(r.Text), &rec) != nil {
				continue
			}
			if _, seen := first[r.Task]; seen {
				continue
			}
			o := &offer{at: r.At, keys: map[string]memoryOfferedKey{}}
			for _, k := range rec.Offered {
				o.keys[k.Key] = k
			}
			first[r.Task] = o
			order = append(order, r.Task)
			rep.Tasks++
			if len(rec.Offered) > 0 {
				rep.Surfaced++
				if rec.Offered[0].RepoOnly {
					rep.RepoOnly++
				} else {
					rep.Matched++
				}
			}
			body := false
			for _, k := range rec.Offered {
				rep.OfferedKeys++
				if k.Body {
					rep.OfferedBodies++
					body = true
				} else {
					rep.KeyOnlyKeys++
				}
			}
			if body {
				rep.WithBody++
			}
		case "fetch":
			rep.Fetches++
			var rec struct {
				Key string `json:"key"`
			}
			if json.Unmarshal([]byte(r.Text), &rec) != nil || rec.Key == "" {
				continue
			}
			fetches = append(fetches, fetch{task: r.Task, key: rec.Key, at: r.At})
		}
	}
	// A fetch only counts against an offer the same task had already seen.
	// Fetching a key before prime offered it is a worker searching well, not
	// evidence the offer worked.
	fetched := map[string]map[string]bool{}
	unoffered := map[string]map[string]bool{}
	for _, f := range fetches {
		if f.task == "" {
			continue
		}
		rep.FetchesByTask++
		o := first[f.task]
		if o != nil && !f.at.Before(o.at) {
			if _, ok := o.keys[f.key]; ok {
				if fetched[f.task] == nil {
					fetched[f.task] = map[string]bool{}
				}
				fetched[f.task][f.key] = true
				continue
			}
		}
		if unoffered[f.task] == nil {
			unoffered[f.task] = map[string]bool{}
		}
		unoffered[f.task][f.key] = true
	}
	for _, task := range order {
		keys := fetched[task]
		if len(keys) > 0 {
			rep.TasksThatFetch++
		}
		for k := range keys {
			rep.FetchedOffered++
			if !first[task].keys[k].Body {
				rep.FetchedKeyOnly++
			}
		}
	}
	for _, keys := range unoffered {
		rep.FetchedUnoffered += len(keys)
	}
	return rep
}

func per(n, d int) int {
	if d == 0 {
		return 0
	}
	return n / d
}

func pct(n, d int) string {
	if d == 0 {
		return "—"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(n)/float64(d))
}

func renderMemoryReport(b *strings.Builder, rep memoryReport) {
	fmt.Fprintf(b, "Memory retrieval since %s: %d prime(s) over %d task(s), counted on each task's first offer.\n",
		rep.Since.Format("2006-01-02 15:04"), rep.Primes, rep.Tasks)
	if rep.Tasks == 0 {
		b.WriteString("Nothing journaled yet. Offers are recorded when a worker's prime runs, so this fills in as work is dispatched.\n")
		return
	}
	fmt.Fprintf(b, "- Surfaced something: %d/%d tasks (%s); %d matched, %d repository-only fallback, %d empty.\n",
		rep.Surfaced, rep.Tasks, pct(rep.Surfaced, rep.Tasks), rep.Matched, rep.RepoOnly, rep.Tasks-rep.Surfaced)
	fmt.Fprintf(b, "- Bodies: %d task(s) got at least one (%s), %d with a body and %d key-only of %d offered.\n",
		rep.WithBody, pct(rep.WithBody, rep.Tasks), rep.OfferedBodies, rep.KeyOnlyKeys, rep.OfferedKeys)
	fmt.Fprintf(b, "- Fetched what was offered: %d/%d key-only lessons (%s), by %d task(s). %d offered lesson(s) fetched in all, bodies included.\n",
		rep.FetchedKeyOnly, rep.KeyOnlyKeys, pct(rep.FetchedKeyOnly, rep.KeyOnlyKeys), rep.TasksThatFetch, rep.FetchedOffered)
	fmt.Fprintf(b, "- Fetches: %d in the window, %d by a worker on a task; %d distinct lesson(s) a worker fetched that prime hadn't offered it.\n",
		rep.Fetches, rep.FetchesByTask, rep.FetchedUnoffered)
	b.WriteString("A low key-only fetch rate doesn't say the keys were wrong on its own: keys describe their lesson, and a worker can often tell from the key that it doesn't apply. Read it beside the unoffered count, which is what workers had to go and find themselves.\n")
}

// ---------------------------------------------------------------------------
// Replaying retrieval over the store
// ---------------------------------------------------------------------------

// legacyTaskMemories is what prime did before this change, kept only so a
// replay can put the two beside each other on the same tasks: the title
// alone, most matched terms first, three keys, two terms required. It reads
// the index rather than calling searchMemories, which would re-split every
// body for every task in the store, and a test holds the two to the same
// answer.
func (ix memoryIndex) legacyTaskMemories(title string) []memoryHit {
	terms := memoryTerms(title)
	var hits []memoryHit
	for i, m := range ix.mems {
		score, matched, _ := ix.match(i, terms)
		if score > 0 {
			hits = append(hits, memoryHit{mem: m, score: score, matched: matched})
		}
	}
	slices.SortFunc(hits, func(a, b memoryHit) int {
		if a.matched != b.matched {
			return b.matched - a.matched
		}
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		return strings.Compare(a.mem.Key, b.mem.Key)
	})
	if len(hits) > primeTaskMemoryLimit {
		hits = hits[:primeTaskMemoryLimit]
	}
	var out []memoryHit
	for _, h := range hits {
		if h.matched >= 2 {
			out = append(out, h)
		}
	}
	return out
}

// memoryReplaySide is one retrieval rule measured over the same tasks. The
// counts beyond Surfaced exist because Surfaced saturates on a large store:
// nearly any title shares two body words with something, so the question
// worth answering is whether what surfaced named the repository or the
// system, not whether the list was empty.
type memoryReplaySide struct {
	Surfaced int `json:"surfaced"`
	// RepoInKey counts tasks naming a repository that got at least one
	// lesson whose key names it, and Slots/RepoSlots say how much of the
	// offer that was.
	RepoInKey int `json:"repo_in_key"`
	RepoTop   int `json:"repo_top"`
	Slots     int `json:"slots"`
	RepoSlots int `json:"repo_slots"`
	KeySlots  int `json:"key_slots"`
	BodyOnly  int `json:"body_only_slots"`
	WithBody  int `json:"with_body,omitempty"`
	Bodies    int `json:"bodies,omitempty"`
	BodyChars int `json:"body_chars,omitempty"`
	RepoOnly  int `json:"repo_only,omitempty"`
}

type memoryReplay struct {
	Tasks      int              `json:"tasks"`
	RepoTasks  int              `json:"repo_tasks"`
	Memories   int              `json:"memories"`
	Dispatched int              `json:"dispatched_tasks"`
	Legacy     memoryReplaySide `json:"legacy"`
	Current    memoryReplaySide `json:"current"`
	// CurrentTop3 is the current rule cut to the old rule's three slots.
	// Five slots against three would flatter the new rule on every count
	// that asks whether a task got at least one of something.
	CurrentTop3 memoryReplaySide `json:"current_top3"`
	OverlapTop3 int              `json:"overlap_top3_slots"`
	// AsOfTask says each task was measured against the memories that existed
	// when it was created. Without that, a lesson written because of a task
	// counts as a lesson retrieval would have found for it.
	AsOfTask bool `json:"as_of_task"`
	// NoTimestamp counts memories with no creation time, which a replay has
	// to treat as always present.
	NoTimestamp int `json:"memories_without_timestamp"`
	// Present is how many lessons existed when each task was created, summed
	// and counted in bands. A store whose lessons mostly arrived after its
	// tasks replays most tasks against nearly nothing, and a reader who
	// doesn't know that will read the hit rate as a property of the rule.
	PresentTotal int `json:"present_total"`
	PresentNone  int `json:"tasks_with_no_lessons"`
	PresentFew   int `json:"tasks_with_under_100_lessons"`
	// Recent is the same measurement over the tasks created while at least
	// half today's lessons already existed, which is the cohort that says
	// anything about retrieval as it stands now.
	Recent *memoryReplay `json:"recent,omitempty"`
	// RecentSince is when that cohort starts.
	RecentSince time.Time `json:"recent_since,omitzero"`
}

// replayMemoryRetrieval measures both rules over tasks. Each task sees only
// the memories created no later than it was, since a store's lessons are
// largely the residue of its tasks and measuring today's store against
// yesterday's titles flatters whichever rule you prefer.
func replayMemoryRetrieval(tasks []store.Task, mems []store.Memory) memoryReplay {
	rep := memoryReplay{Memories: len(mems), AsOfTask: true}
	for _, m := range mems {
		if m.CreatedAt.IsZero() {
			rep.NoTimestamp++
		}
	}
	sorted := slices.Clone(mems)
	slices.SortFunc(sorted, func(a, b store.Memory) int { return a.CreatedAt.Compare(b.CreatedAt) })
	ordered := slices.Clone(tasks)
	slices.SortFunc(ordered, func(a, b store.Task) int { return a.CreatedAt.Compare(b.CreatedAt) })

	// The index is rebuilt as the store grows rather than once a task: a
	// task only needs the memories that predated it, and rebuilding when
	// that set changes keeps a few thousand tasks to a few hundred indexes.
	var ix memoryIndex
	indexed := -1
	present := func(at time.Time) []store.Memory {
		n := 0
		for n < len(sorted) && (sorted[n].CreatedAt.IsZero() || !sorted[n].CreatedAt.After(at)) {
			n++
		}
		if at.IsZero() {
			n = len(sorted)
		}
		if n != indexed {
			ix = indexMemories(sorted[:n])
			indexed = n
		}
		return sorted[:n]
	}

	var recentTasks []store.Task
	for _, t := range ordered {
		rep.Tasks++
		if strings.Contains(t.Notes, "dispatched") {
			rep.Dispatched++
		}
		present(t.CreatedAt)
		mems := ix.mems
		rep.PresentTotal += len(mems)
		if len(mems) == 0 {
			rep.PresentNone++
		}
		if len(mems) < 100 {
			rep.PresentFew++
		}
		if len(mems)*2 >= len(sorted) && len(sorted) > 0 {
			if rep.RecentSince.IsZero() {
				rep.RecentSince = t.CreatedAt
			}
			recentTasks = append(recentTasks, t)
		}
		repoTerms := taskRepoTerms(t.Labels)
		if len(repoTerms) > 0 {
			rep.RepoTasks++
		}
		titleTerms := memoryTerms(t.Title)
		repoInKey := func(key string) bool {
			set := memoryWordSet(key)
			return slices.ContainsFunc(repoTerms, func(w string) bool { return set[w] })
		}
		keyTerms := func(key string) int {
			set := memoryWordSet(key)
			n := 0
			for _, w := range titleTerms {
				if set[w] {
					n++
				}
			}
			return n
		}

		legacy := ix.legacyTaskMemories(t.Title)
		if len(legacy) > 0 {
			rep.Legacy.Surfaced++
		}
		for i, h := range legacy {
			rep.Legacy.Slots++
			if repoInKey(h.mem.Key) {
				rep.Legacy.RepoSlots++
				if i == 0 {
					rep.Legacy.RepoTop++
				}
			}
			if keyTerms(h.mem.Key) > 0 {
				rep.Legacy.KeySlots++
			} else {
				rep.Legacy.BodyOnly++
			}
		}
		if len(repoTerms) > 0 && slices.ContainsFunc(legacy, func(h memoryHit) bool { return repoInKey(h.mem.Key) }) {
			rep.Legacy.RepoInKey++
		}

		offer := ix.offerTaskMemories(t.Title, t.Labels)
		count := func(side *memoryReplaySide, offer []taskMemoryMatch) {
			if len(offer) > 0 {
				side.Surfaced++
				if offer[0].repoOnly {
					side.RepoOnly++
				}
			}
			body := false
			budget := primeTaskMemoryBodyChars
			for i, m := range offer {
				side.Slots++
				if m.repoInKey {
					side.RepoSlots++
					if i == 0 {
						side.RepoTop++
					}
				}
				if m.titleKeyTerms > 0 || m.repoInKey {
					side.KeySlots++
				} else {
					side.BodyOnly++
				}
				if m.body && budget > 0 {
					_, spent := boundedMemoryBody(m.mem.Key, m.mem.Value, budget)
					budget -= spent
					side.BodyChars += spent
					side.Bodies++
					body = true
				}
			}
			if body {
				side.WithBody++
			}
			if len(repoTerms) > 0 && slices.ContainsFunc(offer, func(m taskMemoryMatch) bool { return m.repoInKey }) {
				side.RepoInKey++
			}
		}
		count(&rep.Current, offer)
		count(&rep.CurrentTop3, offer[:min(3, len(offer))])
		top := offer[:min(3, len(offer))]
		for _, h := range legacy {
			if slices.ContainsFunc(top, func(m taskMemoryMatch) bool { return m.mem.Key == h.mem.Key }) {
				rep.OverlapTop3++
			}
		}
	}
	if len(recentTasks) > 0 && len(recentTasks) < rep.Tasks {
		recent := replayMemoryRetrievalCohort(recentTasks, mems)
		rep.Recent = &recent
	}
	return rep
}

// replayMemoryRetrievalCohort measures a subset without deriving a further
// cohort from it.
func replayMemoryRetrievalCohort(tasks []store.Task, mems []store.Memory) memoryReplay {
	rep := replayMemoryRetrieval(tasks, mems)
	rep.Recent = nil
	rep.RecentSince = time.Time{}
	return rep
}

func renderMemoryReplay(b *strings.Builder, rep memoryReplay) {
	fmt.Fprintf(b, "Replayed %d task(s) against %d stored lesson(s), each task seeing only the lessons that existed when it was created. %d task(s) name a repository, %d carry a dispatch note.\n",
		rep.Tasks, rep.Memories, rep.RepoTasks, rep.Dispatched)
	if rep.NoTimestamp > 0 {
		fmt.Fprintf(b, "%d lesson(s) carry no creation time and count as always present.\n", rep.NoTimestamp)
	}
	row := func(name string, s memoryReplaySide) {
		fmt.Fprintf(b, "- %s: surfaced something for %d/%d tasks (%s), %d slot(s) in all.\n",
			name, s.Surfaced, rep.Tasks, pct(s.Surfaced, rep.Tasks), s.Slots)
		fmt.Fprintf(b, "  Repository in the key: %d/%d repository tasks got one (%s), it was the top lesson for %d, and %d/%d slots named the repository (%s).\n",
			s.RepoInKey, rep.RepoTasks, pct(s.RepoInKey, rep.RepoTasks), s.RepoTop, s.RepoSlots, s.Slots, pct(s.RepoSlots, s.Slots))
		fmt.Fprintf(b, "  %d/%d slots rested on body words alone (%s), with nothing in the key naming the title or the repository.\n",
			s.BodyOnly, s.Slots, pct(s.BodyOnly, s.Slots))
	}
	row("Title alone, three keys (the old rule)", rep.Legacy)
	row("Title, repository and labels, cut to three (the fair comparison)", rep.CurrentTop3)
	row("Title, repository and labels, up to five (what prime offers)", rep.Current)
	fmt.Fprintf(b, "- %d task(s) would get at least one body (%s), %d bodies in all at %d runes a task on average where one arrived; %d would fall back to recent lessons from their repository because nothing matched.\n",
		rep.Current.WithBody, pct(rep.Current.WithBody, rep.Tasks), rep.Current.Bodies, per(rep.Current.BodyChars, rep.Current.WithBody), rep.Current.RepoOnly)
	fmt.Fprintf(b, "- The two rules agree on %d of the old rule's %d slots in the current top three, so this is a reranking more than a wider net.\n",
		rep.OverlapTop3, rep.Legacy.Slots)
	if rep.Tasks > 0 {
		fmt.Fprintf(b, "A task saw %d lesson(s) on average when it was created; %d saw none at all and %d saw under a hundred, so the overall hit rate says as much about when the lessons arrived as about either rule.\n",
			rep.PresentTotal/rep.Tasks, rep.PresentNone, rep.PresentFew)
	}
	if rep.Recent != nil {
		fmt.Fprintf(b, "\nTasks created once at least half today's lessons existed (from %s), which is the cohort that speaks to retrieval as it stands now:\n",
			rep.RecentSince.Format("2006-01-02"))
		renderMemoryReplay(b, *rep.Recent)
		return
	}
	b.WriteString("These are proxies, not relevance. A key naming the repository is likelier to be about the work than one that shares two body words, but only a worker reading the lesson settles it, which is what the journal records from here on.\n")
}
