package history

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"testing/fstest"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// loadFreezeTest открывает замороженный результат существующим загрузчиком бэктеста.
func loadFreezeTest(t *testing.T, bundle FrozenHistory, src data.ManifestSource) backtest.FrozenDataset {
	t.Helper()
	files := fstest.MapFS{"manifest.json": &fstest.MapFile{Data: bundle.Manifest}}
	for hash, raw := range bundle.Objects {
		files["objects/"+hash+".bin"] = &fstest.MapFile{Data: raw}
	}
	got, err := backtest.LoadFrozenDataset(t.Context(), files, data.ManifestSelector{Environment: src.Environment, DatasetID: src.DatasetID, SHA256: bundle.SHA256})
	candleImportTestOK(t, err)
	return got
}

// TestFreezeHistorySnapshot сверяет настоящий снимок, 201 событие на границах и неизменность прежних байтов.
func TestFreezeHistorySnapshot(t *testing.T) {
	db, other := candleImportTestDB(t)
	ctx := t.Context()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	req := FreezeRequest{Source: data.ManifestSource{Environment: "testnet", DatasetID: "freeze", Source: "bybit_v5", Category: "linear"},
		Range: data.ManifestRange{Start: start, End: start.Add(48 * time.Hour)}, LoadedAt: start.Add(49 * time.Hour),
		Symbols: []string{"HYPEUSDT", "ETHUSDT", "BTCUSDT"}, AssumptionsFormat: "model/fixture-v1", Assumptions: []byte("fixture assumptions"),
		ExpectedFunding: map[string][]time.Time{"BTCUSDT": {start, start.Add(time.Hour)}}}
	candleImportTestOK(t, storage.RegisterDataset(ctx, db, "testnet", "freeze"))
	candleImportTestOK(t, storage.RegisterDataset(ctx, db, "mainnet", "freeze"))
	_, err := other.Exec(`INSERT INTO momentum.funding SELECT 'testnet','freeze','BTCUSDT',$1::timestamptz+i*INTERVAL '1 millisecond',0 FROM generate_series(200,0,-1) i`, start)
	candleImportTestOK(t, err)
	_, err = other.Exec(`INSERT INTO momentum.funding VALUES ('testnet','freeze','BTCUSDT',$1,0),('mainnet','freeze','BTCUSDT',$2,0)`, req.Range.End, start.Add(time.Hour))
	candleImportTestOK(t, err)
	_, err = other.Exec(`INSERT INTO momentum.candles SELECT 'testnet','freeze','BTCUSDT','D',$1::timestamptz+i*INTERVAL '1 day',1,2,1,2,3,true FROM generate_series(1,0,-1) i`, start)
	candleImportTestOK(t, err)
	_, err = other.Exec(`INSERT INTO momentum.mark_prices VALUES ('testnet','freeze','BTCUSDT','D',$1,1,2,1,2,false),('testnet','freeze','ETHUSDT','D',$2,1,2,1,2,true)`, start, start.Add(24*time.Hour))
	candleImportTestOK(t, err)
	initial, err := FreezeHistory(ctx, db, req)
	candleImportTestOK(t, err)
	got := loadFreezeTest(t, initial, req.Source)
	if len(got.Manifest.Streams) != 15 {
		t.Fatal(len(got.Manifest.Streams))
	}
	var evidence struct {
		Streams []struct {
			Kind, Symbol, Status string
			Interval             string `json:"interval_code"`
			Comparison           *struct {
				Missing []int64 `json:"missing_times_ms"`
			} `json:"funding_comparison"`
		}
	}
	candleImportTestOK(t, json.Unmarshal(got.Artifacts[got.Manifest.MarginEvidence.SHA256], &evidence))
	status := map[string]string{}
	for _, s := range evidence.Streams {
		status[s.Symbol+"/"+s.Kind+s.Interval] = s.Status
		if s.Symbol == "BTCUSDT" && s.Kind == "funding" && (s.Comparison == nil || len(s.Comparison.Missing) != 1 || s.Comparison.Missing[0] != start.Add(time.Hour).UnixMilli()) {
			t.Fatalf("comparison=%+v", s.Comparison)
		}
	}
	for key, want := range map[string]string{"BTCUSDT/tradeD": "covered", "BTCUSDT/markD": "unconfirmed", "ETHUSDT/markD": "short_prefix", "HYPEUSDT/trade60": "empty", "BTCUSDT/funding": "compared", "ETHUSDT/funding": "unknown"} {
		if status[key] != want {
			t.Fatalf("%s: %s", key, status[key])
		}
	}
	for _, s := range got.Manifest.Streams {
		if s.Symbol == "BTCUSDT" && s.Kind == "mark" && s.IntervalCode == "D" {
			content, err := data.DecodeMarkPriceContent(got.Artifacts[s.Content.SHA256])
			if err != nil || len(content.Rows) != 0 {
				t.Fatalf("неподтверждённый mark в содержимом: %v, строк %d", err, len(content.Rows))
			}
		}
		if s.Symbol == "BTCUSDT" && s.Kind == "funding" {
			content, err := data.DecodeFundingContent(got.Artifacts[s.Content.SHA256])
			if err != nil || len(content.Events) != 201 || !content.Events[0].FundingTime.Equal(start) || !content.Events[200].FundingTime.Equal(start.Add(200*time.Millisecond)) {
				t.Fatal("funding window", err, len(content.Events))
			}
		}
	}
	_, err = other.Exec(`DELETE FROM momentum.funding WHERE environment='testnet' AND dataset_id='freeze' AND symbol='BTCUSDT'`)
	candleImportTestOK(t, err)
	_, err = other.Exec(`INSERT INTO momentum.funding SELECT 'testnet','freeze','BTCUSDT',$1::timestamptz+i*INTERVAL '1 millisecond',0 FROM generate_series(0,200) i`, start)
	candleImportTestOK(t, err)
	req.Symbols = []string{"BTCUSDT", "HYPEUSDT", "ETHUSDT"}
	repeated, err := FreezeHistory(ctx, db, req)
	if err != nil || initial.SHA256 != repeated.SHA256 || !bytes.Equal(initial.Manifest, repeated.Manifest) || !reflect.DeepEqual(initial.Objects, repeated.Objects) {
		t.Fatal("repeat", err)
	}
	_, err = other.Exec(`INSERT INTO momentum.funding VALUES ('testnet','freeze','BTCUSDT',$1,0)`, start.Add(time.Hour))
	candleImportTestOK(t, err)
	later, err := FreezeHistory(ctx, db, req)
	if err != nil || later.SHA256 == initial.SHA256 {
		t.Fatal("later snapshot", err)
	}
	loadFreezeTest(t, initial, req.Source)
	req.ExpectedFunding["FOREIGNUSDT"] = []time.Time{start}
	bad, err := FreezeHistory(ctx, db, req)
	if !errors.Is(err, ErrHistoryCaptureArgument) || bad.Manifest != nil {
		t.Fatalf("foreign schedule: %v", err)
	}
}
