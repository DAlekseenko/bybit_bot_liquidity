package history

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// markWindow создаёт тестовое окно с отдельным идентификатором датасета.
func markWindow(id, interval string, lower time.Time, width time.Duration) storage.MarkImportWindow {
	return storage.MarkImportWindow{
		Stream:    storage.MarkPriceStream{Environment: "testnet", DatasetID: id, Symbol: "HYPEUSDT", IntervalCode: interval},
		LowerOpen: lower, UpperOpen: lower.Add(3 * width),
	}
}

// markPage возвращает подтверждаемые точные цены для одной строки запрошенного окна.
func markPage(t *testing.T, key storage.MarkImportWindow, width time.Duration) MarkImportPageSource {
	t.Helper()
	price, err := model.ParsePrice("9007199254740993.123456789")
	candleImportTestOK(t, err)
	return func(ctx context.Context, symbol, interval string, start, end int64) (model.MarkPricePage, error) {
		if ctx.Err() != nil || symbol != key.Stream.Symbol || interval != key.Stream.IntervalCode || start != key.LowerOpen.UnixMilli() {
			t.Fatal("unexpected request")
		}
		e := time.UnixMilli(end).UTC()
		row := model.MarkPriceCandle{OpenTime: e.Add(time.Millisecond - width), Open: price, High: price, Low: price, Close: price, Confirmed: true}
		return model.MarkPricePage{Environment: "testnet", Source: "bybit_v5", Category: "linear", Endpoint: "https://api-testnet.bybit.com/v5/market/mark-price-kline",
			Symbol: symbol, IntervalCode: interval, StartTime: key.LowerOpen, EndTime: e, ServerTime: key.UpperOpen, Candles: []model.MarkPriceCandle{row}}, nil
	}
}

// TestMarkImportRestart проверяет две длительности, лимит, ошибку источника, продолжение и replay терминального задания.
func TestMarkImportRestart(t *testing.T) {
	db, fresh := candleImportTestDB(t)
	ctx := t.Context()
	for interval, width := range map[string]time.Duration{"D": 24 * time.Hour, "60": time.Hour} {
		key := markWindow(interval, interval, time.Unix(86400, 0).UTC(), width)
		page := markPage(t, key, width)
		if _, err := RunMarkImport(ctx, db, page, key, 1); !errors.Is(err, storage.ErrMarkImportMissing) {
			t.Fatalf("missing dataset: %v", err)
		}
		candleImportTestOK(t, storage.RegisterDataset(ctx, db, "testnet", interval))
		job, err := RunMarkImport(ctx, db, page, key, 1)
		candleImportTestOK(t, err)
		if job.Checkpoint.State != "progress" || job.Checkpoint.Revision != 1 {
			t.Fatal(job)
		}
		fail := func(context.Context, string, string, int64, int64) (model.MarkPricePage, error) {
			return model.MarkPricePage{}, errors.New(candleImportTestMarker)
		}
		got, err := RunMarkImport(ctx, fresh, fail, key, 5)
		if !errors.Is(err, ErrMarkImportFetch) || got.Checkpoint != job.Checkpoint || err.Error() != ErrMarkImportFetch.Error() {
			t.Fatalf("read after fetch error: %+v %v", got, err)
		}
		got, err = RunMarkImport(ctx, fresh, page, key, 5)
		candleImportTestOK(t, err)
		if got.Checkpoint.State != "complete" || got.Checkpoint.Revision != 3 || !got.Checkpoint.NextEnd.Equal(key.LowerOpen.Add(-time.Millisecond)) {
			t.Fatal(got)
		}
		again, err := RunMarkImport(ctx, db, fail, key, 5)
		candleImportTestOK(t, err)
		rows, err := storage.ReadMarkPriceRange(ctx, fresh, storage.CandleStream(key.Stream), key.LowerOpen, key.UpperOpen, 3)
		candleImportTestOK(t, err)
		// Перекрывающиеся окна повторяют те же неизменяемые цены.
		overlap := key
		overlap.LowerOpen = overlap.LowerOpen.Add(width)
		_, err = RunMarkImport(ctx, fresh, markPage(t, overlap, width), overlap, 2)
		candleImportTestOK(t, err)
		overlap.LowerOpen = overlap.LowerOpen.Add(width)
		base := markPage(t, overlap, width)
		conflict := func(c context.Context, s, i string, a, b int64) (model.MarkPricePage, error) {
			p, err := base(c, s, i, a, b)
			p.Candles[0].High, _ = model.ParsePrice("9999999999999999")
			return p, err
		}
		if _, err := RunMarkImport(ctx, fresh, conflict, overlap, 1); !errors.Is(err, storage.ErrMarkPriceConflict) {
			t.Fatalf("conflicting immutable price: %v", err)
		}
		saved, err := storage.ReadMarkImport(ctx, db, overlap)
		candleImportTestOK(t, err)
		if saved.Checkpoint.Revision != 0 || saved.Checkpoint.State != "pending" {
			t.Fatal("cursor advanced on conflict")
		}
		if len(rows) != 3 || again.Checkpoint != got.Checkpoint {
			t.Fatal("incorrect replay")
		}
	}
}

