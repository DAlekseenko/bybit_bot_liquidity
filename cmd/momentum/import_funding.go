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
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// runFundingImport принимает окно событий, возобновляет импорт и выводит наблюдаемый результат.
func runFundingImport(parent context.Context, args []string, out io.Writer, transport http.RoundTripper) error {
	flags := flag.NewFlagSet("import-funding", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var k storage.FundingImportWindow
	k.Stream.Environment = "testnet"
	flags.StringVar(&k.Stream.DatasetID, "dataset", "", "")
	flags.StringVar(&k.Stream.Symbol, "symbol", "", "")
	start, end := flags.String("start", "", ""), flags.String("end", "", "")
	limit, timeout := flags.Int("max-pages", 0, ""), flags.Duration("timeout", 0, "")
	if flags.Parse(args) != nil || flags.NArg() != 0 || *limit <= 0 || *timeout <= 0 {
		return storage.ErrFundingArgument
	}
	lower, e1 := time.Parse(time.RFC3339Nano, *start)
	upper, e2 := time.Parse(time.RFC3339Nano, *end)
	id := k.Stream.DatasetID
	if e1 != nil || e2 != nil || lower.Unix() < 0 || upper.UnixMilli() <= 0 || upper.Before(lower) ||
		lower.Nanosecond()%1e6 != 0 || upper.Nanosecond()%1e6 != 0 || id == "" || !utf8.ValidString(id) ||
		utf8.RuneCountInString(id) > 128 || strings.Trim(id, " ") != id || strings.ContainsRune(id, 0) || !regexp.MustCompile("^[A-Z0-9]+USDT$").MatchString(k.Stream.Symbol) {
		return storage.ErrFundingArgument
	}
	k.LowerTime, k.UpperTime = lower.UTC(), upper.UTC()
	ctx, cancel := context.WithTimeout(parent, *timeout)
	defer cancel()
	client, err := bybit.NewClient("https://api-testnet.bybit.com", &http.Client{Transport: transport})
	if err != nil {
		return err
	}
	db, err := storage.OpenMomentumPostgres(ctx, os.Getenv("MOMENTUM_POSTGRES_DSN"))
	if err != nil {
		return safeJournalError(ctx, "cannot open funding import database", err)
	}
	defer db.Close()
	if err := storage.RegisterDataset(ctx, db, k.Stream.Environment, k.Stream.DatasetID); err != nil {
		return err
	}
	if _, err := storage.ReadDataset(ctx, db, k.Stream.Environment, k.Stream.DatasetID); err != nil {
		return err
	}
	job, err := history.RunFundingImport(ctx, db, client.GetMomentumFundingPage, k, *limit)
	return writeFundingResult(out, job, err)
}

// writeFundingResult отделяет наблюдение страницы, неизвестный COMMIT и покрытие всей истории.
func writeFundingResult(out io.Writer, job storage.StoredFundingImport, err error) error {
	result := struct {
		Action         model.FundingPageAction `json:"action"`
		Revision       *int64                  `json:"revision,omitempty"`
		NextEnd        *time.Time              `json:"next_end"`
		LastRequestEnd *time.Time              `json:"last_request_end,omitempty"`
		LastPageOldest *time.Time              `json:"last_page_oldest,omitempty"`
		LastPageCount  *int                    `json:"last_page_count,omitempty"`
		LastServerTime *time.Time              `json:"last_server_time,omitempty"`
		Coverage       string                  `json:"coverage"`
	}{Action: job.Action, Coverage: "unknown"}
	switch {
	case errors.Is(err, history.ErrFundingCommitUnknown):
		result.Action = "unknown"
	case job.Action != "":
		result.Revision, result.NextEnd, result.LastRequestEnd = &job.Revision, job.NextEnd, job.LastRequestEnd
		result.LastPageCount, result.LastPageOldest, result.LastServerTime = job.LastPageCount, job.LastPageOldest, job.LastServerTime
	default:
		return err
	}
	if writeErr := json.NewEncoder(out).Encode(result); writeErr != nil {
		return errors.Join(err, errors.New("cannot write funding import result"))
	}
	return err
}
