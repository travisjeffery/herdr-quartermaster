package main

import (
	"encoding/json"
	"strings"
)

// qm_claim_file and qm_claim_respond (claim.go). Claiming is a worker's,
// because the lease and the answer go to a task. The coordinator gets
// responding too, unlike negotiations: an expired claim lands in its
// inbox precisely so it can reassign the file, and answering the claim is
// how that reassignment reaches the claimant as a lease rather than as
// prose it has to act on by hand.

type mcpClaimEnvelope struct {
	V              int           `json:"v"`
	Kind           string        `json:"kind"`
	AuthorityGrade string        `json:"authority_grade"`
	Status         string        `json:"status"`
	Deduped        bool          `json:"deduped"`
	Line           string        `json:"line"`
	Claim          messageRecord `json:"claim"`
	Redactions     []string      `json:"redactions"`
}

func claimEnvelope(res claimResult, clientKey string) mcpClaimEnvelope {
	red := newRedactionTracker(WorkProjectionAgent)
	return mcpClaimEnvelope{V: qmpVersion, Kind: "file_claim", AuthorityGrade: WorkAuthorityLocalStore,
		Status: res.Status, Deduped: res.Deduped, Line: red.scrubText(res.Line),
		Claim: scrubMessageRecord(res.Claim, clientKey, red), Redactions: red.list()}
}

func (s *mcpServer) toolClaimFile(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_claim_file"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		Path           string `json:"path"`
		Why            string `json:"why"`
		Owner          string `json:"owner"`
		Within         string `json:"within"`
		For            string `json:"for"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{"path", "why"} {
		if _, ok := keys[required]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"" + required + "\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	if owner := strings.TrimSpace(in.Owner); owner != "" {
		own, oerr := s.taskShow(s.profile.TaskScope)
		target, terr := s.taskShow(owner)
		if oerr != nil || terr != nil {
			return nil, nil, qmpErr(qmpNotFound, nil, "task not found")
		}
		if relationBetween(own, target) == "" {
			s.journalScopeDenied(s.profile.TaskScope, "qm_claim_file", "claim against an unrelated task refused")
		}
	}
	clientKey, internalKey, err := s.questionMCPKey(keys, in.IdempotencyKey)
	if err != nil {
		return nil, nil, err
	}
	actor := s.mcpActor()
	res, err := requestClaim(claimEnv{menv: s.messageEnv}, claimOpts{From: s.profile.TaskScope,
		Path: in.Path, Why: in.Why, Owner: in.Owner, Within: in.Within, For: in.For,
		Key: internalKey, Actor: &actor})
	if err != nil {
		return nil, nil, mapQuestionWriteError(clientKey, err)
	}
	return claimEnvelope(res, clientKey), nil, nil
}

func (s *mcpServer) toolClaimRespond(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker && s.profile.Kind != mcpProfileKindCoordinator {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_claim_respond"}, nil
	}
	var in struct {
		V      *int   `json:"v"`
		Claim  string `json:"claim"`
		Action string `json:"action"`
		Reason string `json:"reason"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{"claim", "action"} {
		if _, ok := keys[required]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"" + required + "\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	if in.Action != "release" && in.Action != "keep" {
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": "action"},
			"action %q: want release or keep", in.Action)
	}
	id := strings.TrimSpace(in.Claim)
	if s.profile.Kind == mcpProfileKindWorker {
		if anchor, err := readMessage(id); err == nil && anchor.Kind == messageKindFileClaim &&
			anchor.To.Task != "" && anchor.To.Task != s.profile.TaskScope {
			s.journalScopeDenied(s.profile.TaskScope, "qm_claim_respond", "answer to another task's claim refused")
		}
	}
	res, err := respondClaim(claimEnv{menv: s.messageEnv}, claimRespondOpts{ID: id,
		Reason: in.Reason, Keep: in.Action == "keep", Actor: s.mcpActor()})
	if err != nil {
		return nil, nil, mapQuestionWriteError("", err)
	}
	return claimEnvelope(res, ""), nil, nil
}
