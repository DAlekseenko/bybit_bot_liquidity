package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/history"
	"bybit_bot_liquidity/internal/momentum/storage"
)

// fundingArgs задаёт включительное окно без фиксированного интервала событий.
func fundingArgs() []string {
	return []string{"import-funding", "-dataset", "fund-cli", "-symbol", "BTCUSDT", "-start", "1970-01-01T00:00:00.001Z", "-end", "1970-01-01T00:00:06Z", "-max-pages", "1", "-timeout", "30s"}
}

// TestFundingCLIInvalid отклоняет некорректный запрос до любых внешних операций.
func TestFundingCLIInvalid(t *testing.T) {
	for i, v := range map[int]string{2: "a ", 4: "btc", 6: "1970-01-01T00:00:00.000001Z", 8: "1970-01-01T00:00:00Z", 10: "0", 12: "0s"} {
		args := fundingArgs()
		args[i] = v
		if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, storage.ErrFundingArgument) {
			t.Fatalf("%d: %v", i, err)
		}
	}
	var buf bytes.Buffer
	if err := writeFundingResult(&buf, storage.StoredFundingImport{}, history.ErrFundingCommitUnknown); !errors.Is(err, history.ErrFundingCommitUnknown) || !strings.Contains(buf.String(), `"action":"unknown"`) || strings.Contains(buf.String(), `"revision"`) {
		t.Fatalf("%s %v", buf.String(), err)
	}
}

// TestFundingCLIResume проверяет перезапуск после сбоя HTTP, нерегулярный интервал, нулевую ставку и пустой ответ.
func TestFundingCLIResume(t *testing.T) {
	db := testJournal(t)
	if err := storage.MigrateMomentumPostgres(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	args := fundingArgs()
	ends := []int{6000, 3000, 3000}
	calls := 0
	rt := markHTTP(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if calls >= len(ends) || q.Get("endTime") != strconv.Itoa(ends[calls]) || q.Get("startTime") != "1" || q.Get("symbol") != "BTCUSDT" || q.Get("category") != "linear" || q.Get("limit") != "200" ||
			r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api-testnet.bybit.com" || r.URL.Path != "/v5/market/funding/history" || r.Header.Get("X-BAPI-API-KEY") != "" {
			t.Fatalf("unexpected request %s", r.URL)
		}
		calls++
		if calls == 2 {
			return nil, errors.New("unavailable")
		}
		list := "[]"
		if calls == 1 {
			list = `[{"symbol":"BTCUSDT","fundingRate":"0","fundingRateTimestamp":"6000"},{"symbol":"BTCUSDT","fundingRate":"-0.00000123","fundingRateTimestamp":"3001"}]`
		}
		body := fmt.Sprintf(`{"retCode":0,"time":7000,"result":{"category":"linear","list":%s}}`, list)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for i, action := range []string{"continue", "continue", "empty", "empty"} {
		var out bytes.Buffer
		err := run(args, &out, rt)
		var got struct {
			Action, Coverage string
			Revision         int
			Count            *int `json:"last_page_count"`
		}
		if (err != nil) != (i == 1) || json.Unmarshal(out.Bytes(), &got) != nil || got.Action != action || got.Coverage != "unknown" || got.Revision != []int{1, 1, 2, 2}[i] || got.Count == nil || *got.Count != []int{2, 2, 0, 0}[i] {
			t.Fatalf("%d: %s %v", i, out.Bytes(), err)
		}
	}
	key := storage.FundingStream{Environment: "testnet", DatasetID: "fund-cli", Symbol: "BTCUSDT"}
	rows, err := storage.ReadFundingRange(t.Context(), db, key, time.UnixMilli(1), time.UnixMilli(6000), 2)
	if err != nil || len(rows) != 2 || rows[1].FundingTime.UnixMilli() != 6000 || calls != 3 {
		t.Fatalf("events=%v calls=%d err=%v", rows, calls, err)
	}
	if rate, err := rows[1].Rate.WireDecimal(); err != nil || rate != "0" {
		t.Fatalf("zero event rate=%s err=%v", rate, err)
	}
}
