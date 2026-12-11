package postgres

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// A driver preflight alone cannot keep older or non-Go clients out. A zero
// database connection limit rejects all non-superuser client connections,
// including replication helpers connecting to this database. Maintenance uses
// the trusted local admin. Never change a role, membership, ACL or HBA rule.
func databaseConnectionLimit(ctx context.Context, tx pgx.Tx) (int32, error) {
	var limit int32
	err := tx.QueryRow(ctx, `SELECT datconnlimit FROM pg_catalog.pg_database WHERE datname = current_database()`).Scan(&limit)
	return limit, err
}

func setDatabaseConnectionLimit(ctx context.Context, tx pgx.Tx, limit int32) error {
	if limit < -1 {
		return fmt.Errorf("invalid database connection limit: %d", limit)
	}
	_, err := tx.Exec(ctx, `SELECT qm_core.set_reopen_connection_limit($1::integer)`, limit)
	return err
}

func verifyDatabaseFence(ctx context.Context, tx pgx.Tx) error {
	limit, err := databaseConnectionLimit(ctx, tx)
	if err != nil {
		return err
	}
	if limit != 0 {
		return fmt.Errorf("%w: database connection limit is %d; fence the private maintenance target before verification", ErrReopenRefused, limit)
	}
	var prepared, clients, subscriptions bool
	if err := tx.QueryRow(ctx, `SELECT
		EXISTS (SELECT FROM pg_catalog.pg_prepared_xacts WHERE database = current_database()),
		EXISTS (SELECT FROM pg_catalog.pg_stat_activity WHERE datname = current_database()
		  AND pid <> pg_backend_pid() AND backend_type = 'client backend'
		  AND usename IN ('qm_app','qm_authority','qm_worker')),
		EXISTS (SELECT FROM pg_catalog.pg_subscription WHERE subenabled
		  AND subdbid = (SELECT oid FROM pg_catalog.pg_database WHERE datname = current_database()))`).Scan(&prepared, &clients, &subscriptions); err != nil {
		return err
	}
	if prepared || clients || subscriptions {
		return fmt.Errorf("%w: incomplete writer drain (prepared transactions=%t, writer sessions=%t, subscriptions=%t)", ErrReopenRefused, prepared, clients, subscriptions)
	}
	return nil
}
