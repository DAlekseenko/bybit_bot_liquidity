package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// runHealth читает локальную диагностику без миграций, регистрации процесса и сетевых вызовов к бирже.
func runHealth(ctx context.Context, args []string, out io.Writer, now func() time.Time) error {
	flags := flag.NewFlagSet("health", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("config", "", "")
	var req storage.HealthRequest
	flags.StringVar(&req.Account, "account", "", "")
	flags.StringVar(&req.Dataset, "dataset", "", "")
	flags.DurationVar(&req.MaxHeartbeatAge, "heartbeat-age", 0, "")
	flags.DurationVar(&req.MaxMarkAge, "mark-age", 0, "")
	timeout := flags.Duration("timeout", 10*time.Second, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *path == "" || req.Account == "" || req.Dataset == "" || req.MaxHeartbeatAge <= 0 || req.MaxMarkAge <= 0 || *timeout <= 0 {
		return errors.New("invalid health arguments")
	}
	cfg, err := config.Load(*path)
	if err != nil {
		return errors.New("invalid health configuration")
	}
	req.Config, req.Now = cfg, now
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open local health database", err)
	}
	defer db.Close()
	result, err := storage.ReadHealth(ctx, db, req)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(out).Encode(result); err != nil {
		return errors.New("cannot write health result")
	}
	return nil
}
