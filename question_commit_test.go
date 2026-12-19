package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// Small in-memory prompt fixtures supply their own note/status callbacks.
// Interleaving tests below use the repository's revision-aware fake tasks command.
func fixtureAnswerWriter(env promptEnv) func(Task, string) error {
	return func(expected Task, note string) error {
		b, err := env.show(expected.ID)
		if err != nil || b.Status != StatusNeedsMe || b.Notes != expected.Notes {
			return errQuestionChanged
		}
		if err := env.note(b.ID, note); err != nil {
			return err
		}
		return env.setStatus(b.ID, StatusInProgress)
	}
}

func TestQuestionCommittedWithJournalUnavailable(t *testing.T) {
	t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
	if err := os.Mkdir(journalPath(), 0700); err != nil {
		t.Fatal(err)
	}
	f := newFakeQuestion("idle")
	env := f.env()
	q, ok := parseNeedsMeQuestion(f.task.Notes)
	if !ok {
		t.Fatal("invalid test question")
	}
	msg, err := answerNeedsMeVia(env, f.task.ID, "1", q.Hash, "board")
	if err != nil || !strings.Contains(msg, "answered "+f.task.ID) || !strings.Contains(msg, q.Hash) || !strings.Contains(msg, "journal write not confirmed; worker not prompted") {
		t.Fatalf("unexpected committed result: %q, %v", msg, err)
	}
	if _, err := answerNeedsMeVia(env, f.task.ID, "1", q.Hash, "board"); err == nil {
		t.Fatal("answered the same question twice")
	}
	if len(f.notes) != 1 || len(f.told) != 0 || f.task.Status != StatusInProgress {
		t.Fatal("unexpected answer or notification count")
	}
}

func TestQuestionGuardedCommitConflict(t *testing.T) {
	for _, phase := range []string{"before append", "before resume", "success"} {
		t.Run(phase, func(t *testing.T) {
			f, _, env := sampleRunBoard(exampleChoice)
			db := runDBFor(f)
			f.tasks[0].answerRevision = "9007199254740993"
			env.commitAnswer = func(b Task, note string) error { return commitTasksQuestion(db.run, b, note) }
			const replacement = "QUESTION: New sample?\nTap passkey revision: 0123456789abcdef0123456789abcdef\nOPTIONS:\n1. One\n2. Two\nCLASS: 0"
			db.beforeUpdate = func(field string) {
				if (phase == "before append" && field == "--append-notes") || (phase == "before resume" && field == "--status") {
					db.task.Notes += "\n" + replacement
					db.revision++
				}
			}
			q, ok := parseNeedsMeQuestion(exampleChoice)
			if !ok {
				t.Fatal("invalid fixture")
			}
			t.Setenv("QUARTERMASTER_STATE_DIR", t.TempDir())
			_, err := answerNeedsMeVia(env, "sample", "1", q.Hash, "board")
			if phase == "success" {
				if err != nil || db.task.Status != StatusInProgress {
					t.Fatalf("expected guarded answer: %v", err)
				}
				return
			}
			if err == nil || db.task.Status != StatusNeedsMe || !strings.HasSuffix(db.task.Notes, replacement) {
				t.Fatal("conflict did not preserve replacement wait")
			}
			recs, err := readJournal(time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			for _, rec := range recs {
				if rec.Kind == journalNeedsMe {
					t.Fatal("journaled an unconfirmed answer")
				}
			}
			for _, call := range f.calls {
				if call == "wake" {
					t.Fatal("worker notified after conflict")
				}
			}
			if phase == "before append" && strings.Contains(db.task.Notes, "NEEDS_ME ANSWERED:") {
				t.Fatal("answer note after revision conflict")
			}
		})
	}
}
