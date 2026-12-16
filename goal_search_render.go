package main

import (
	"bytes"
	"html/template"
)

// Keep the source templates unexecuted so each request can bind just its
// task-detail URLs. Card confirmation URLs are already part of the authorized
// snapshot. Never construct, copy into the index or retarget those URLs.
var findTemplates = template.Must(template.Must(goalTemplate.Clone()).Parse(goalSearchHTML))
var goalSearchTemplate = template.Must(findTemplates.Clone())

type findView struct {
	findPage
	Snapshot *inboxSnapshot
	Notices  []goalNotice
}

// Omit the pane header even on title and menu matches. Only change the
// presentation copy, not the original Attention card or its destinations.
func (v findView) Prompt(i int) inboxPrompt {
	p := v.Snapshot.Prompts[i]
	p.Lines = []string{"Prompt text omitted from search. Review the request before confirming."}
	return p
}

func (e *cachedInboxBase) renderFind(buf *bytes.Buffer, r goalRequest) error {
	p := e.findPage(r)
	t := goalSearchTemplate
	if p.hasCards {
		local, err := findTemplates.Clone()
		if err != nil {
			return err
		}
		t = local.Funcs(template.FuncMap{"taskPath": p.Request.findDetail})
	}
	return t.ExecuteTemplate(buf, "results", findView{p, &e.snap, e.activity.operator})
}
