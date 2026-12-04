package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// TestFundingImportCommit проверяет потерю ответа, откат и конкурирующую запись с другой ставкой.
func TestFundingImportCommit(t *testing.T) {
	db := testJournal(t)
	fresh, err := storage.OpenMomentumPostgres(t.Context(), os.Getenv("MOMENTUM_POSTGRES_DSN"))
	checkFundingTest(t, err)
	t.Cleanup(func() { _ = fresh.Close() })
	checkFundingTest(t, storage.MigrateMomentumPostgres(t.Context(), db))
	ctx := t.Context()
	epoch := time.UnixMilli(1).UTC()
	upper := epoch.Add(8 * time.Hour)
	for _, kind := range []string{"saved", "empty", "rolled-back", "different"} {
		t.Run(kind, func(t *testing.T) {
			k := storage.FundingImportWindow{Stream: storage.FundingStream{Environment: "testnet", DatasetID: "funding-" + kind, Symbol: "BTCUSDT"}, LowerTime: epoch, UpperTime: upper}
			checkFundingTest(t, storage.RegisterDataset(ctx, db, "testnet", k.Stream.DatasetID))
			checkFundingTest(t, storage.InitFundingImport(ctx, db, k))
			job, err := storage.ReadFundingImport(ctx, db, k)
			checkFundingTest(t, err)
			rate, err := model.ParseRate("-0.000000000000000123")
			checkFundingTest(t, err)
			page := model.FundingPage{Environment: "testnet", Source: "bybit_v5", Category: "linear", Endpoint: "https://api-testnet.bybit.com/v5/market/funding/history",
				Symbol: k.Stream.Symbol, StartTime: epoch, EndTime: upper, ServerTime: upper.Add(time.Minute),
				Events: []model.FundingEvent{{FundingTime: upper, Rate: rate}, {FundingTime: epoch, Rate: model.Zero()}}}
			if kind == "empty" {
				page.Events = []model.FundingEvent{}
			}
			commit := func(tx *sql.Tx) error {
				switch kind {
				case "rolled-back", "different":
					checkFundingTest(t, tx.Rollback())
					if kind == "different" {
						other := page
						other.Events = append([]model.FundingEvent(nil), page.Events...)
						other.Events[0].Rate = model.Zero()
						get := func(context.Context, string, int64, int64) (model.FundingPage, error) { return other, nil }
						_, err := importFundingPages(ctx, fresh, get, k, 1)
						checkFundingTest(t, err)
					}
				default:
					checkFundingTest(t, tx.Commit())
				}
				return errors.New("lost commit reply")
			}
			got, err := saveFundingPage(ctx, db, job, page, commit)
			if kind == "rolled-back" || kind == "different" {
				if !errors.Is(err, errFundingCommitUnknown) || got != (storage.StoredFundingImport{}) {
					t.Fatalf("got %+v err %v", got, err)
				}
			} else if err != nil || got.Revision != 1 || got.LastPageCount == nil || *got.LastPageCount != len(page.Events) {
				t.Fatalf("got %+v err %v", got, err)
			}
		})
	}
}

// checkFundingTest проверяет подготовку данных и результат операции.
func checkFundingTest(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
