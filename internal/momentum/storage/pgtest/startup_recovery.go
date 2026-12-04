package pgtest

import (
	"context"
	"database/sql"
)

// FailRecoveryFillCommit устанавливает отложенный отказ при COMMIT исполнения в одноразовой БД.
func FailRecoveryFillCommit(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `DO $$ BEGIN
 IF NOT starts_with(current_database(),'momentum_test_') THEN RAISE EXCEPTION 'expected disposable database'; END IF;
 CREATE FUNCTION public.stop_commit() RETURNS trigger LANGUAGE plpgsql AS $f$ BEGIN RAISE EXCEPTION 'deferred'; END $f$;
 CREATE CONSTRAINT TRIGGER stop_commit AFTER INSERT ON momentum.fills DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION public.stop_commit();
 END $$`)
	return err
}
