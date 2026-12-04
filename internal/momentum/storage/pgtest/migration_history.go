package pgtest

import (
	"context"
	"database/sql"
)

// DamageMigrationHistory удаляет последнюю миграцию или искажает первую контрольную сумму в одноразовой БД.
func DamageMigrationHistory(ctx context.Context, db *sql.DB, removeLatest bool) error {
	query := `UPDATE momentum.schema_migrations SET checksum=decode(repeat('f',64),'hex')
 WHERE starts_with(current_database(),'momentum_test_') AND version=1 RETURNING version`
	if removeLatest {
		query = `DELETE FROM momentum.schema_migrations WHERE starts_with(current_database(),'momentum_test_')
 AND version=(SELECT max(version) FROM momentum.schema_migrations) RETURNING version`
	}
	var version int
	return db.QueryRowContext(ctx, query).Scan(&version)
}
