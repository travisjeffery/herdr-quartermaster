package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/travisjeffery/herdr-quartermaster/internal/compatjson"
)

// Shared guards for desk mutations: the CSRF header, a strict JSON body, and
// a task id that's safe to act on.

const (
	tapDeskCSRFHeader = "X-Quartermaster-Desk"
	tapDeskCSRFValue  = "1"
	deskMaxTaskRunes  = 128
)

func collectLayer2BlockedTasks(deskEvs []DeskEventItem) map[string]bool {
	out := map[string]bool{}
	for _, e := range deskEvs {
		if e.Reason != deskReasonLayer2Dialog && e.Reason != deskReasonLayer2GuardAsk && e.Target != layer2Target {
			continue
		}
		if e.Task != "" {
			out[e.Task] = true
		}
		if e.Target != "" {
			out[e.Target] = true
		}
	}
	return out
}

func hasPendingLayer2DialogForTask(task string) (bool, error) {
	if task == layer2Target {
		return true, nil
	}
	evs, err := readDeskEvents()
	if err != nil {
		return false, err
	}
	return collectLayer2BlockedTasks(evs)[task], nil
}

func isValidDeskMutationTaskID(raw string) bool {
	if raw == "" || raw != strings.TrimSpace(raw) || len(raw) > deskMaxTaskRunes {
		return false
	}
	if strings.Contains(raw, "..") || !taskName.MatchString(raw) {
		return false
	}
	switch strings.ToLower(raw) {
	case "global", "-", "*":
		return false
	}
	return true
}

func (s *tapServer) requireDeskMutationHeaders(w http.ResponseWriter, r *http.Request, task string) bool {
	csrfVals := r.Header.Values(tapDeskCSRFHeader)
	if len(csrfVals) != 1 || strings.TrimSpace(csrfVals[0]) != tapDeskCSRFValue {
		s.refuseJSON(w, http.StatusForbidden, task, "missing or invalid CSRF header ("+tapDeskCSRFHeader+": "+tapDeskCSRFValue+" required)")
		return false
	}
	ct := strings.TrimSpace(r.Header.Get("Content-Type"))
	if ct == "" {
		s.refuseJSON(w, http.StatusUnsupportedMediaType, task, "Content-Type must be application/json")
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		s.refuseJSON(w, http.StatusUnsupportedMediaType, task, "Content-Type must be application/json")
		return false
	}
	return true
}

func decodeStrictJSONBody(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r.Body == nil {
		return errors.New("request body is empty")
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	raw, _ = compatjson.Normalize(raw, dst) // a task under its new name reads as the old key (issue 434, B1)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra struct{}
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}
