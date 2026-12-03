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

	"bybit_bot_liquidity/internal/momentum/storage"
)

type markHTTP func(*http.Request) (*http.Response, error)

// RoundTrip передаёт запрос имитатору публичного mark API.
func (f markHTTP) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// markArgs возвращает аргументы CLI для двух часовых свечей и лимита в одну страницу.
func markArgs() []string {
	return []string{"import-mark", "-dataset", "cli", "-symbol", "BTCUSDT", "-interval", "60", "-start", "1970-01-01T04:00:00+03:00", "-end", "1970-01-01T03:00:00Z", "-max-pages", "1", "-timeout", "30s"}
}

// TestMarkCLIInvalid проверяет, что ошибки аргументов возвращаются до открытия базы или HTTP.
func TestMarkCLIInvalid(t *testing.T) {
	t.Setenv("MOMENTUM_POSTGRES_DSN", "invalid")
	for i, v := range map[int]string{2: " bad ", 4: "btc", 6: "1", 8: "1970-01-01T01:00:00.000001Z", 10: "1970-01-01T00:00:00Z", 12: "0", 14: "0s"} {
		args := markArgs()
		args[i] = v
		if err := run(args, io.Discard, rejectedTransport{t}); !errors.Is(err, storage.ErrMarkPriceArgument) {
			t.Fatalf("%d: %v", i, err)
		}
	}
}

// TestMarkCLIFake проверяет штатный маршрут, повторный запуск с курсора и терминальный replay.
func TestMarkCLIFake(t *testing.T) {
	db := testJournal(t)
	if err := storage.MigrateMomentumPostgres(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	args := markArgs()
	calls := 0
	rt := markHTTP(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api-testnet.bybit.com" || r.URL.Path != "/v5/market/mark-price-kline" || q.Get("start") != "3600000" ||
			q.Get("symbol") != "BTCUSDT" || q.Get("category") != "linear" || q.Get("interval") != "60" || q.Get("limit") != "200" || len(r.Header.Values("X-BAPI-API-KEY")) != 0 {
			t.Fatal("unexpected public request")
		}
		end := int64(10800000-1) - int64(calls)*3600000
		if q.Get("end") != strconv.FormatInt(end, 10) {
			t.Fatal("unexpected end")
		}
		calls++
		body := fmt.Sprintf(`{"retCode":0,"time":10800000,"result":{"category":"linear","symbol":"BTCUSDT","list":[["%d","2","2","2","2"]]}}`, end+1-3600000)
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	for i, state := range []string{"progress", "complete", "complete"} {
		var out bytes.Buffer
		err := run(args, &out, rt)
		var got struct {
			State, Reason string
			Revision      int64
			NextEnd       time.Time `json:"next_end"`
		}
		if err != nil || json.Unmarshal(out.Bytes(), &got) != nil || got.State != state || got.Reason != "" || got.Revision != int64(min(i+1, 2)) || got.NextEnd.UnixMilli() != 10800000-1-3600000*got.Revision || calls != min(i+1, 2) {
			t.Fatalf("run %d: %s %v", i, out.String(), err)
		}
	}
}
