package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// On-demand tap link minting: GET /tap-links/<task> on the existing tailnet
// tap listener mints fresh, short-lived (15m) signed one-time /tap/<token>
// links for a single task's live approval prompt or live needs_me question.
// Every request enforces the same fail-closed guards as a tap: [tap] enabled,
// tailnet source IP, `tailscale whois`, and explicit membership in [tap]
// devices. Minted URLs are bearer credentials returned only in the HTTP
// response — never stored, logged, journalled, or written to the inbox.

type tapLinksResponse struct {
	Task     string            `json:"bead"` // compat: phase B (#434)
	Kind     string            `json:"kind"`
	Question string            `json:"question"`
	Expires  time.Time         `json:"expires"`
	Links    []tapLinksItem    `json:"links"`
	FreeText *tapLinksFreeText `json:"free_text,omitempty"`
}

type tapLinksItem struct {
	N     int    `json:"n"`
	Label string `json:"label"`
	URL   string `json:"url"`
}

type tapLinksFreeText struct {
	URL      string `json:"url"`
	MaxChars int    `json:"max_chars"`
}

func (s *tapServer) tapLinksBaseURL() (string, error) {
	if s.base != "" {
		return strings.TrimRight(s.base, "/"), nil
	}
	return tapBaseURL(s.cfg)
}

func (s *tapServer) journalMint(task, kind, device string, count int) {
	text := fmt.Sprintf("TAP MINTED: %d %s link(s) for device %s", count, kind, device)
	rec := journalRecord{
		At:     s.now(),
		Kind:   journalTap,
		Task:   task,
		Class:  -1,
		Action: "mint",
		Pass:   true,
		Text:   text,
	}
	if err := appendJournal(rec); err != nil {
		s.logf("tap: journal a mint: %v", err)
	}
	s.logf("tap minted: bead=%s kind=%s device=%s count=%d", task, kind, device, count)
}

