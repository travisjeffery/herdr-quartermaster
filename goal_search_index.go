package main

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cached only on the immutable, authorized snapshot. A card points back into
// that snapshot by section and index, never by an inferred ID or action URL.
type goalFindIndex struct {
	once  sync.Once
	docs  []findDoc
	goals []findOption
}

type findOption struct{ Value, Label string }

type findDoc struct {
	id, key, title, titleWords, state, goalText string
	goals, decisions                            []string
	attention                                   bool
	created, updated                            time.Time
	cards                                       []findCard
}

type findCard struct {
	Kind, Label string
	Index       int
	words       string
	active      bool
}

func (c findCard) End() int { return c.Index + 1 }

func findWords(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(redactDeskFullText(rpcViewSafe(s))), " "))
}

func (e *cachedInboxBase) findDocs() ([]findDoc, []findOption) {
	e.find.once.Do(func() {
		e.find.docs, e.find.goals = e.buildFindDocs()
	})
	return e.find.docs, e.find.goals
}

func (e *cachedInboxBase) buildFindDocs() ([]findDoc, []findOption) {
	src := &e.activity
	src.prepare(e.snap)
	parents := map[string]bool{}
	titles := map[string]string{}
	for _, b := range src.beads {
		titles[b.ID] = goalSnippet(b.Title)
		for _, id := range b.parentIDs() {
			parents[id] = true
		}
	}
	var goals []findOption
	for id := range parents {
		label := id
		if title := titles[id]; title != "" && title != id {
			label = title + " · " + id
		}
		titles[id] = label
		goals = append(goals, findOption{"id:" + id, label})
	}
	slices.SortFunc(goals, func(a, b findOption) int {
		if a.Label != b.Label {
			return strings.Compare(a.Label, b.Label)
		}
		return strings.Compare(a.Value, b.Value)
	})

	workers := map[string]*inboxFleetThread{}
	for i := range e.snap.Fleet {
		w := &e.snap.Fleet[i]
		workers[w.Bead] = w
	}
	blockers := src.dependencyBlockers()
	byID := make(map[string]int, len(src.beads))
	docs := make([]findDoc, 0, len(src.beads))
	for _, b := range src.beads {
		if _, seen := byID[b.ID]; seen || b.ID == "" {
			continue
		}
		t := projectGoalTask(b, src.history[b.ID], blockers[b.ID], workers[b.ID])
		byID[b.ID] = len(docs)
		docs = append(docs, findTask(b, t, parents[b.ID], titles))
	}
	return e.addFindCards(docs, byID), goals
}

func findTask(b Bead, t *goalTask, parent bool, labels map[string]string) findDoc {
	d := findDoc{
		id: b.ID, key: "task:" + b.ID, state: b.Status,
		title: t.Title, titleWords: findWords(b.Title), attention: t.Blocker != "",
		created: t.Created, updated: t.Updated,
	}
	// A task with multiple parents is still a single result. It can be
	// selected by any of its explicit Activity groups, not by ID prefixes.
	var names []string
	for _, id := range goalGroupIDs(b, parent) {
		if id == "" {
			d.goals = append(d.goals, "ungrouped")
			names = append(names, "Ungrouped")
		} else {
			d.goals = append(d.goals, "id:"+id)
			names = append(names, labels[id])
		}
	}
	d.goalText = strings.Join(names, ", ")
	for _, m := range t.Marks {
		if m.Kind == "decision" {
			d.decisions = append(d.decisions, m.Label+" · "+m.Context)
		}
	}
	return d
}

// Explicit allowlist of rendered labels. No notes, delivery history, command
// or step bodies, evidence, delegation transcripts, links or action fields.
func (e *cachedInboxBase) addFindCards(docs []findDoc, byID map[string]int) []findDoc {
	add := func(kind string, index int, owner, label string, active bool, at time.Time, fields ...string) {
		c := findCard{Kind: kind, Index: index, Label: label, active: active,
			words: findWords(label + " " + strings.Join(fields, " "))}
		if n, ok := byID[owner]; ok {
			docs[n].cards = append(docs[n].cards, c)
			docs[n].attention = docs[n].attention || active
			return
		}
		where := "Standalone operator item"
		if owner != "" {
			where = "Visible card · linked task unavailable in this snapshot"
		}
		title := label
		for _, v := range fields {
			if x := goalSnippet(v); x != "" {
				title = x
				break
			}
		}
		docs = append(docs, findDoc{
			id: owner, key: kind + ":" + strconv.Itoa(index), title: title, goalText: where,
			goals: []string{"standalone"}, attention: active, updated: at, cards: []findCard{c},
		})
	}
	for i, p := range e.snap.Prompts {
		fields := append([]string{p.Title}, p.Lines...)
		for _, o := range p.Options {
			fields = append(fields, o.Label)
		}
		add("prompt", i, p.Bead, "Approval prompt", true, p.UpdatedAt, fields...)
	}
	questions := func(qs []inboxQuestion, kind, label string, active bool) {
		for i, q := range qs {
			fields := []string{q.Question, q.Title, q.Details}
			for _, o := range q.Options {
				fields = append(fields, o.Label, o.Description)
			}
			if q.Recommendation != nil {
				fields = append(fields, q.Recommendation.Rationale)
			}
			name := label
			if q.Kind == "run" {
				name = "RUN instruction"
			}
			add(kind, i, q.Bead, name, active, q.UpdatedAt, fields...)
		}
	}
	questions(e.snap.Questions, "question", "Question", true)
	questions(e.snap.ParkedQuestions, "parked", "Parked question", false)
	for i, p := range e.snap.Plans {
		add("plan", i, p.Bead, "Checked plan", true, p.UpdatedAt, p.Title, p.Why, p.Status)
	}
	for i, p := range e.snap.Proposals {
		add("proposal", i, "", "Distill proposal", true, time.Time{}, p.Summary, p.Kind, p.Signal)
	}
	for i, p := range e.snap.ReadyToMerge {
		title := p.PRTitle
		if title == "" {
			title = p.Title
		}
		add("ready", i, p.Bead, "Ready to merge", true, time.Time{}, title)
	}
	for i, n := range e.activity.operator {
		fields := []string{n.Text}
		for _, l := range n.Links {
			fields = append(fields, l.Label)
		}
		add("notice", i, n.Task, n.Label, true, n.At, fields...)
	}
	return docs
}
