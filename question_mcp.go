package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"strings"
)

// qm_question_ask and qm_question_answer (question.go), where workers
// actually work. Asking belongs to the worker profiles, because the
// answer has to go to a task's worker and the coordinator has no task;
// answering rides in the coordinator's profile too, so it can step in for
// a recipient who isn't there rather than letting the default stand on a
// question it knows the answer to.

type mcpQuestionEnvelope struct {
	V              int           `json:"v"`
	Kind           string        `json:"kind"`
	AuthorityGrade string        `json:"authority_grade"`
	Status         string        `json:"status"`
	Deduped        bool          `json:"deduped"`
	Late           bool          `json:"late,omitempty"`
	Line           string        `json:"line"`
	Question       messageRecord `json:"question"`
	Redactions     []string      `json:"redactions"`
}

func (s *mcpServer) questionMCPKey(keys map[string]json.RawMessage, raw string) (client, internal string, err error) {
	if _, hasKey := keys["idempotency_key"]; hasKey {
		if client, err = validateWorkClientKey("idempotency_key", raw, true); err != nil {
			return "", "", err
		}
	}
	stateRoot, err := s.checkWriteStateDir()
	if err != nil {
		return "", "", err
	}
	internal, err = s.scopedMCPKey(stateRoot, qmpFamilyMessage, client)
	return client, internal, err
}

func (s *mcpServer) toolQuestionAsk(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_question_ask"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		Task           string `json:"bead"` // compat: phase B (#434)
		Text           string `json:"text"`
		Default        string `json:"default"`
		Within         string `json:"within"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{compatTaskKey, "text", "default"} {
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
	// The scope check is journaled here and enforced again in
	// askQuestion, which is the one the CLI shares.
	own, oerr := s.taskShow(s.profile.TaskScope)
	target, terr := s.taskShow(task)
	if oerr != nil || terr != nil {
		return nil, nil, qmpErr(qmpNotFound, nil, "task not found")
	}
	if relationBetween(own, target) == "" {
		s.journalScopeDenied(s.profile.TaskScope, "qm_question_ask", "question to an unrelated task refused")
		return nil, nil, qmpErr(qmpInvalidRequest, map[string]any{"field": taskKey},
			"a worker may ask only its parent, a sibling, or a task it depends on or that depends on it; %s is none of those for %s. Note what you need on your own task, or ask the coordinator", task, s.profile.TaskScope)
	}
	clientKey, internalKey, err := s.questionMCPKey(keys, in.IdempotencyKey)
	if err != nil {
		return nil, nil, err
	}
	actor := s.mcpActor()
	res, err := askQuestion(questionEnv{menv: s.messageEnv}, questionOpts{
		From: s.profile.TaskScope, To: task, Text: in.Text, Default: in.Default,
		Within: in.Within, Key: internalKey, Actor: &actor,
	})
	if err != nil {
		return nil, nil, mapQuestionWriteError(clientKey, err)
	}
	red := newRedactionTracker(WorkProjectionAgent)
	return mcpQuestionEnvelope{V: qmpVersion, Kind: "question", AuthorityGrade: WorkAuthorityLocalStore,
		Status: res.Status, Deduped: res.Deduped, Line: red.scrubText(res.Line),
		Question: scrubMessageRecord(res.Question, clientKey, red), Redactions: red.list()}, nil, nil
}

func (s *mcpServer) toolQuestionAnswer(raw json.RawMessage, keys map[string]json.RawMessage) (any, *mcpRPCError, error) {
	if s.profile.Kind != mcpProfileKindWorker && s.profile.Kind != mcpProfileKindCoordinator {
		return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "Unknown tool: qm_question_answer"}, nil
	}
	var in struct {
		V              *int   `json:"v"`
		Question       string `json:"question"`
		Text           string `json:"text"`
		IdempotencyKey string `json:"idempotency_key"`
	}
	if rpcErr := decodeClosedArgs(raw, &in); rpcErr != nil {
		return nil, rpcErr, nil
	}
	for _, required := range []string{"question", "text"} {
		if _, ok := keys[required]; !ok {
			return nil, &mcpRPCError{Code: mcpErrInvalidParams, Message: "missing required parameter \"" + required + "\""}, nil
		}
	}
	if err := checkMCPArgVersion(in.V); err != nil {
		return nil, nil, err
	}
	id := strings.TrimSpace(in.Question)
	if s.profile.Kind == mcpProfileKindWorker {
		// Journal the refusal before answerQuestion makes it, the way
		// the other scoped writes do.
		if anchor, err := readMessage(id); err == nil && anchor.Kind == messageKindWorkerQuestion && anchor.To.Task != s.profile.TaskScope {
			s.journalScopeDenied(s.profile.TaskScope, "qm_question_answer", "answer to another task's question refused")
		}
	}
	clientKey, internalKey, err := s.questionMCPKey(keys, in.IdempotencyKey)
	if err != nil {
		return nil, nil, err
	}
	res, err := answerQuestion(questionEnv{menv: s.messageEnv}, answerOpts{
		ID: id, Text: in.Text, Key: internalKey, Actor: s.mcpActor(),
	})
	if err != nil {
		return nil, nil, mapQuestionWriteError(clientKey, err)
	}
	red := newRedactionTracker(WorkProjectionAgent)
	return mcpQuestionEnvelope{V: qmpVersion, Kind: "question", AuthorityGrade: WorkAuthorityLocalStore,
		Status: res.Status, Deduped: res.Deduped, Late: res.Late, Line: red.scrubText(res.Line),
		Question: scrubMessageRecord(res.Question, clientKey, red), Redactions: red.list()}, nil, nil
}

func mapQuestionWriteError(clientKey string, err error) error {
	err = sanitizeMCPKeyConflict("message.send", clientKey, err)
	if qe, ok := asQMPError(err); ok {
		return qe
	}
	if errors.Is(err, errTaskNotFound) || errors.Is(err, fs.ErrNotExist) {
		return qmpErr(qmpNotFound, nil, "task not found")
	}
	// A closed recipient, a duplicate answer and a question that isn't
	// one are all answers the caller can act on, so they keep their words
	// rather than becoming "unavailable".
	return qmpErr(qmpInvalidRequest, nil, "%s", err.Error())
}
