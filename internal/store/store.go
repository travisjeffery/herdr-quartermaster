package store

import (
	"context"
	"time"
)

// BackendKind identifies the physical persistence implementation selected by
// configuration.
type BackendKind string

const (
	BackendLegacy   BackendKind = "legacy"
	BackendPostgres BackendKind = "postgres"
)

// StoreIdentity uniquely identifies a Quartermaster installation and its
// durable schema epoch.
type StoreIdentity struct {
	InstallationID string    `json:"installation_id"`
	HistoryLineage string    `json:"history_lineage"`
	SchemaEpoch    int64     `json:"schema_epoch"`
	CreatedAt      time.Time `json:"created_at"`
}

// Store is the domain-partitioned persistence contract decoupling Quartermaster
// callers from physical storage.
type Store interface {
	Tasks() TaskStore
	Events() EventStore
	Runs() RunStore          // delegations, jobs, holds, answer claims, idempotency keys
	Reviews() ReviewStore    // review loops & rounds
	Verify() VerifyStore     // verify marks & repo heads
	Distill() DistillStore   // distillation proposals & scan state
	Friction() FrictionStore // secret-scrubbed friction reports
	Ops() OpsStore           // ticker snapshots, inbox, desk, outbox, autonomy, journal, leases, signals, messages, watches, timers, schedules, snoozes, source health, cards, plans, workflows, councils, tap nonces, notify, desktop, inbox runner, digest, layer2 decisions
	HealthCheck(ctx context.Context) error
	Close() error
}
