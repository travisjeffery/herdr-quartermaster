package main

import (
	"encoding/json"
	"strings"
)

// qm_handoff and qm_handoff_pickup (workhandoff.go). Handing work over is a
// worker's, because the evidence comes from its task's branch. The
// coordinator gets pickup too, for the same reason it gets claim
// responding: an unclaimed handoff lands in its inbox precisely so it can
// place the work, and picking it up for a task is how that reaches the
// recipient with the caveats rather than as prose.

type mcpWorkHandoffEnvelope struct {
	V              int           `json:"v"`
	Kind           string        `json:"kind"`
	AuthorityGrade string        `json:"authority_grade"`
	Status         string        `json:"status"`
	Deduped        bool          `json:"deduped"`
	Line           string        `json:"line"`
	Handoff        messageRecord `json:"handoff"`
	Redactions     []string      `json:"redactions"`
}

func workHandoffEnvelope(res workHandoffResult, clientKey string) mcpWorkHandoffEnvelope {
	red := newRedactionTracker(WorkProjectionAgent)
	return mcpWorkHandoffEnvelope{V: qmpVersion, Kind: "partial_handoff", AuthorityGrade: WorkAuthorityLocalStore,
		Status: res.Status, Deduped: res.Deduped, Line: red.scrubText(res.Line),
		Handoff: scrubMessageRecord(res.Handoff, clientKey, red), Redactions: red.list()}
}

func (s *mcpServer) workHandoffEnv() workHandoffEnv {
	env := liveWorkHandoffEnv(s.cfg, s.messageEnv)
	env.list = s.taskList
	return env
}

func (s *mcpServer) toolWorkHandoff(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_handoff"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		Task           string `json:"task"`
		Text           string `json:"text"`
		Proven         string `json:"proven"`
		Unproven       string `json:"unproven"`
		Stopped        string `json:"stopped"`
		Plan           bool   `json:"plan"`
		Within         string `json:"within"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{"task", "text", "proven", "unproven", "stopped"} {
		if _, ok := keys[required]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"" + required + "\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	own, oerr := s.taskShow(s.profile.TaskScope)
	target, terr := s.taskShow(strings.TrimSpace(in.Task))
	if oerr != nil || terr != nil {
		return nil, nil, qmpErr(qmpNotFound, nil, "task not found")
	}
	if relationBetween(own, target) == "" {
		s.journalScopeDenied(s.profile.TaskScope, "qm_handoff", "handoff to an unrelated task refused")
	}
	clientKey, internalKey, err := s.questionMCPKey(keys, in.IdempotencyKey)
	if err != nil {
		return nil, nil, err
	}
	actor := s.mcpActor()
	res, err := sendWorkHandoff(s.workHandoffEnv(), workHandoffOpts{From: s.profile.TaskScope,
		To: in.Task, Text: in.Text, Proven: in.Proven, Unproven: in.Unproven, Stopped: in.Stopped,
		Plan: in.Plan, Within: in.Within, Key: internalKey, Actor: &actor})
	if err != nil {
		return nil, nil, mapQuestionWriteError(clientKey, err)
	}
	return workHandoffEnvelope(res, clientKey), nil, nil
}

func (s *mcpServer) toolWorkHandoffPickup(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker && s.profile.Kind != mcpProfileKindCoordinator {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_handoff_pickup"}, nil
	}
	var in struct {
		V       *int   `json:"v"`
		Handoff string `json:"handoff"`
		Task    string `json:"task"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	if _, ok := keys["handoff"]; !ok {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"handoff\""}, nil
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	actor := s.mcpActor()
	if s.profile.Kind == mcpProfileKindWorker {
		actor.Task = s.profile.TaskScope
	} else {
		actor.Task = strings.TrimSpace(in.Task)
	}
	res, err := pickupWorkHandoff(s.workHandoffEnv(), workHandoffPickupOpts{ID: strings.TrimSpace(in.Handoff), Actor: actor})
	if err != nil {
		return nil, nil, mapQuestionWriteError("", err)
	}
	return workHandoffEnvelope(res, ""), nil, nil
}
