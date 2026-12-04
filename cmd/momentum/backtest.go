package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/model"
)

// runBacktest проверяет входы и каждый раз вычисляет полный offline результат.
func runBacktest(ctx context.Context, args []string, stdout io.Writer) error {
	if ctx == nil || stdout == nil {
		return errors.New("invalid backtest invocation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	flags := flag.NewFlagSet("backtest", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	study := len(args) > 0 && args[0] == "risk"
	var threshold string
	if study {
		args = args[1:]
		flags.StringVar(&threshold, "stop-equity-usdt", "", "")
	}
	configPath := flags.String("config", "", "")
	datasetPath := flags.String("dataset", "", "")
	modelPath := flags.String("model", "", "")
	startText := flags.String("start", "", "")
	endText := flags.String("end", "", "")
	output := flags.String("output", "", "")
	approval := flags.String("approval", "", "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *configPath == "" || *datasetPath == "" || *modelPath == "" {
		return errors.New("invalid backtest arguments")
	}
	if study && (threshold == "" || *output != "" || *approval != "") || !study && (*output == "" || *approval == "") {
		return errors.New("invalid backtest arguments")
	}
	var limit model.Decimal
	if study {
		value, err := model.ParseAmount(threshold)
		if err != nil {
			return errors.New("invalid simulation equity threshold")
		}
		limit = value
	}
	start, err := time.Parse(time.RFC3339Nano, *startText)
	if err != nil {
		return errors.New("invalid backtest range")
	}
	end, err := time.Parse(time.RFC3339Nano, *endText)
	if err != nil || !start.Before(end) {
		return errors.New("invalid backtest range")
	}
	cfg, err := config.Load(*configPath)
	if err != nil || cfg.Values().Mode != "backtest" {
		return errors.New("invalid backtest config")
	}
	source := cfg.Values().DataSource
	dataset, err := backtest.LoadFrozenDataset(ctx, os.DirFS(*datasetPath), data.ManifestSelector{Environment: source.Environment, DatasetID: source.DatasetID, SHA256: source.ManifestSHA256})
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	simulation, err := readBacktestModel(*modelPath, cfg, dataset.Manifest)
	if err != nil {
		return err
	}
	input := backtest.BaselineReplayInput{Config: cfg, Model: simulation, Dataset: dataset, Start: start, End: end}
	if study {
		report, err := backtest.ReplayRiskStudy(ctx, input, limit)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(report)
	}
	result, err := backtest.ReplayBaseline(ctx, input)
	if err != nil {
		return err
	}
	bundle, err := backtest.BuildReplayBundle(input, result, *approval)
	if err != nil {
		return err
	}
	if err := backtest.WriteReplayBundle(ctx, *output, bundle); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(stdout, result.Identity.RunID); err != nil {
		return errors.New("cannot write backtest result")
	}
	return nil
}
