package main

import (
	"encoding/json"
	"strings"
)

// qm_interface_propose and qm_interface_respond (negotiation.go), in the
// worker profiles alone. Only the two workers negotiate; the coordinator
// decides escalations with a tell or a broadcast, which is a correction
// rather than a third round, so it doesn't get a respond tool to be
// tempted by.

type mcpNegotiationEnvelope struct {
	V              int           `json:"v"`
	Kind           string        `json:"kind"`
	AuthorityGrade string        `json:"authority_grade"`
	Status         string        `json:"status"`
	Rounds         int           `json:"rounds"`
	Deduped        bool          `json:"deduped"`
	Line           string        `json:"line"`
	Negotiation    messageRecord `json:"negotiation"`
	Redactions     []string      `json:"redactions"`
}

func negotiationEnvelope(res negotiationResult, clientKey string) mcpNegotiationEnvelope {
	red := newRedactionTracker(WorkProjectionAgent)
	return mcpNegotiationEnvelope{V: qmpVersion, Kind: "interface_negotiation",
		AuthorityGrade: WorkAuthorityLocalStore, Status: res.Status, Rounds: res.Rounds,
		Deduped: res.Deduped, Line: red.scrubText(res.Line),
		Negotiation: scrubMessageRecord(res.Negotiation, clientKey, red), Redactions: red.list()}
}

func (s *mcpServer) toolInterfacePropose(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_interface_propose"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		Task           string `json:"bead"` // compat: phase B (#434)
		Text           string `json:"text"`
		At             string `json:"at"`
		Default        string `json:"default"`
		Within         string `json:"within"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{compatTaskKey, "text", "at", "default"} {
		if _, ok := keys[required]; !ok {
			name := required
			if name == compatTaskKey {
				name = "task"
			}
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"" + name + "\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	task := strings.TrimSpace(in.Task)
	if err := checkCoordTask(taskKey, task); err != nil {
		return nil, nil, err
	}
	own, oerr := s.taskShow(s.profile.TaskScope)
	target, terr := s.taskShow(task)
	if oerr != nil || terr != nil {
		return nil, nil, qmpErr(qmpNotFound, nil, "task not found")
	}
	if relationBetween(own, target) == "" {
		s.journalScopeDenied(s.profile.TaskScope, "qm_interface_propose", "negotiation with an unrelated task refused")
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey},
			"a worker may negotiate only with its parent, a sibling, or a task it depends on or that depends on it; %s is none of those for %s", task, s.profile.TaskScope)
	}
	clientKey, internalKey, err := s.questionMCPKey(keys, in.IdempotencyKey)
	if err != nil {
		return nil, nil, err
	}
	actor := s.mcpActor()
	res, err := proposeInterface(negotiationEnv{menv: s.messageEnv}, proposeOpts{
		From: s.profile.TaskScope, To: task, Text: in.Text, At: in.At, Default: in.Default,
		Within: in.Within, Key: internalKey, Actor: &actor,
	})
	if err != nil {
		return nil, nil, mapQuestionWriteError(clientKey, err)
	}
	return negotiationEnvelope(res, clientKey), nil, nil
}

func (s *mcpServer) toolInterfaceRespond(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_interface_respond"}, nil
	}
	var in struct {
		V           *int   `json:"v"`
		Negotiation string `json:"negotiation"`
		Action      string `json:"action"`
		Text        string `json:"text"`
		Reason      string `json:"reason"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{"negotiation", "action"} {
		if _, ok := keys[required]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"" + required + "\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	if in.Action != "accept" && in.Action != "counter" {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "action"},
			"action %q: want accept or counter. Those are the only moves a round has", in.Action)
	}
	id := strings.TrimSpace(in.Negotiation)
	if anchor, err := readMessage(id); err == nil && anchor.Kind == messageKindInterfaceNegotiation &&
		anchor.To.Task != s.profile.TaskScope && (anchor.From == nil || anchor.From.Task != s.profile.TaskScope) {
		s.journalScopeDenied(s.profile.TaskScope, "qm_interface_respond", "move in another pair's negotiation refused")
	}
	res, err := respondInterface(negotiationEnv{menv: s.messageEnv}, respondOpts{
		ID: id, Text: in.Text, Reason: in.Reason, Counter: in.Action == "counter", Actor: s.mcpActor(),
	})
	if err != nil {
		return nil, nil, mapQuestionWriteError("", err)
	}
	return negotiationEnvelope(res, ""), nil, nil
}
