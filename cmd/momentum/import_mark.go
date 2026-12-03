package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"bybit_bot_liquidity/internal/exchange/bybit"
	"bybit_bot_liquidity/internal/momentum/history"
	"bybit_bot_liquidity/internal/momentum/storage"
)

type candleImportOptions struct {
	window   storage.CandleImportWindow
	maxPages int
	timeout  time.Duration
}

// parseCandleImportOptions проверяет общий формат окна свечей и бюджет до обращения к БД.
func parseCandleImportOptions(command string, args []string, invalid error) (candleImportOptions, error) {
	flags := flag.NewFlagSet(command, flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var options candleImportOptions
	key := &options.window
	key.Stream.Environment = "testnet"
	flags.StringVar(&key.Stream.DatasetID, "dataset", "", "")
	flags.StringVar(&key.Stream.Symbol, "symbol", "", "")
	flags.StringVar(&key.Stream.IntervalCode, "interval", "", "")
	start := flags.String("start", "", "")
	end := flags.String("end", "", "")
	maxPages := flags.Int("max-pages", 0, "")
	timeout := flags.Duration("timeout", 0, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *maxPages <= 0 || *timeout <= 0 {
		return candleImportOptions{}, invalid
	}
	width := time.Hour
	if key.Stream.IntervalCode == "D" {
		width = 24 * time.Hour
	} else if key.Stream.IntervalCode != "60" {
		return candleImportOptions{}, invalid
	}
	lower, e1 := time.Parse(time.RFC3339Nano, *start)
	upper, e2 := time.Parse(time.RFC3339Nano, *end)
	id := key.Stream.DatasetID
	if e1 != nil || e2 != nil || lower.Unix() < 0 || !lower.Before(upper) || !lower.Truncate(width).Equal(lower) ||
		!upper.Truncate(width).Equal(upper) || id == "" || !utf8.ValidString(id) || utf8.RuneCountInString(id) > 128 ||
		strings.Trim(id, " ") != id || strings.ContainsRune(id, 0) || !regexp.MustCompile("^[A-Z0-9]+USDT$").MatchString(key.Stream.Symbol) {
		return candleImportOptions{}, invalid
	}
	key.LowerOpen, key.UpperOpen = lower.UTC(), upper.UTC()
	options.maxPages, options.timeout = *maxPages, *timeout
	return options, nil
}

// runMarkImport запускает ограниченный импорт публичных mark prices в подготовленную локальную БД.
func runMarkImport(parent context.Context, args []string, out io.Writer, transport http.RoundTripper) error {
	opts, err := parseCandleImportOptions("import-mark", args, storage.ErrMarkPriceArgument)
	if err != nil {
		return err
	}
	key := storage.MarkImportWindow{Stream: storage.MarkPriceStream(opts.window.Stream), LowerOpen: opts.window.LowerOpen, UpperOpen: opts.window.UpperOpen}
	ctx, cancel := context.WithTimeout(parent, opts.timeout)
	defer cancel()
	client, err := bybit.NewClient("https://api-testnet.bybit.com", &http.Client{Transport: transport})
	if err != nil {
		return err
	}
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open mark import database", err)
	}
	defer db.Close()
	if err := storage.RegisterDataset(ctx, db, "testnet", key.Stream.DatasetID); err != nil {
		return err
	}
	if _, err := storage.ReadDataset(ctx, db, "testnet", key.Stream.DatasetID); err != nil {
		return err
	}
	job, err := history.RunMarkImport(ctx, db, client.GetMomentumMarkPricePage, key, opts.maxPages)
	if job.Checkpoint.State != "" {
		output := struct {
			State    string    `json:"state"`
			Revision int64     `json:"revision"`
			NextEnd  time.Time `json:"next_end"`
			Reason   string    `json:"reason"`
		}{job.Checkpoint.State, job.Checkpoint.Revision, job.Checkpoint.NextEnd, job.Reason}
		if writeErr := json.NewEncoder(out).Encode(output); writeErr != nil {
			return errors.Join(err, errors.New("cannot write mark import result"))
		}
	}
	if err == nil && job.Checkpoint.State == "blocked" {
		return storage.ErrMarkImportState
	}
	return err
}
