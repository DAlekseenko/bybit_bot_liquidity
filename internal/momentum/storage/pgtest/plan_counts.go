package pgtest

import (
	"context"
	"database/sql"
)

// PlanCounts считает слоты и ревизии указанного запуска или всей одноразовой базы при пустом runID.
func PlanCounts(ctx context.Context, db *sql.DB, runID string) (runs, revisions int, err error) {
	err = db.QueryRowContext(ctx, `SELECT
 (SELECT count(*) FROM momentum.rebalance_runs WHERE $1 = '' OR run_id = $1),
 (SELECT count(*) FROM momentum.plan_revisions WHERE $1 = '' OR run_id = $1)`, runID).Scan(&runs, &revisions)
	return runs, revisions, err
}
