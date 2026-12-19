package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var errQuestionChanged = errors.New("task revision changed; answer transition not confirmed, worker not prompted")

func questionNoteAppended(before, after, note string) bool {
	prefix, ok := strings.CutSuffix(strings.TrimSpace(after), strings.TrimSpace(note))
	return ok && strings.TrimSpace(prefix) == strings.TrimSpace(before)
}

// recordQuestion is shared by the browser, Board, CLI and queued writers.
// Never fall back to separate unconditional note/status calls on contention or
// unsupported storage. An error means the guarded commit wasn't confirmed.
// After confirmation, journal exactly the accepted decision, not a projection
// of a later read. A warning then suppresses follow-up without inviting replay.
func (env promptEnv) recordQuestion(expected Task, note string, audit journalRecord) (warning string, err error) {
	if env.commitAnswer == nil || expected.Status != StatusNeedsMe {
		return "", errors.New("revision-guarded question recording unavailable")
	}
	if err := env.commitAnswer(expected, note); err != nil {
		return "", fmt.Errorf("recording the answer on %s: %w", expected.ID, err)
	}
	audit.Kind, audit.Task = journalNeedsMe, expected.ID
	if err := appendJournal(audit); err != nil {
		return "answer saved on the task, but journal write not confirmed; worker not prompted", nil
	}
	live, err := env.show(expected.ID)
	if err != nil {
		return "answer journaled, but task could not be reread; worker not prompted", nil
	}
	if live.ID != expected.ID || live.Status != StatusInProgress || !questionNoteAppended(expected.Notes, live.Notes, note) {
		return "answer journaled, but task changed after commit; worker not prompted", nil
	}
	return "", nil
}

func (b Tasks) commitNeedsMeAnswer(expected Task, note string) error {
	ctx := context.Background()
	if rt, pg, err := openRuntimePG(ctx); err != nil {
		return err
	} else if pg {
		return rt.tasks.CommitQuestionAnswer(ctx, expected.ID, expected.UpdatedAt, expected.Notes, b.effectiveActor(), note)
	}
	return commitTasksQuestion(boardRunTasks(b.run), expected, note)
}

// The tasks command's guarded append and guarded transition are separate operations. If
// interrupted after append, leave the note in place; never retry against a
// newly issued card or send a notification based on the obsolete wait.
func commitTasksQuestion(bd boardRunTasks, expected Task, note string) error {
	rev := expected.answerRevision
	if n, err := strconv.ParseInt(rev, 10, 64); err != nil || n < 0 || strconv.FormatInt(n, 10) != rev {
		return errors.New("no valid task revision; guarded question recording unavailable")
	}
	if err := bd.update(boardRunSnapshot{expected, rev}, "--append-notes", note); err != nil {
		return err
	}
	live, err := bd.snapshot(expected.ID)
	if err != nil {
		return err
	}
	if live.Status != StatusNeedsMe || !questionNoteAppended(expected.Notes, live.Notes, note) {
		return errQuestionChanged
	}
	return bd.update(live, "--status", StatusInProgress)
}
