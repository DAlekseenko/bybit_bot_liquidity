package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/history"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// runFreezeDataset публикует локальный снимок исторических данных и выводит его проверенный SHA.
func runFreezeDataset(parent context.Context, args []string, out io.Writer) error {
	if len(args) > 0 && args[0] == "funding-coverage" {
		return runFrozenFundingCoverage(parent, args[1:], out)
	}
	flags := flag.NewFlagSet("freeze-dataset", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	req := history.FreezeRequest{Source: data.ManifestSource{Source: "bybit_v5", Category: "linear"}}
	flags.StringVar(&req.Source.Environment, "environment", "", "")
	flags.StringVar(&req.Source.DatasetID, "dataset", "", "")
	schedule := flags.String("funding-schedule", "", "")
	symbols := flags.String("symbols", "", "")
	start, end := flags.String("start", "", ""), flags.String("end", "", "")
	loaded := flags.String("loaded-at", "", "")
	assumptions := flags.String("assumptions", "", "")
	flags.StringVar(&req.AssumptionsFormat, "assumptions-format", "", "")
	output := flags.String("output", "", "")
	timeout := flags.Duration("timeout", 0, "")
	if parent == nil || out == nil || flags.Parse(args) != nil || flags.NArg() != 0 || *timeout <= 0 || *output == "" || *assumptions == "" ||
		req.Source.DatasetID == "" || req.AssumptionsFormat == "" || req.Source.Environment != "testnet" && req.Source.Environment != "mainnet" {
		return history.ErrHistoryCaptureArgument
	}
	keys, err := config.CanonicalSymbols(strings.Split(*symbols, ","))
	if err != nil {
		return history.ErrHistoryCaptureArgument
	}
	req.Symbols = keys
	dates := []struct {
		raw    string
		target *time.Time
	}{{*start, &req.Range.Start}, {*end, &req.Range.End}, {*loaded, &req.LoadedAt}}
	for _, date := range dates {
		t, err := time.Parse(time.RFC3339Nano, date.raw)
		if err != nil || t.Unix() < 0 || t.Nanosecond()%1e6 != 0 {
			return history.ErrHistoryCaptureArgument
		}
		*date.target = t.UTC()
	}
	if !req.Range.Start.Before(req.Range.End) || !req.Range.Start.Truncate(24*time.Hour).Equal(req.Range.Start) || !req.Range.End.Truncate(24*time.Hour).Equal(req.Range.End) {
		return history.ErrHistoryCaptureArgument
	}
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	info, err := os.Lstat(*assumptions)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return errors.New("invalid local model assumptions file")
	}
	req.Assumptions, err = os.ReadFile(*assumptions)
	if err != nil {
		return errors.New("cannot read local model assumptions")
	}
	if *schedule != "" {
		req.ExpectedFunding, err = readFundingSchedule(*schedule, req)
		if err != nil {
			return err
		}
	}
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open freeze database", err)
	}
	defer db.Close()
	bundle, err := history.FreezeHistory(ctx, db, req)
	if err != nil {
		return err
	}
	if err := history.WriteFrozenHistory(ctx, *output, bundle); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, bundle.SHA256); err != nil {
		return errors.New("cannot write frozen dataset identity")
	}
	return nil
}
