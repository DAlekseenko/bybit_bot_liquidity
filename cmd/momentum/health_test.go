package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestHealthCLI проверяет обычную команду, границы возраста, изоляцию scope и отказ при повреждении истории схемы.
func TestHealthCLI(t *testing.T) {
	db := testJournal(t)
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	args := []string{"health", "-config", paperConfig, "-account", "paper/demo", "-dataset", "health-d", "-heartbeat-age", "2m", "-mark-age", "1h"}
	var afterSnapshot func()
	read := func(at time.Time, wantErr error) storage.HealthSnapshot {
		t.Helper()
		var output bytes.Buffer
		err := dispatch(t.Context(), args, &output, paperRuntime{now: func() time.Time {
			if afterSnapshot != nil {
				afterSnapshot()
			}
			return at
		}, transport: rejectedTransport{t}})
		if !errors.Is(err, wantErr) {
			t.Fatalf("health: got %v want %v", err, wantErr)
		}
		var result storage.HealthSnapshot
		if wantErr == nil {
			if err := json.Unmarshal(output.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
		} else if output.Len() != 0 {
			t.Fatalf("частичная диагностика: %s", output.String())
		}
		return result
	}
	read(now, storage.ErrHealth)
	var count int
	if err := db.QueryRow("SELECT count(*) FROM pg_namespace WHERE nspname='momentum'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("команда создала схему: %d %v", count, err)
	}
	if err := storage.MigrateMomentumPostgres(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	empty := read(now, nil)
	if empty.Control != "missing" || empty.ConfigMatch != nil || empty.Heartbeat.State != "missing" || len(empty.Marks) != 3 {
		t.Fatalf("пустая область: %+v", empty)
	}
	cfg, err := config.Load(paperConfig)
	if err != nil {
		t.Fatal(err)
	}
	payload, _, err := cfg.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	execSQL := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	execSQL("INSERT INTO momentum.config_snapshots(config_hash,payload) VALUES(sha256($1::bytea),$1::bytea)", payload)
	execSQL(`INSERT INTO momentum.control_revisions(environment,account_id,strategy_id,revision,mode,action,actor,reason,config_hash)
 VALUES ('paper','paper/demo','momentum-v1',1,'HALTED','INITIALIZE','SYSTEM','fixture',sha256($1::bytea))`, payload)
	execSQL(`INSERT INTO momentum.execution_owner_sessions(session_id,environment,account_id,strategy_id,host,process_id,started_at,last_seen_at)
 VALUES ('owned','paper','paper/demo','momentum-v1','local',1,$1,$1),('other','testnet','paper/demo','momentum-v1','local',2,$2,$2)`, now.Add(-2*time.Minute), now)
	execSQL(`INSERT INTO momentum.datasets VALUES ('testnet','health-d','bybit_v5','linear',DEFAULT),('mainnet','health-d','bybit_v5','linear',DEFAULT),('testnet','other','bybit_v5','linear',DEFAULT)`)
	const mark = `INSERT INTO momentum.mark_prices VALUES($1,$2,$3,'60',$4,10,10,10,10,$5)`
	execSQL(mark, "testnet", "health-d", "BTCUSDT", now.Add(-2*time.Hour), true)
	execSQL(mark, "testnet", "health-d", "BTCUSDT", now, true)
	execSQL(mark, "testnet", "health-d", "ETHUSDT", now.Add(-time.Hour), false)
	execSQL(mark, "mainnet", "health-d", "ETHUSDT", now.Add(-time.Hour), true)
	execSQL(mark, "testnet", "other", "HYPEUSDT", now.Add(-time.Hour), true)
	result := read(now, nil)
	if result.SourceEnvironment != "testnet" || result.Dataset != "health-d" || result.Control != "HALTED" || result.ConfigMatch == nil || !*result.ConfigMatch || result.Heartbeat.State != "fresh" ||
		result.Marks[0].Symbol != "BTCUSDT" || result.Marks[0].Confirmed.State != "fresh" || !result.Marks[0].Confirmed.At.Equal(now.Add(-time.Hour)) || !result.Marks[0].FutureConfirmed ||
		result.Marks[1].Confirmed.State != "missing" || result.Marks[1].Unconfirmed == nil || result.Marks[2].Confirmed.State != "missing" {
		t.Fatalf("неверный снимок: %+v", result)
	}
	later := read(now.Add(time.Microsecond), nil)
	if later.Heartbeat.State != "stale" || later.Marks[0].Confirmed.State != "stale" {
		t.Fatal("границы возраста")
	}
	afterSnapshot = func() {
		execSQL("UPDATE momentum.execution_owner_sessions SET last_seen_at=$1 WHERE session_id='owned'", now.Add(time.Minute))
	}
	if read(now, nil).Heartbeat.State != "fresh" {
		t.Fatal("heartbeat после закрепления снимка попал в текущую диагностику")
	}
	afterSnapshot = nil
	if read(now, nil).Heartbeat.State != "future" {
		t.Fatal("будущий heartbeat")
	}
	execSQL("UPDATE momentum.execution_owner_sessions SET ended_at=last_seen_at,end_reason='CLEAN_SHUTDOWN' WHERE session_id='owned'")
	if read(now, nil).Heartbeat.State != "missing" {
		t.Fatal("закрытая сессия выдана за открытую")
	}
	execSQL("INSERT INTO momentum.config_snapshots(config_hash,payload) VALUES(sha256('other'::bytea),'other'::bytea)")
	execSQL(`INSERT INTO momentum.control_revisions(environment,account_id,strategy_id,revision,mode,action,actor,reason,config_hash)
 VALUES ('paper','paper/demo','momentum-v1',2,'HALTED','HALT','SYSTEM','fixture',sha256('other'::bytea))`)
	if match := read(now, nil).ConfigMatch; match == nil || *match {
		t.Fatal("подмена конфигурации")
	}
	execSQL("UPDATE momentum.schema_migrations SET checksum=sha256('altered'::bytea) WHERE version=1")
	read(now, storage.ErrHealth)
}

// TestHealthTestnetScope проверяет закреплённый в профиле счёт Testnet без биржевых ключей.
func TestHealthTestnetScope(t *testing.T) {
	db := testJournal(t)
	if err := storage.MigrateMomentumPostgres(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	args := []string{"health", "-config", "../../configs/momentum.testnet.example.yaml", "-account", "testnet-subaccount", "-dataset", "archive", "-heartbeat-age", "1m", "-mark-age", "1h"}
	var buf bytes.Buffer
	if err := run(args, &buf, rejectedTransport{t}); err != nil {
		t.Fatal(err)
	}
	var result storage.HealthSnapshot
	if err := json.Unmarshal(buf.Bytes(), &result); err != nil || result.Mode != "testnet" || result.Account != args[4] || result.Control != "missing" {
		t.Fatalf("неверный scope: %+v %v", result, err)
	}
	args[4] = "other-scope"
	buf.Reset()
	if err := run(args, &buf, rejectedTransport{t}); !errors.Is(err, storage.ErrHealth) || buf.Len() != 0 {
		t.Fatalf("чужой счёт: %v %s", err, buf.String())
	}
}
