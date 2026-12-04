package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"slices"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/history"
)

// readFundingSchedule читает явные пары символа и момента, сохраняя порядок внутри ряда.
func readFundingSchedule(path string, req history.FreezeRequest) (map[string][]time.Time, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, history.ErrHistoryCaptureArgument
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, history.ErrHistoryCaptureArgument
	}
	defer file.Close()
	reader := csv.NewReader(file)
	reader.FieldsPerRecord = 2
	result := make(map[string][]time.Time)
	for {
		fields, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || !slices.Contains(req.Symbols, fields[0]) {
			return nil, history.ErrHistoryCaptureArgument
		}
		t, err := time.Parse(time.RFC3339Nano, fields[1])
		previous := result[fields[0]]
		if err != nil || t.Nanosecond()%1e6 != 0 || t.Before(req.Range.Start) || !t.Before(req.Range.End) || len(previous) > 0 && !t.After(previous[len(previous)-1]) {
			return nil, history.ErrHistoryCaptureArgument
		}
		result[fields[0]] = append(previous, t.UTC())
	}
	if len(result) == 0 {
		return nil, history.ErrHistoryCaptureArgument
	}
	return result, nil
}

// runFrozenFundingCoverage загружает закреплённый архив и выводит подтверждённые отклонения по символам.
func runFrozenFundingCoverage(ctx context.Context, args []string, out io.Writer) error {
	flags := flag.NewFlagSet("funding-coverage", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	path := flags.String("input", "", "")
	var selector data.ManifestSelector
	flags.StringVar(&selector.Environment, "environment", "", "")
	flags.StringVar(&selector.DatasetID, "dataset", "", "")
	flags.StringVar(&selector.SHA256, "sha256", "", "")
	if ctx == nil || out == nil || flags.Parse(args) != nil || flags.NArg() != 0 || *path == "" || selector.Environment == "" || selector.DatasetID == "" || selector.SHA256 == "" {
		return history.ErrHistoryCaptureArgument
	}
	bundle, err := backtest.LoadFrozenDataset(ctx, os.DirFS(*path), selector)
	if err != nil {
		return err
	}
	rows, err := data.ReadFundingEvidence(bundle.Manifest, bundle.Artifacts)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		SHA     string                    `json:"manifest_sha256"`
		Streams []data.FundingEvidenceRow `json:"streams"`
	}{selector.SHA256, rows})
}