// TestMarkImportBoundaries проверяет блокирующие состояния, ошибочное происхождение, отмену и эпохальную границу.
func TestMarkImportBoundaries(t *testing.T) {
	db, fresh := candleImportTestDB(t)
	ctx := t.Context()
	for _, kind := range []string{"gap", "empty", "unconfirmed", "source_boundary", "symbol", "bounds", "environment", "cancel"} {
		key := markWindow(kind, "60", time.Unix(3600, 0).UTC(), time.Hour)
		if kind == "source_boundary" {
			key = markWindow(kind, "60", time.Unix(0, 0).UTC(), time.Hour)
		}
		candleImportTestOK(t, storage.RegisterDataset(ctx, db, "testnet", kind))
		parent, cancel := context.WithCancel(ctx)
		base := markPage(t, key, time.Hour)
		src := func(c context.Context, s, i string, a, b int64) (model.MarkPricePage, error) {
			p, err := base(c, s, i, a, b)
			switch kind {
			case "gap":
				p.Candles[0].OpenTime = p.Candles[0].OpenTime.Add(-time.Hour)
			case "empty":
				p.Candles = []model.MarkPriceCandle{}
			case "unconfirmed":
				p.ServerTime = p.Candles[0].OpenTime
				p.Candles[0].Confirmed = false
			case "source_boundary":
				t.Fatal("HTTP at epoch")
			case "symbol":
				p.Symbol = "OTHERUSDT"
			case "bounds":
				p.EndTime = p.StartTime
			case "environment":
				p.Environment = "mainnet"
			case "cancel":
				cancel()
			}
			return p, err
		}
		got, err := RunMarkImport(parent, db, src, key, 5)
		cancel()
		saved, readErr := storage.ReadMarkImport(ctx, fresh, key)
		candleImportTestOK(t, readErr)
		switch kind {
		case "symbol", "bounds", "environment", "cancel":
			want := storage.ErrMarkPriceArgument
			if kind == "cancel" {
				want = context.Canceled
			}
			if !errors.Is(err, want) || saved.Checkpoint.State != "pending" || saved.Checkpoint.Revision != 0 {
				t.Fatalf("%s: %+v %v", kind, saved, err)
			}
		default:
			if err != nil || got.Checkpoint != saved.Checkpoint || saved.Checkpoint.State != "blocked" || saved.Reason != kind {
				t.Fatalf("%s: %+v %v", kind, saved, err)
			}
		}
	}
}

// TestMarkImportCommit сравнивает журнал и цены при rollback, потере ответа либо конкурирующей записи.
func TestMarkImportCommit(t *testing.T) {
	db, fresh := candleImportTestDB(t)
	ctx := t.Context()
	for _, kind := range []string{"lost", "deferred", "different", "blocked", "cancel"} {
		key := markWindow(kind, "D", time.Unix(86400, 0).UTC(), 24*time.Hour)
		candleImportTestOK(t, storage.RegisterDataset(ctx, db, "testnet", kind))
		candleImportTestOK(t, storage.InitMarkImport(ctx, db, key))
		before, err := storage.ReadMarkImport(ctx, db, key)
		candleImportTestOK(t, err)
		base := markPage(t, key, 24*time.Hour)
		src := func(c context.Context, s, i string, a, b int64) (model.MarkPricePage, error) {
			p, err := base(c, s, i, a, b)
			if kind == "blocked" {
				p.Candles = []model.MarkPriceCandle{}
			} else {
				second := p.Candles[0]
				second.OpenTime = second.OpenTime.Add(-24 * time.Hour)
				p.Candles = append(p.Candles, second)
			}
			return p, err
		}
		parent, cancel := context.WithCancel(ctx)
		commit := func(tx *sql.Tx) error {
			switch kind {
			case "deferred":
				_, err := tx.ExecContext(ctx, "CREATE TEMP TABLE test_deferred (id int UNIQUE DEFERRABLE INITIALLY DEFERRED); INSERT INTO test_deferred VALUES (1),(1)")
				candleImportTestOK(t, err)
				if err := tx.Commit(); err == nil {
					t.Fatal("expected failed commit")
				}
			case "different":
				candleImportTestOK(t, tx.Rollback())
				other := func(c context.Context, s, i string, a, b int64) (model.MarkPricePage, error) {
					p, err := src(c, s, i, a, b)
					p.Candles[1].High, _ = model.ParsePrice("9907199254740993.4")
					return p, err
				}
				_, err := RunMarkImport(ctx, fresh, other, key, 1)
				candleImportTestOK(t, err)
			default:
				candleImportTestOK(t, tx.Commit())
				if kind == "cancel" {
					cancel()
				}
			}
			return errors.New("lost acknowledgement")
		}
		got, err := stepMarkImport(parent, db, src, before, commit)
		cancel()
		saved, readErr := storage.ReadMarkImport(ctx, fresh, key)
		candleImportTestOK(t, readErr)
		if kind == "lost" || kind == "blocked" {
			if err != nil || got.Checkpoint != saved.Checkpoint || got.Checkpoint.Revision != 1 {
				t.Fatalf("%s: %+v %v", kind, got, err)
			}
		} else if !errors.Is(err, ErrMarkImportCommitUnknown) || got != (storage.StoredMarkImport{}) || (kind == "deferred" && saved.Checkpoint != before.Checkpoint) {
			t.Fatalf("%s: %+v %+v %v", kind, got, saved, err)
		}
		if kind == "deferred" {
			rows, err := storage.ReadMarkPriceRange(ctx, fresh, storage.CandleStream(key.Stream), key.LowerOpen, key.UpperOpen, 3)
			if err != nil || len(rows) != 0 {
				t.Fatalf("rollback: %+v %v", rows, err)
			}
		}
	}
}
