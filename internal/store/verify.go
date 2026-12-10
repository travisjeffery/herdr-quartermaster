package store

import (
	"context"
	"time"
)

// VerifyEvidence records one piece of staleness verification evidence for a task.
type VerifyEvidence struct {
	Class  string `json:"class"`
	Strong bool   `json:"strong,omitempty"`
	Detail string `json:"detail"`
}

// ActionRun mirrors a tracked CI workflow run attached to a task or verify mark.
type ActionRun struct {
	ID         int64     `json:"databaseId"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Workflow   string    `json:"workflowName"`
	URL        string    `json:"url"`
	Title      string    `json:"displayTitle"`
	Repo       string    `json:"repo"`
	CreatedAt  time.Time `json:"createdAt"`
	NextPollAt time.Time `json:"next_poll_at,omitempty"`
	PollCount  int       `json:"poll_count,omitempty"`
}

// RunBackoff tracks exponential backoff for erroring workflow run lookups.
type RunBackoff struct {
	NextPollAt time.Time `json:"next_poll_at"`
	PollCount  int       `json:"poll_count"`
}

// VerifyMark records the last staleness verification snapshot for one task.
type VerifyMark struct {
	Updated   time.Time                 `json:"updated"`
	Linear    string                    `json:"linear,omitempty"`
	PRs       string                    `json:"prs,omitempty"`
	Main      string                    `json:"main,omitempty"`
	Desc      string                    `json:"desc,omitempty"`
	Refs      []string                  `json:"refs,omitempty"`
	Present   []string                  `json:"present,omitempty"`
	Gone      []string                  `json:"gone,omitempty"`
	FailedRun *ActionRun                `json:"failed_run,omitempty"`
	Evidence  map[string]VerifyEvidence `json:"evidence,omitempty"`
	FullAt    time.Time                 `json:"full_at"`
	At        time.Time                 `json:"at"`
	Line      string                    `json:"line,omitempty"`
	Acted     string                    `json:"acted,omitempty"`
	Rejected  []string                  `json:"rejected,omitempty"`
	RejectedN int                       `json:"rejected_n,omitempty"`
}

// VerifyRepo caches the last inspected default-branch head SHA for one repo slug.
type VerifyRepo struct {
	Head     string    `json:"head"`
	Searched time.Time `json:"searched"`
}

// VerifyState is the aggregate persisted in verify-state.json.
type VerifyState struct {
	Verified    map[string]VerifyMark `json:"verified,omitempty"`
	VerifyRepos map[string]VerifyRepo `json:"verify_repos,omitempty"`
}

// VerifyStore persists per-task staleness verify marks and per-repo head caches.
type VerifyStore interface {
	Load(ctx context.Context) (VerifyState, error)
	Save(ctx context.Context, st VerifyState) error
	GetMark(ctx context.Context, taskID string) (VerifyMark, bool, error)
	PutMark(ctx context.Context, taskID string, mark VerifyMark) error
	DeleteMark(ctx context.Context, taskID string) error
	GetRepo(ctx context.Context, repoSlug string) (VerifyRepo, bool, error)
	PutRepo(ctx context.Context, repoSlug string, repo VerifyRepo) error
}
