package pgtest

import (
	"context"
	"database/sql"
)

// SeedAuditControl создаёт первую ревизию Testnet для сверки на одноразовой базе.
func SeedAuditControl(ctx context.Context, db *sql.DB, account, strategy, hash, mode string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO momentum.control_revisions(environment,account_id,strategy_id,revision,mode,action,actor,reason,config_hash) VALUES ('testnet',$1,$2,1,$4,'INITIALIZE','SYSTEM','audit fixture',decode($3,'hex'))`, account, strategy, hash, mode)
	return err
}
