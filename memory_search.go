package main

import (
	"math"
	"slices"
	"strings"
	"unicode"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

// Memories are lessons about many unrelated systems, so prime doesn't inline
// a fixed slice of them: that spends context on lessons that rarely match the
// work at hand, and prime is re-injected after every compaction. Agents
// search for what they need, and a worker's prime offers the few lessons that
// look like they apply to its own task (memory_retrieval.go).

const (
	// defaultMemorySearchLimit is how many matches `memory search` prints.
	defaultMemorySearchLimit = 5
	// primeTaskMemoryLimit is how many keys the title-only rule named. Only
	// the replay still reads it, to measure that rule as it was.
	primeTaskMemoryLimit = 3
	// keyMatchWeight favours a term that appears in a memory's key, which
	// names its topic, over one that only appears in the body.
	keyMatchWeight = 2.0
)

// memorySearchStopwords are words common enough in task titles and
// descriptions that matching them says nothing about relevance.
var memorySearchStopwords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true, "that": true,
	"this": true, "into": true, "when": true, "then": true, "than": true, "are": true,
	"was": true, "were": true, "not": true, "but": true, "all": true, "any": true,
	"its": true, "our": true, "you": true, "your": true, "can": true, "should": true,
	"must": true, "will": true, "has": true, "have": true, "use": true, "using": true,
	"add": true, "fix": true, "make": true, "run": true, "new": true, "one": true,
	"via": true, "per": true, "out": true, "off": true, "only": true, "also": true,
	"task": true, "personal": true,
}

// memoryWords splits text into lowercase runs of letters and digits.
func memoryWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// memoryWordSet is the set of words in text, for whole-word matching: a
// substring match would let "arc" match "research".
func memoryWordSet(text string) map[string]bool {
	set := map[string]bool{}
	for _, w := range memoryWords(text) {
		set[w] = true
	}
	return set
}

// memoryTerms splits text into lowercase search terms: runs of letters and
// digits at least three characters long, minus stopwords, deduplicated.
func memoryTerms(text string) []string {
	fields := memoryWords(text)
	var out []string
	for _, f := range fields {
		if len(f) < 3 || memorySearchStopwords[f] || slices.Contains(out, f) {
			continue
		}
		out = append(out, f)
	}
	return out
}

type memoryHit struct {
	mem   store.Memory
	score float64
	// matched counts the distinct query terms the memory contains.
	matched int
}

// searchMemories ranks mems against query and returns at most limit matches,
// best first: by how many distinct query terms a memory contains, then by
// weight. Each matched term adds its inverse document frequency, so rare
// terms count for more than ones most memories contain; a term in the key
// counts keyMatchWeight times. Ties go to the key's alphabetical order so
// results are stable.
func searchMemories(mems []store.Memory, query string, limit int) []memoryHit {
	terms := memoryTerms(query)
	if len(terms) == 0 || len(mems) == 0 || limit <= 0 {
		return nil
	}
	keys := make([]map[string]bool, len(mems))
	bodies := make([]map[string]bool, len(mems))
	for i, m := range mems {
		keys[i] = memoryWordSet(m.Key)
		bodies[i] = memoryWordSet(m.Value)
	}
	scores := make([]float64, len(mems))
	matched := make([]int, len(mems))
	n := float64(len(mems))
	for _, t := range terms {
		df := 0
		for i := range mems {
			if keys[i][t] || bodies[i][t] {
				df++
			}
		}
		if df == 0 {
			continue
		}
		idf := math.Log(1 + n/float64(df))
		for i := range mems {
			switch {
			case keys[i][t]:
				scores[i] += keyMatchWeight * idf
				matched[i]++
			case bodies[i][t]:
				scores[i] += idf
				matched[i]++
			}
		}
	}
	var hits []memoryHit
	for i, s := range scores {
		if s > 0 {
			hits = append(hits, memoryHit{mem: mems[i], score: s, matched: matched[i]})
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
	if len(hits) > limit {
		hits = hits[:limit]
	}
	return hits
}
