package importer

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travisjeffery/herdr-quartermaster/internal/store"
)

func buildBaselineDomainSnapshots(p *importPlan, storeLineage string) (map[string]domainSnapshot, error) {
	snaps := make(map[string]domainSnapshot, len(divergenceDomainSpecs))
	for _, spec := range divergenceDomainSpecs {
		if spec.Ordered {
			snaps[spec.Name] = domainSnapshot{Ordered: map[string][]orderedRow{}}
		} else {
			snaps[spec.Name] = domainSnapshot{Keyed: map[string]string{}}
		}
	}

	putKeyed := func(domain, key string, row any) error {
		h, err := hashRow(row)
		if err != nil {
			return fmt.Errorf("hash baseline %s/%s: %w", domain, key, err)
		}
		snaps[domain].Keyed[key] = h
		return nil
	}
	appendOrdered := func(domain, group string, row any) error {
		h, err := hashRow(row)
		if err != nil {
			return fmt.Errorf("hash baseline %s/%s: %w", domain, group, err)
		}
		snaps[domain].Ordered[group] = append(snaps[domain].Ordered[group], orderedRow{Hash: h})
		return nil
	}

	// Tasks, notes, labels, dependencies
	for _, pt := range p.Tasks {
		t := pt.Task
		var closedAt *time.Time
		if t.Status == store.StatusClosed && !t.ClosedAt.IsZero() {
			u := normTime(t.ClosedAt)
			closedAt = &u
		}
		if err := putKeyed("tasks", t.ID, divTaskRow{
			ID: t.ID, Title: t.Title, Description: t.Description, Design: t.Design,
			AcceptanceCriteria: t.AcceptanceCriteria, Status: t.Status, Priority: t.Priority,
			IssueType: t.Type, BeadKind: t.TaskKind, Assignee: t.Assignee, ParentID: pt.ParentID,
			Incarnation: t.Incarnation, WaitGen: t.WaitGen, CriteriaRev: t.CriteriaRev,
			CriteriaDigest: t.CriteriaDigest, DeliverableDigest: t.DeliverableDigest,
			EvidenceBundleDigest: t.EvidenceBundleDigest, VerifierContextDigest: t.VerifierContextDigest,
			DeferUntil: normTimePtr(t.DeferUntil), Pinned: t.Pinned, Ephemeral: t.Ephemeral,
			IsTemplate: t.IsTemplate, CloseAdmissions: t.CloseAdmissions, ExemptAdmissions: t.ExemptAdmissions,
			LastCloseEvalState: t.LastCloseEvalState, CloseReason: t.CloseReason, ClosedAt: closedAt,
			CreatedAt: normTime(t.CreatedAt), UpdatedAt: normTime(t.UpdatedAt),
		}); err != nil {
			return nil, err
		}
		for _, n := range pt.Notes {
			key := fmt.Sprintf("%s#%d", t.ID, n.Seq)
			if err := putKeyed("task_notes", key, divTaskNoteRow{
				TaskID: t.ID, Seq: n.Seq, Actor: n.Actor, Body: n.Body,
				CreatedAt: normTime(ledgerTime(n.CreatedAt)),
			}); err != nil {
				return nil, err
			}
		}
		for _, lbl := range pt.Labels {
			if err := putKeyed("task_labels", t.ID+"/"+lbl, divTaskLabelRow{
				TaskID: t.ID, Label: lbl, CreatedAt: normTime(t.CreatedAt),
			}); err != nil {
				return nil, err
			}
		}
		for _, d := range pt.LocalDeps {
			key := fmt.Sprintf("%s|%s|local:%s", t.ID, d.Type, d.DependsOn)
			if err := putKeyed("task_dependencies", key, divTaskDepRow{
				TaskID: t.ID, DependsOnTaskID: d.DependsOn, DepType: d.Type,
				CreatedAt: normTime(t.CreatedAt),
			}); err != nil {
				return nil, err
			}
		}
		for _, d := range pt.ExternalDeps {
			key := fmt.Sprintf("%s|%s|ext:%s", t.ID, d.Type, d.DependsOn)
			if err := putKeyed("task_dependencies", key, divTaskDepRow{
				TaskID: t.ID, DependsOnExternal: d.DependsOn, DepType: d.Type,
				CreatedAt: normTime(t.CreatedAt),
			}); err != nil {
				return nil, err
			}
		}
	}

	// Memories
	for _, m := range p.Memories {
		if err := putKeyed("memories", m.Key, divMemoryRow{
			Key: m.Key, Value: m.Value, UpdatedBy: m.UpdatedBy,
			CreatedAt: normTime(m.CreatedAt), UpdatedAt: normTime(m.UpdatedAt),
		}); err != nil {
			return nil, err
		}
	}

	// Events & event_log_meta
	if len(p.Events) > 0 || p.SourceEventMeta != nil {
		eventLineage := p.EventLineage
		if (p.SourceEventMeta == nil || strings.TrimSpace(p.SourceEventMeta.Lineage) == "") && strings.TrimSpace(storeLineage) != "" {
			eventLineage = strings.TrimSpace(storeLineage)
		}
		var notifyCount int64
		if p.SourceEventMeta != nil && p.SourceEventMeta.NotifyCount > 0 {
			nc, err := checkedU64(p.SourceEventMeta.NotifyCount, "notify_count")
			if err != nil {
				return nil, err
			}
			notifyCount = nc
		}
		var countedNotify int64
		for _, ev := range p.Events {
			rawPayload, err := store.MarshalNoEscape(ev)
			if err != nil {
				return nil, fmt.Errorf("marshal baseline event %d: %w", ev.Seq, err)
			}
			payloadDoc, err := canonJSONRaw(rawPayload)
			if err != nil {
				return nil, err
			}
			audiences := nonNilStrs(ev.Audience)
			taskID := ""
			if ev.Subject.Bead != "" && p.TaskSet[ev.Subject.Bead] {
				taskID = ev.Subject.Bead
			}
			if err := putKeyed("events", strconv.FormatInt(ev.Seq, 10), divEventRow{
				Seq: ev.Seq, EventID: ev.ID, Lineage: eventLineage, EpochValid: true,
				Kind: ev.Kind, Audience: strings.Join(audiences, ","), Audiences: audiences,
				TaskID: taskID, RunID: ev.Subject.Run, Actor: "", Payload: payloadDoc,
				CreatedAt: normTime(ev.At),
			}); err != nil {
				return nil, err
			}
			if store.IsDeviceNotifyEvent(ev) {
				countedNotify++
			}
		}
		if notifyCount < countedNotify {
			notifyCount = countedNotify
		}
		var notifySyncedSeq int64
		if p.SourceEventMeta != nil && p.SourceEventMeta.NotifySyncedSeq > 0 {
			notifySyncedSeq = p.SourceEventMeta.NotifySyncedSeq
		}
		if err := putKeyed("event_log_meta", "1", divEventMetaRow{
			Lineage: eventLineage, EpochValid: true, FloorSeq: p.EventFloorSeq,
			NotifyCount: notifyCount, NotifySyncedSeq: notifySyncedSeq,
		}); err != nil {
			return nil, err
		}
	}

	// Delegations & events
	for _, d := range p.Delegations {
		folded := store.FoldDelegation(d.Spec, d.Events)
		var resDoc any
		if folded.Result != nil {
			var err error
			if resDoc, err = canonJSONStruct(folded.Result); err != nil {
				return nil, err
			}
		}
		taskID := ""
		if d.Spec.Bead != "" && p.TaskSet[d.Spec.Bead] {
			taskID = d.Spec.Bead
		}
		state := folded.State
		if !store.IsValidRunState(state) {
			state = store.RunStateQueued
		}
		updatedAt := ledgerTime(folded.UpdatedAt)
		if folded.UpdatedAt.IsZero() {
			updatedAt = d.Spec.CreatedAt
		}
		if err := putKeyed("delegations", d.Spec.ID, divDelegationRow{
			ID: d.Spec.ID, ClientKey: d.Spec.Key, Goal: d.Spec.Goal, TaskID: taskID,
			CreatedBy: d.Spec.CreatedBy, State: state, Terminal: folded.Terminal,
			Canceled: folded.Canceled, Notified: folded.Notified, Summary: folded.Summary,
			Beads: nonNilStrs(folded.Beads), ErrorText: folded.Error, Result: resDoc,
			Deadline: normTimePtr(d.Spec.Deadline), CreatedAt: normTime(d.Spec.CreatedAt),
			UpdatedAt: normTime(updatedAt), FinishedAt: normTimePtr(folded.FinishedAt),
		}); err != nil {
			return nil, err
		}
		for _, ev := range d.Events {
			var evRes any
			if ev.Result != nil {
				var err error
				if evRes, err = canonJSONStruct(ev.Result); err != nil {
					return nil, err
				}
			}
			if err := appendOrdered("delegation_events", d.Spec.ID, divDelegationEventRow{
				DelegationID: d.Spec.ID, At: normTime(ledgerTime(ev.At)), State: ev.State,
				Canceled: ev.Canceled, Notified: ev.Notified, Amended: ev.Amended,
				Summary: ev.Summary, Beads: nonNilStrs(ev.Beads), ErrorText: ev.Error,
				ByActor: ev.By, Result: evRes,
			}); err != nil {
				return nil, err
			}
		}
	}

	// Jobs, events, answer claims, task holds
	for _, j := range p.Jobs {
		view := store.ReconstructJob(j.Spec, j.Events)
		reqDoc, err := canonJSONStruct(j.Spec.Request)
		if err != nil {
			return nil, err
		}
		var resDoc any
		if view.QMStatus != nil {
			if resDoc, err = canonJSONStruct(view.QMStatus); err != nil {
				return nil, err
			}
		}
		taskID := ""
		if view.Bead != "" && p.TaskSet[view.Bead] {
			taskID = view.Bead
		} else if j.Spec.Request.Target != "" && p.TaskSet[j.Spec.Request.Target] {
			taskID = j.Spec.Request.Target
		}
		state := view.State
		if !store.IsValidRunState(state) {
			state = store.RunStateQueued
		}
		if err := putKeyed("jobs", j.Spec.ID, divJobRow{
			ID: j.Spec.ID, ClientKey: j.Spec.Key, Verb: j.Spec.Request.Verb,
			Target: j.Spec.Request.Target, TaskID: taskID, Request: reqDoc,
			State: state, Terminal: view.Terminal, Canceled: view.Canceled,
			Attempts: max(view.Attempts, 0), Result: resDoc,
			CreatedAt: normTime(j.Spec.CreatedAt), UpdatedAt: normTime(ledgerTime(view.UpdatedAt)),
			FinishedAt: normTimePtr(view.FinishedAt),
		}); err != nil {
			return nil, err
		}
		for _, ev := range j.Events {
			evDoc, err := canonJSONStruct(ev)
			if err != nil {
				return nil, err
			}
			if err := appendOrdered("job_events", j.Spec.ID, divJobEventRow{
				JobID: j.Spec.ID, Kind: ev.Kind, Payload: evDoc, CreatedAt: normTime(ledgerTime(ev.At)),
			}); err != nil {
				return nil, err
			}
		}
	}
	for _, c := range p.JobClaims {
		digest := store.SHA256Hex([]byte(c.Kind + "|" + c.Bead + "|" + c.Hash))
		if err := putKeyed("job_answer_claims", digest, divJobClaimRow{
			ClaimDigest: digest, Kind: c.Kind, Hash: c.Hash, JobID: c.JobID,
			TaskID: c.Bead, ClaimedAt: normTime(c.At),
		}); err != nil {
			return nil, err
		}
	}
	for _, h := range p.TaskHolds {
		if err := putKeyed("task_holds", h.Bead, divTaskHoldRow{
			TaskID: h.Bead, JobID: h.JobID, Reason: h.Why, ByActor: h.By, CreatedAt: normTime(h.At),
		}); err != nil {
			return nil, err
		}
	}

	// Operational idempotency keys
	for _, rec := range p.IdempotencyKeys {
		v := rec.V
		if v == 0 {
			v = store.ProtocolVersion
		}
		resDoc, err := canonJSONRaw(rec.Result)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("idempotency_keys", rec.Family+"/"+rec.Key, divIdemKeyRow{
			Family: rec.Family, ClientKey: rec.Key, Version: v, RequestDigest: rec.RequestDigest,
			ObjectID: rec.ID, State: rec.State, Result: resDoc,
			CreatedAt: normTime(rec.CreatedAt), DoneAt: normTimePtr(rec.DoneAt),
		}); err != nil {
			return nil, err
		}
	}

	// Outbox messages, cursors, ledger entries
	for _, msg := range p.OutboxMessages {
		grp := msg.Host + "/" + msg.Agent + "/" + msg.Kind
		if err := appendOrdered("outbox_messages", grp, divOutboxMsgRow{
			Host: msg.Host, AgentName: msg.Agent, Kind: msg.Kind, Body: msg.Body, Delivered: false,
		}); err != nil {
			return nil, err
		}
	}
	if p.OutboxLedger != nil {
		for _, ch := range slices.Sorted(maps.Keys(p.OutboxLedger.Channels)) {
			st := p.OutboxLedger.Channels[ch]
			if err := putKeyed("outbox_channel_cursors", ch, divOutboxCursorRow{
				Channel: ch, Cursor: st.Cursor, UpdatedAt: normTime(ledgerTime(st.UpdatedAt)),
			}); err != nil {
				return nil, err
			}
			for _, itemID := range slices.Sorted(maps.Keys(st.Entries)) {
				e := st.Entries[itemID]
				if err := putKeyed("outbox_ledger_entries", ch+"/"+itemID, divOutboxLedgerRow{
					Channel: ch, ItemID: itemID, LastReportedStatus: e.LastReportedStatus,
					FirstReportedAt: normTime(ledgerTime(e.FirstReportedAt)),
					LastReportedAt:  normTime(ledgerTime(e.LastReportedAt)),
					DayCount:        max(1, e.DayCount), ContentHash: e.ContentHash,
				}); err != nil {
					return nil, err
				}
			}
		}
	}

	// Review loops & rounds
	for _, rl := range p.ReviewLoops {
		st := rl.State
		maxRounds := st.MaxRounds
		if maxRounds < 0 {
			maxRounds = store.DefaultReviewMaxRounds
		}
		if err := putKeyed("review_loops", st.Bead, divReviewLoopRow{
			TaskID: st.Bead, ReviewerTaskID: st.ReviewerBead, ReviewerRole: st.ReviewerRole,
			ReviewerSpawned: st.ReviewerSpawned, SpawnedReviewers: nonNilStrs(st.SpawnedReviewers),
			PendingResolveTasks: nonNilStrs(st.PendingResolveBeads), MaxRounds: maxRounds,
			State: st.State, CurrentRound: st.CurrentRound, LastHeadSHA: st.LastHeadSHA,
			PassedHeadSHA: st.PassedHeadSHA, NotifiedHeadSHA: st.NotifiedHeadSHA,
			SkippedHeadSHA: st.SkippedHeadSHA, SkippedGate: st.SkippedGate,
			EscalatedAt: normTimePtr(timePtrIfNonZero(st.EscalatedAt)), EscalatedWhy: st.EscalatedWhy,
			UpdatedAt: normTime(ledgerTime(st.UpdatedAt)),
		}); err != nil {
			return nil, err
		}
		for _, rd := range st.Rounds {
			findings := rd.Findings
			if findings == nil {
				findings = []store.ReviewFinding{}
			}
			fDoc, err := canonJSONStruct(findings)
			if err != nil {
				return nil, err
			}
			key := fmt.Sprintf("%s#%d", st.Bead, rd.Round)
			if err := putKeyed("review_rounds", key, divReviewRoundRow{
				TaskID: st.Bead, Round: rd.Round, HeadSHA: rd.HeadSHA, PRURL: rd.PRURL,
				ReviewerTaskID: rd.Reviewer, ReviewerRole: rd.ReviewerRole,
				MatchedSecurityPaths: nonNilStrs(rd.MatchedSecurityPaths),
				RequestedAt:          normTime(ledgerTime(rd.RequestedAt)), RequestedBy: rd.RequestedBy,
				Verdict: rd.Verdict, Summary: rd.Summary, Findings: fDoc,
				LaterItems: nonNilStrs(rd.Later), VerdictAt: normTimePtr(timePtrIfNonZero(rd.VerdictAt)),
				VerdictBy: rd.VerdictBy, RoutedAt: normTimePtr(timePtrIfNonZero(rd.RoutedAt)),
				RouteResult: rd.RouteResult,
			}); err != nil {
				return nil, err
			}
		}
	}

	// Verify marks & repos
	type verifyInputs struct {
		Refs      []string         `json:"refs,omitempty"`
		Present   []string         `json:"present,omitempty"`
		Gone      []string         `json:"gone,omitempty"`
		FailedRun *store.ActionRun `json:"failed_run,omitempty"`
	}
	for _, id := range slices.Sorted(maps.Keys(p.VerifyMarks)) {
		m := p.VerifyMarks[id]
		inDoc, err := canonJSONStruct(verifyInputs{Refs: m.Refs, Present: m.Present, Gone: m.Gone, FailedRun: m.FailedRun})
		if err != nil {
			return nil, err
		}
		evMap := m.Evidence
		if evMap == nil {
			evMap = map[string]store.VerifyEvidence{}
		}
		evDoc, err := canonJSONStruct(evMap)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("verify_marks", id, divVerifyMarkRow{
			TaskID: id, TaskUpdatedAt: normTime(ledgerTime(m.Updated)), LinearUpdated: m.Linear,
			PRsFingerprint: m.PRs, MainHeadSHA: m.Main, DescriptionSnap: m.Desc,
			Inputs: inDoc, Evidence: evDoc, Line: m.Line, Acted: m.Acted,
			Rejected: nonNilStrs(m.Rejected), RejectedCount: m.RejectedN,
			FullAt: normTime(ledgerTime(m.FullAt)), CheckedAt: normTime(ledgerTime(m.At)),
		}); err != nil {
			return nil, err
		}
	}
	for _, slug := range slices.Sorted(maps.Keys(p.VerifyRepos)) {
		r := p.VerifyRepos[slug]
		if err := putKeyed("verify_repos", slug, divVerifyRepoRow{
			RepoSlug: slug, HeadSHA: r.Head, SearchedAt: normTime(ledgerTime(r.Searched)),
		}); err != nil {
			return nil, err
		}
	}

	// Distill proposals & scan state
	if p.HasDistill {
		for _, prop := range p.Distill.Proposals {
			actDoc, err := canonJSONStruct(prop.Action)
			if err != nil {
				return nil, err
			}
			if err := putKeyed("distill_proposals", prop.ID, divDistillProposalRow{
				ID: prop.ID, Kind: prop.Kind, Status: prop.Status, Class: prop.Class,
				Signal: prop.Signal, NormalizedKey: prop.NormalizedKey, Summary: prop.Summary,
				Occurrences: prop.Occurrences, FirstSeen: normTime(ledgerTime(prop.FirstSeen)),
				LastSeen: normTime(ledgerTime(prop.LastSeen)), SourceTasks: nonNilStrs(prop.SourceBeads),
				Evidence: nonNilStrs(prop.Evidence), SeenFingerprints: nonNilStrs(prop.SeenFingerprints),
				Action: actDoc, ApprovedAt: normTimePtr(timePtrIfNonZero(prop.ApprovedAt)),
				ApprovedBy: prop.ApprovedBy, ApprovedVia: prop.ApprovedVia,
				AppliedAt: normTimePtr(timePtrIfNonZero(prop.AppliedAt)), AppliedResult: prop.AppliedResult,
				DismissedAt: normTimePtr(timePtrIfNonZero(prop.DismissedAt)), DismissedBy: prop.DismissedBy,
				DismissedVia: prop.DismissedVia, DismissReason: prop.DismissReason,
			}); err != nil {
				return nil, err
			}
		}
		if err := putKeyed("distill_scan_state", "1", divDistillScanRow{
			LastScanAt: normTimePtr(timePtrIfNonZero(p.Distill.LastScanAt)),
		}); err != nil {
			return nil, err
		}
	}

	// Friction reports
	for _, f := range p.Friction {
		if err := appendOrdered("friction_reports", "", divFrictionRow{
			At: normTime(f.At), Category: f.Category, Summary: f.Summary, Detail: f.Detail,
			Tool: f.Tool, TaskID: f.Bead, Role: f.Role, Source: f.Source, Fingerprint: f.Fingerprint,
		}); err != nil {
			return nil, err
		}
	}

	// Ticker heartbeat (noise), ticker state, ticker snapshots
	if p.Ticker.HasState || p.Ticker.Heartbeat != nil {
		for _, id := range slices.Sorted(maps.Keys(p.Ticker.Snapshots)) {
			doc, err := canonJSONStruct(p.Ticker.Snapshots[id])
			if err != nil {
				return nil, err
			}
			if err := putKeyed("ticker_snapshots", id, doc); err != nil {
				return nil, err
			}
		}
		if p.Ticker.HasState {
			doc, err := canonJSONStruct(p.Ticker.Meta)
			if err != nil {
				return nil, err
			}
			if err := putKeyed("ticker_state", "1", doc); err != nil {
				return nil, err
			}
		}
		if p.Ticker.Heartbeat != nil {
			var ivDoc any
			if p.Ticker.Heartbeat.Intervals != nil {
				var err error
				if ivDoc, err = canonJSONStruct(p.Ticker.Heartbeat.Intervals); err != nil {
					return nil, err
				}
			}
			lt := normTime(p.Ticker.Heartbeat.LastTick)
			if err := putKeyed("ticker_heartbeat", "1", divTickerHeartbeatRow{
				LastTick: &lt, Intervals: ivDoc,
			}); err != nil {
				return nil, err
			}
		}
	}

	// Inbox & Desk
	for _, it := range p.Inbox {
		var clearsDoc any
		if it.Item.Clears != nil {
			var err error
			if clearsDoc, err = canonJSONStruct(it.Item.Clears); err != nil {
				return nil, err
			}
		}
		if err := putKeyed("inbox_items", it.Item.ID, divInboxRow{
			ID: it.Item.ID, TaskID: it.Item.Bead, Kind: it.Item.Kind, Summary: it.Item.Summary,
			Clears: clearsDoc, CreatedAt: normTime(it.Item.At), Archived: it.Archived,
		}); err != nil {
			return nil, err
		}
	}
	for _, de := range p.DeskEvents {
		payloadDoc, err := canonJSONStruct(de.Item.DeskEvent)
		if err != nil {
			return nil, err
		}
		taskID := ""
		if de.Item.Bead != "" && p.TaskSet[de.Item.Bead] {
			taskID = de.Item.Bead
		}
		if err := putKeyed("desk_events", de.Item.ID, divDeskEventRow{
			ID: de.Item.ID, Kind: de.Item.Kind, TaskID: taskID, DelegationID: de.Item.DelegationID,
			Payload: payloadDoc, CreatedAt: normTime(de.Item.At), Archived: de.Archived,
		}); err != nil {
			return nil, err
		}
	}
	if p.DeskEscalations != nil {
		seenDoc, err := canonJSONStruct(p.DeskEscalations.Seen)
		if err != nil {
			return nil, err
		}
		routedDoc, err := canonJSONStruct(p.DeskEscalations.Routed)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("desk_escalations", "1", divDeskEscalationsRow{
			Version: p.DeskEscalations.Version, Seen: seenDoc, Routed: routedDoc,
		}); err != nil {
			return nil, err
		}
	}
	if p.DeskCursor != nil {
		if err := putKeyed("desk_cursors", "1", divDeskCursorRow{
			Version: p.DeskCursor.Version, LastUnixNano: p.DeskCursor.Last,
		}); err != nil {
			return nil, err
		}
	}

	// Autonomy config, leases, breakers
	if p.Autonomy.HasRow {
		if err := putKeyed("autonomy_config", "1", divAutonomyConfigRow{
			Saved: p.Autonomy.Saved, Level: p.Autonomy.Level, Stopped: p.Autonomy.Stopped,
		}); err != nil {
			return nil, err
		}
		for _, scope := range slices.Sorted(maps.Keys(p.Autonomy.Leases)) {
			l := p.Autonomy.Leases[scope]
			if err := putKeyed("autonomy_leases", scope, divAutonomyLeaseRow{
				Scope: scope, Level: l.Level, UntilAt: normTime(ledgerTime(l.Until)), PrevLevel: l.Prev,
			}); err != nil {
				return nil, err
			}
		}
		for _, scope := range slices.Sorted(maps.Keys(p.Autonomy.Breakers)) {
			b := p.Autonomy.Breakers[scope]
			if err := putKeyed("autonomy_breakers", scope, divAutonomyBreakerRow{
				Scope: scope, At: normTime(ledgerTime(b.At)), Reason: b.Reason,
			}); err != nil {
				return nil, err
			}
		}
	}

	// Journal, cards, milestones
	for _, j := range p.Journal {
		if err := appendOrdered("journal_entries", "", divJournalRow{
			At: normTime(j.At), Kind: j.Kind, TaskID: j.Bead, Class: j.Class, Action: j.Action,
			Amount: j.Amount, Pass: j.Pass, Text: j.Text, VerifierContext: j.VerifierContext,
		}); err != nil {
			return nil, err
		}
	}
	for _, c := range p.QuestionCards {
		doc, err := canonJSONStruct(c)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("question_cards", c.Bead, divQuestionCardRow{
			TaskID: c.Bead, Version: c.Version, Hash: c.Hash, Question: c.Question,
			Details: c.Details, Critical: c.Critical, Class: c.Class, ClassReason: c.ClassReason,
			Card: doc, CreatedAt: normTime(ledgerTime(c.CreatedAt)),
		}); err != nil {
			return nil, err
		}
	}
	for _, m := range p.Milestones {
		var evDoc any
		if m.Evidence != nil {
			var err error
			if evDoc, err = canonJSONStruct(m.Evidence); err != nil {
				return nil, err
			}
		}
		if err := appendOrdered("task_milestones", m.Bead, divMilestoneRow{
			TaskID: m.Bead, Version: m.Version, Phase: m.Phase, Status: m.Status,
			Summary: m.Summary, Evidence: evDoc, At: normTime(m.At),
		}); err != nil {
			return nil, err
		}
	}

	// Worker messages & events, signals, leases & events
	for _, wm := range p.Messages {
		m := wm.Message
		doc, err := canonJSONStruct(m)
		if err != nil {
			return nil, err
		}
		toTaskID := ""
		if m.To.Bead != "" && p.TaskSet[m.To.Bead] {
			toTaskID = m.To.Bead
		}
		if err := putKeyed("worker_messages", m.ID, divWorkerMsgRow{
			ID: m.ID, ClientKey: m.Key, ToTaskID: toTaskID, Urgency: m.Urgency, State: m.State,
			Message: doc, CreatedAt: normTime(ledgerTime(m.CreatedAt)),
			UpdatedAt: normTime(ledgerTime(m.UpdatedAt)), DeliveredAt: normTimePtr(m.DeliveredAt),
		}); err != nil {
			return nil, err
		}
		for _, ev := range wm.Events {
			if err := appendOrdered("worker_message_events", m.ID, divWorkerMsgEventRow{
				MessageID: m.ID, At: normTime(ledgerTime(ev.At)), State: ev.State,
				Transport: ev.Transport, Reason: ev.Reason, ByActor: ev.By,
			}); err != nil {
				return nil, err
			}
		}
	}
	for _, sig := range p.Signals {
		var byDoc any
		if sig.By != nil {
			var err error
			if byDoc, err = canonJSONStruct(sig.By); err != nil {
				return nil, err
			}
		}
		evList := sig.Evidence
		if evList == nil {
			evList = []store.SignalEvidence{}
		}
		evDoc, err := canonJSONStruct(evList)
		if err != nil {
			return nil, err
		}
		key := fmt.Sprintf("%s/%s#%d", sig.Bead, sig.Name, sig.Seq)
		if err := putKeyed("signals", key, divSignalRow{
			SignalID: sig.ID, TaskID: sig.Bead, Name: sig.Name, Seq: sig.Seq, Value: sig.Value,
			Source: sig.Source, By: byDoc, Evidence: evDoc, Note: sig.Note,
			ExpiresAt: normTimePtr(sig.ExpiresAt), CreatedAt: normTime(sig.At),
		}); err != nil {
			return nil, err
		}
	}
	for _, l := range p.Leases {
		row := divLeaseRow{Resource: l.Resource, Fencing: l.Fencing}
		if l.Lease != nil {
			row.LeaseID = l.Lease.ID
			if l.Lease.Holder.Bead != "" && p.TaskSet[l.Lease.Holder.Bead] {
				row.HolderTaskID = l.Lease.Holder.Bead
			}
			row.State = l.Lease.State
			row.ExpiresAt = normTimePtr(timePtrIfNonZero(l.Lease.ExpiresAt))
			doc, err := canonJSONStruct(l.Lease)
			if err != nil {
				return nil, err
			}
			row.Lease = doc
		}
		if err := putKeyed("resource_leases", l.Resource, row); err != nil {
			return nil, err
		}
		for _, ev := range l.Events {
			evDoc, err := canonJSONStruct(ev)
			if err != nil {
				return nil, err
			}
			if err := appendOrdered("resource_lease_events", l.Resource, divLeaseEventRow{
				Resource: l.Resource, At: normTime(ledgerTime(ev.At)), Event: ev.Event,
				LeaseID: ev.Lease, HolderTaskID: ev.Holder, Fencing: ev.Fencing, Payload: evDoc,
			}); err != nil {
				return nil, err
			}
		}
	}

	// Watches, timers, schedules, snoozes, source_health
	for _, w := range p.Watches {
		doc, err := canonJSONStruct(w)
		if err != nil {
			return nil, err
		}
		taskID := ""
		if w.Bead != "" && p.TaskSet[w.Bead] {
			taskID = w.Bead
		}
		if err := putKeyed("watches", w.ID, divWatchRow{
			ID: w.ID, TaskID: taskID, Kind: w.Kind, Status: w.Status, Config: doc,
			NextCheckAt: normTime(ledgerTime(w.NextCheck)), CreatedAt: normTime(ledgerTime(w.CreatedAt)),
		}); err != nil {
			return nil, err
		}
	}
	for _, tm := range p.Timers {
		if err := putKeyed("timers", tm.ID, divTimerRow{
			ID: tm.ID, TaskID: tm.Bead, DueAt: normTime(ledgerTime(tm.DueAt)), Status: tm.Status,
			Reason: tm.Reason, CreatedBy: tm.CreatedBy, CreatedAt: normTime(ledgerTime(tm.CreatedAt)),
			FiredAt: normTimePtr(tm.FiredAt), CanceledAt: normTimePtr(tm.CanceledAt),
		}); err != nil {
			return nil, err
		}
	}
	if p.Schedules != nil {
		for _, name := range slices.Sorted(maps.Keys(p.Schedules.Schedules)) {
			ent := p.Schedules.Schedules[name]
			doc, err := canonJSONStruct(ent)
			if err != nil {
				return nil, err
			}
			taskID := ""
			if ent.LastBeadID != "" && p.TaskSet[ent.LastBeadID] {
				taskID = ent.LastBeadID
			}
			if err := putKeyed("schedule_runs", name, divScheduleRow{
				Name: name, LastEvalAt: normTimePtr(timePtrIfNonZero(ent.LastFiredAt)),
				LastOutcome: ent.LastOutcome, LastTaskID: taskID, State: doc,
			}); err != nil {
				return nil, err
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(p.Snoozes)) {
		s := p.Snoozes[id]
		if err := putKeyed("task_snoozes", id, divSnoozeRow{
			TaskID: id, UntilAt: normTime(ledgerTime(s.Until)), CreatedAt: normTime(ledgerTime(s.CreatedAt)),
			TaskUpdatedAt: normTimePtr(timePtrIfNonZero(s.BeadUpdated)), AskedHash: s.Asked, Reason: s.Reason,
		}); err != nil {
			return nil, err
		}
	}
	for _, src := range slices.Sorted(maps.Keys(p.SourceHealth)) {
		sh := p.SourceHealth[src]
		state := sh.State
		if state == "" {
			state = store.SourceStateHealthy
		}
		if err := putKeyed("source_health", src, divSourceHealthRow{
			Source: src, State: state, LastOKAt: normTimePtr(sh.LastOKAt),
			LastErrorAt: normTimePtr(sh.LastErrorAt), LastError: sh.LastError,
			ConsecutiveFailures: max(0, sh.ConsecutiveFailures), BookmarkFrozen: sh.BookmarkFrozen,
		}); err != nil {
			return nil, err
		}
	}

	// Plans, workflows, councils, tap nonces, singletons, layer2
	for _, pl := range p.Plans {
		doc, err := canonJSONStruct(pl.Plan)
		if err != nil {
			return nil, err
		}
		taskID := ""
		if pl.Plan.Bead != "" && p.TaskSet[pl.Plan.Bead] {
			taskID = pl.Plan.Bead
		}
		if err := putKeyed("execution_plans", pl.Digest, divPlanRow{
			Digest: pl.Digest, TaskID: taskID, Actor: pl.Plan.Actor, Source: pl.Plan.Source, Plan: doc,
		}); err != nil {
			return nil, err
		}
		for _, ev := range pl.Events {
			evDoc, err := canonJSONStruct(ev)
			if err != nil {
				return nil, err
			}
			if err := appendOrdered("execution_plan_events", pl.Digest, divPlanEventRow{
				Digest: pl.Digest, At: normTime(ledgerTime(ev.At)), Kind: ev.Kind, Payload: evDoc,
			}); err != nil {
				return nil, err
			}
		}
	}
	for _, wf := range p.Workflows {
		doc, err := canonJSONStruct(wf.Spec)
		if err != nil {
			return nil, err
		}
		taskID := ""
		if wf.Spec.Bead != "" && p.TaskSet[wf.Spec.Bead] {
			taskID = wf.Spec.Bead
		}
		if err := putKeyed("workflows", wf.Spec.ID, divWorkflowRow{
			ID: wf.Spec.ID, TaskID: taskID, Digest: wf.Spec.Digest, Spec: doc,
			CreatedAt: normTime(ledgerTime(wf.Spec.Created)),
		}); err != nil {
			return nil, err
		}
		for _, ev := range wf.Events {
			evDoc, err := canonJSONStruct(ev)
			if err != nil {
				return nil, err
			}
			if err := appendOrdered("workflow_events", wf.Spec.ID, divWorkflowEventRow{
				WorkflowID: wf.Spec.ID, At: normTime(ledgerTime(ev.At)), Kind: ev.Kind, Payload: evDoc,
			}); err != nil {
				return nil, err
			}
		}
	}
	for _, c := range p.Councils {
		doc, err := canonJSONStruct(c)
		if err != nil {
			return nil, err
		}
		taskID := ""
		if c.Bead != "" && p.TaskSet[c.Bead] {
			taskID = c.Bead
		}
		if err := putKeyed("councils", c.Bead, divCouncilRow{
			ID: c.Bead, TaskID: taskID, Panel: c.Panel, Phase: c.Phase, State: doc,
			CreatedAt: normTime(ledgerTime(c.StartedAt)), UpdatedAt: normTime(ledgerTime(c.UpdatedAt)),
		}); err != nil {
			return nil, err
		}
		for _, m := range c.Members {
			mDoc, err := canonJSONStruct(m)
			if err != nil {
				return nil, err
			}
			helperID := ""
			if m.HelperBead != "" && p.TaskSet[m.HelperBead] {
				helperID = m.HelperBead
			}
			if err := putKeyed("council_members", c.Bead+"/"+m.Role, divCouncilMemberRow{
				CouncilID: c.Bead, Role: m.Role, Label: m.Label, HelperTaskID: helperID,
				Status: m.Status, Member: mDoc,
			}); err != nil {
				return nil, err
			}
		}
	}
	for _, nonce := range slices.Sorted(maps.Keys(p.TapUsedNonces)) {
		exp := time.Unix(p.TapUsedNonces[nonce], 0).UTC()
		if err := putKeyed("tap_used_nonces", nonce, divTapNonceRow{
			Nonce: nonce, ExpiresAt: normTime(exp), ConsumedAt: normTime(p.Now),
		}); err != nil {
			return nil, err
		}
	}
	if p.NotifyStatus != nil {
		doc, err := canonJSONStruct(p.NotifyStatus)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("notify_deliveries", "1", divVersionJSONRow{Version: p.NotifyStatus.Version, Doc: doc}); err != nil {
			return nil, err
		}
	}
	if p.DesktopJournal != nil {
		doc, err := canonJSONStruct(p.DesktopJournal)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("desktop_notifications", "1", divVersionJSONRow{Version: p.DesktopJournal.Version, Doc: doc}); err != nil {
			return nil, err
		}
	}
	if p.InboxRunner != nil {
		doc, err := canonJSONStruct(p.InboxRunner)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("inbox_runner_state", "1", divVersionJSONRow{Version: p.InboxRunner.Version, Doc: doc}); err != nil {
			return nil, err
		}
	}
	if p.DigestState != nil {
		doc, err := canonJSONStruct(p.DigestState)
		if err != nil {
			return nil, err
		}
		if err := putKeyed("digest_state", "1", divDigestStateRow{
			At: normTimePtr(timePtrIfNonZero(p.DigestState.At)), Doc: doc,
		}); err != nil {
			return nil, err
		}
	}
	for _, d := range p.Layer2Decisions {
		dlgDoc, err := canonJSONStruct(d.Dialog)
		if err != nil {
			return nil, err
		}
		var ansDoc any
		if d.Answer != nil {
			if ansDoc, err = canonJSONStruct(d.Answer); err != nil {
				return nil, err
			}
		}
		if err := putKeyed("layer2_decisions", d.Hash, divLayer2Row{
			Hash: d.Hash, Dialog: dlgDoc, Answer: ansDoc, RaisedCount: d.Raised,
			RaisedAt: normTime(ledgerTime(d.RaisedAt)), LastRaisedAt: normTime(ledgerTime(d.LastRaisedAt)),
		}); err != nil {
			return nil, err
		}
	}

	// WaitAuthority domains (qm_auth.*)
	if err := populateBaselineAuthSnapshots(p, putKeyed, appendOrdered); err != nil {
		return nil, err
	}
	return snaps, nil
}

func timePtrIfNonZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := normTime(t)
	return &u
}
