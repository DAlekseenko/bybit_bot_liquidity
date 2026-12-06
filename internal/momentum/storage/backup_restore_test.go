package storage

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestBackupRestorePostgres проверяет штатный скрипт реальными утилитами одноразового PostgreSQL 17.
func TestBackupRestorePostgres(t *testing.T) {
	container := os.Getenv("MOMENTUM_TEST_BACKUP_CONTAINER")
	if container == "" {
		t.Skip("нужен одноразовый PostgreSQL 17 и MOMENTUM_TEST_BACKUP_CONTAINER")
	}
	source := executionLedgerDatabase(t)
	restore := openTestPostgres(t)
	migrationValue(t, source, "SELECT current_setting('server_version_num')::int / 10000", "17")
	sourceDB := migrationValue(t, source, "SELECT current_database()")
	restoreDB := migrationValue(t, restore, "SELECT current_database()")
	user := migrationValue(t, source, "SELECT current_user")
	marketStatement(t, source, controlInsert+controlRow(1, "HALTED", "INITIALIZE", "SYSTEM", "NULL", "NULL"), true)
	commitState(t, source, "", fillWithLedger("proof-1")...)
	marketStatement(t, source, "INSERT INTO momentum.datasets VALUES ('testnet','d','bybit_v5','linear',DEFAULT)", true)
	marketStatement(t, source, `INSERT INTO momentum.candle_import_progress(environment,dataset_id,symbol,interval_code,lower_open,upper_open,next_end)
 VALUES ('testnet','d','BTCUSDT','D','2026-01-01+00','2026-01-04+00','2026-01-03 23:59:59.999+00')`, true)
	marketStatement(t, source, "CREATE TABLE public.excluded_marker(value int)", true)
	marketStatement(t, source, "CREATE SEQUENCE momentum.backup_sequence START 7", true)
	migrationValue(t, source, "SELECT nextval('momentum.backup_sequence')", "7")

	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	t.Setenv("TEST_DOCKER", docker)
	t.Setenv("TEST_CONTAINER", container)
	t.Setenv("TEST_DB", sourceDB)
	t.Setenv("TEST_USER", user)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Подменяется только маршрутизация compose exec к контейнеру теста.
	const shim = `#!/bin/sh
set -eu
[ "$1" = compose ] && [ "$2" = -f ] && [ "$4" = --env-file ] &&
  [ "$6" = exec ] && [ "$7" = -T ] && [ "$8" = postgres ] || exit 90
shift 8
exec "$TEST_DOCKER" exec -i -e "POSTGRES_DB=$TEST_DB" -e "POSTGRES_USER=$TEST_USER" "$TEST_CONTAINER" "$@"
`
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(shim), 0700); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "state.dump\n")
	script := filepath.Join("..", "..", "..", "ops", "momentum-backup.sh")
	runBackup := func(path string, success bool) {
		t.Helper()
		out, err := exec.CommandContext(t.Context(), script, path).CombinedOutput()
		if (err == nil) != success {
			t.Fatalf("результат backup: %v, %s", err, out)
		}
	}
	runBackup(output, true)
	info, err := os.Lstat(output)
	if err != nil || info.Mode().Perm() != 0600 || info.Size() == 0 {
		t.Fatalf("приватный dump: %v, %v", info, err)
	}
	runBackup(output, false)
	t.Setenv("TEST_DB", "momentum_test_missing_backup_source")
	failed := filepath.Join(dir, "failed.dump")
	runBackup(failed, false)
	if _, err := os.Lstat(failed); !os.IsNotExist(err) {
		t.Fatalf("опубликован неполный dump: %v", err)
	}
	if stages, err := filepath.Glob(filepath.Join(dir, ".momentum-backup.*")); err != nil || len(stages) != 0 {
		t.Fatalf("остаток записи: %v %v", stages, err)
	}
	in, err := os.Open(output)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	cmd := exec.CommandContext(t.Context(), docker, "exec", "-i", container, "pg_restore", "--exit-on-error",
		"--single-transaction", "--no-owner", "--no-privileges", "--username", user, "--dbname", restoreDB)
	cmd.Stdin = in
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("восстановление: %v, %s", err, out)
	}
	for query, want := range map[string]string{
		"SELECT revision||'/'||mode FROM momentum.control_revisions":                                                                        "1/HALTED",
		"SELECT intent_id||'/'||order_link_id||'/'||quantity FROM momentum.order_intents":                                                   "i1/link-1/0.01",
		"SELECT execution_id||'/'||execution_price||'/'||fee_usdt FROM momentum.fills":                                                      "proof-1/90000/0.54",
		"SELECT count(*)||'/'||sum(amount_usdt) FROM momentum.ledger_entries":                                                               "2/-900.54",
		"SELECT dataset_id||'/'||symbol||'/'||state||'/'||extract(epoch FROM next_end)::numeric(15,3) FROM momentum.candle_import_progress": "d/BTCUSDT/pending/1767484799.999",
		"SELECT nextval('momentum.backup_sequence')":                                                                                        "8",
		"SELECT to_regclass('public.excluded_marker') IS NULL":                                                                              "true",
	} {
		migrationValue(t, restore, query, want)
	}
	runSchemaSQLState(t, restore, "55000", "UPDATE momentum.fills SET execution_price=42 WHERE execution_id='proof-1'")
	migrationValue(t, restore, "SELECT count(*) FROM momentum.schema_migrations", migrationValue(t, source, "SELECT count(*) FROM momentum.schema_migrations"))
}