func (s *tapServer) handleTapLinks(w http.ResponseWriter, r *http.Request) {
	rawTask := ""
	if rest, ok := strings.CutPrefix(r.URL.Path, "/tap-links/"); ok {
		rawTask = rest
	}
	journalTask := ""
	if rawTask != "" && !strings.Contains(rawTask, "/") && taskName.MatchString(rawTask) {
		journalTask = rawTask
	}

	// The current policy decides whether taps are off, not the startup
	// snapshot, so disabling [tap] stops minting without a restart. A
	// policy load error falls through to requireAuth, which refuses.
	if tapCfg, err := s.currentTapConfig(); err == nil && !tapCfg.Enabled {
		s.refuseJSON(w, http.StatusNotFound, journalTask, "approval taps are off")
		return
	}
	ident, ok := s.requireAuth(w, r, journalTask, true)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		s.refuseJSON(w, http.StatusMethodNotAllowed, journalTask, "tap-links is GET only")
		return
	}
	if rawTask == "" {
		s.refuseJSON(w, http.StatusNotFound, "", "task id is required")
		return
	}
	if journalTask == "" {
		s.refuseJSON(w, http.StatusNotFound, "", "invalid task id")
		return
	}
	task := journalTask

	if s.env.show == nil {
		s.refuseJSON(w, http.StatusInternalServerError, task, "task lookup is unavailable")
		return
	}
	b, err := s.env.show(task)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errTaskNotFound) || strings.Contains(strings.ToLower(err.Error()), "not found") {
			status = http.StatusNotFound
		}
		s.refuseJSON(w, status, task, err.Error())
		return
	}
	if b.ID == "" {
		b.ID = task
	}
	if b.Status == StatusClosed {
		s.refuseJSON(w, http.StatusNotFound, b.ID, fmt.Sprintf("the task is gone: %s is closed", b.ID))
		return
	}
	if b.Status == StatusNeedsMe && pendingCommand(b.Notes) != "" {
		s.refuseJSON(w, http.StatusNotFound, b.ID, fmt.Sprintf("%s is a RUN: task; commands cannot be tapped", b.ID))
		return
	}

	host := taskHost(b)
	if host == "" {
		host = localHost
	}
	var (
		a        *Agent
		agentErr error
	)
	if s.env.agent != nil {
		a, agentErr = s.env.agent(host, agentName(b.ID))
	}

	var (
		livePrompt *ApprovalPrompt
		promptErr  error
	)
	switch {
	case agentErr != nil:
		promptErr = fmt.Errorf("find the worker%s: %w", onHost(host), agentErr)
	case a == nil:
		promptErr = fmt.Errorf("%s has no worker running%s", b.ID, onHost(host))
	default:
		p, err := readAgentPrompt(s.env, host, a)
		if err == nil {
			livePrompt = &p
		} else {
			promptErr = err
		}
	}

	var (
		kind     string
		question string
		liveQ    *NeedsMeQuestion
	)
	if livePrompt != nil {
		kind = questionKindPrompt
		question = promptQuestionText(*livePrompt)
	} else if b.Status == StatusNeedsMe {
		q, ok := parseTappableNeedsMeQuestion(b.Notes)
		if !ok {
			if strings.Contains(b.Notes, "NEEDS_ME ANSWERED:") {
				s.refuseJSON(w, http.StatusNotFound, b.ID, fmt.Sprintf("the question is gone: %s was already answered", b.ID))
			} else {
				s.refuseJSON(w, http.StatusNotFound, b.ID, fmt.Sprintf("%s has no live prompt or question", b.ID))
			}
			return
		}
		if a != nil && a.Status == "working" {
			s.refuseJSON(w, http.StatusNotFound, b.ID, errWorkerWorking.Error())
			return
		}
		kind = questionKindNeedsMe
		question = strings.Join(q.Lines, "\n")
		liveQ = &q
	} else {
		reason := "no prompt showing"
		if promptErr != nil {
			reason = promptErr.Error()
		}
		s.refuseJSON(w, http.StatusNotFound, b.ID, reason)
		return
	}

	if len(s.secret) < 16 {
		s.refuseJSON(w, http.StatusInternalServerError, b.ID, "tap secret is unavailable")
		return
	}
	base, err := s.tapLinksBaseURL()
	if err != nil {
		s.refuseJSON(w, http.StatusInternalServerError, b.ID, "tap base URL unavailable: "+err.Error())
		return
	}

	now := s.now()
	var (
		minted   []tapLink
		freeText *tapLinksFreeText
		exp      time.Time
	)
	if livePrompt != nil {
		minted, err = mintTapLinks(s.secret, base, b.ID, *livePrompt, now)
		if err != nil || len(minted) == 0 {
			reason := "could not mint tap links"
			if err != nil {
				reason += ": " + err.Error()
			}
			s.refuseJSON(w, http.StatusInternalServerError, b.ID, reason)
			return
		}
		exp = minted[0].Exp
	} else {
		minted, err = mintQuestionTapLinks(s.secret, base, b.ID, *liveQ, now)
		if err != nil {
			s.refuseJSON(w, http.StatusInternalServerError, b.ID, "could not mint tap links: "+err.Error())
			return
		}
		ft, err := mintQuestionFreeTextTapLink(s.secret, base, b.ID, *liveQ, now)
		if err != nil {
			s.refuseJSON(w, http.StatusInternalServerError, b.ID, "could not mint free-text tap link: "+err.Error())
			return
		}
		freeText = &tapLinksFreeText{URL: ft.URL, MaxChars: tapMaxFreeTextRunes}
		exp = ft.Exp
		if len(minted) > 0 {
			exp = minted[0].Exp
		}
	}

	items := make([]tapLinksItem, len(minted))
	for i, l := range minted {
		items[i] = tapLinksItem{N: l.Option.Number, Label: l.Option.Label, URL: l.URL}
	}
	resp := tapLinksResponse{
		Task:     b.ID,
		Kind:     kind,
		Question: question,
		Expires:  time.Unix(exp.Unix(), 0).In(now.Location()),
		Links:    items,
		FreeText: freeText,
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(resp); err != nil {
		s.logf("tap: encode tap-links: %v", err)
		s.refuseJSON(w, http.StatusInternalServerError, b.ID, "could not encode tap links JSON")
		return
	}

	mintCount := len(items)
	if freeText != nil {
		mintCount++
	}
	s.journalMint(b.ID, kind, ident.Device, mintCount)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
