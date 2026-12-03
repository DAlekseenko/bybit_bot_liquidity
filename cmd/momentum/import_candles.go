package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"time"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/history"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// runCandleImport создаёт либо возобновляет ограниченный импорт публичных OHLCV Testnet.
func runCandleImport(parent context.Context, args []string, out io.Writer, transport http.RoundTripper) error {
	opts, err := parseCandleImportOptions("import-candles", args, storage.ErrCandleArgument)
	if err != nil {
		return err
	}
	key := opts.window
	ctx, cancel := context.WithTimeout(parent, opts.timeout)
	defer cancel()
	client, err := bybit.NewClient("https://api-testnet.bybit.com", &http.Client{Transport: transport})
	if err != nil {
		return err
	}
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open candle import database", err)
	}
	defer db.Close()
	if err := storage.RegisterDataset(ctx, db, key.Stream.Environment, key.Stream.DatasetID); err != nil {
		return err
	}
	if _, err := storage.ReadDataset(ctx, db, key.Stream.Environment, key.Stream.DatasetID); err != nil {
		return err
	}
	initErr := storage.InitCandleImport(ctx, db, key)
	if initErr != nil {
		if !errors.Is(initErr, storage.ErrCandleImportNotInserted) && !errors.Is(initErr, storage.ErrCandleImportInitUnknown) {
			return initErr
		}
		if _, err := storage.ReadCandleImport(ctx, db, key); err != nil {
			return errors.Join(initErr, err)
		}
	}

	job, err := history.RunCandleImport(ctx, db, client.GetMomentumCandlePage, key, opts.maxPages)
	if err != nil {
		if errors.Is(err, history.ErrCandleImportCommitUnknown) {
			if writeErr := json.NewEncoder(out).Encode(struct {
				State string `json:"state"`
			}{"unknown"}); writeErr != nil {
				return errors.Join(err, errors.New("cannot write candle import result"))
			}
		}
		return err
	}
	report := struct {
		State    string    `json:"state"`
		Revision int64     `json:"revision"`
		NextEnd  time.Time `json:"next_end"`
		Reason   string    `json:"reason"`
	}{job.Checkpoint.State, job.Checkpoint.Revision, job.Checkpoint.NextEnd, job.Reason}
	if err := json.NewEncoder(out).Encode(report); err != nil {
		return errors.New("cannot write candle import result")
	}
	if job.Checkpoint.State == "blocked" {
		return storage.ErrCandleImportState
	}
	return nil
}
