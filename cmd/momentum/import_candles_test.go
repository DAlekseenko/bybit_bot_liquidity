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

// candleCLIArgs задаёт две полные свечи выбранной длительности.
func candleCLIArgs(interval, dataset string) ([]string, int64) {
	width := time.Hour
	if interval == "D" {
		width *= 24
	}
	start := time.Unix(0, 0).UTC().Add(width)
	return []string{"import-candles", "-dataset", dataset, "-symbol", "BTCUSDT", "-interval", interval, "-start", start.Format(time.RFC3339), "-end", start.Add(2 * width).Format(time.RFC3339), "-max-pages", "1", "-timeout", "30s"}, width.Milliseconds()
}

// candleCLIPage сверяет маршрут, включительные границы и отсутствие биржевой подписи.
func candleCLIPage(t *testing.T, interval string, width, end, observed int64, rows string) markHTTP {
	t.Helper()
	return func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query()
		if r.Method != "GET" || r.URL.Scheme != "https" || r.URL.Host != "api-testnet.bybit.com" || r.URL.Path != "/v5/market/kline" || q.Get("category") != "linear" || q.Get("limit") != "200" || q.Get("interval") != interval || q.Get("symbol") != "BTCUSDT" || q.Get("start") != strconv.FormatInt(width-1, 10) || q.Get("end") != strconv.FormatInt(end, 10) {
			t.Fatalf("unexpected public request: %s", r.URL)
		}
		for key := range r.Header {
			if strings.HasPrefix(strings.ToUpper(key), "X-BAPI-") || strings.EqualFold(key, "Authorization") {
				t.Fatal("signed public request")
			}
		}
		body := fmt.Sprintf(`{"retCode":0,"time":%d,"result":{"category":"linear","symbol":"BTCUSDT","list":%s}}`, observed, rows)
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	}
}

// candleCLIRun сверяет тип ошибки и точное состояние из stdout команды.
func candleCLIRun(t *testing.T, args []string, rt http.RoundTripper, wantErr error, state, reason string, rev int64) {
	t.Helper()
	var out bytes.Buffer
	err := run(args, &out, rt)
	if !errors.Is(err, wantErr) {
		t.Fatalf("got %v want %v", err, wantErr)
	}
	if state == "" {
		if out.Len() != 0 {
			t.Fatalf("unexpected output %s", out.String())
		}
		return
	}
	var got struct {
		State, Reason string
		Revision      int64
	}
	if err := json.Unmarshal(out.Bytes(), &got); err != nil || got.State != state || got.Reason != reason || got.Revision != rev {
		t.Fatalf("got %s err=%v", out.String(), err)
	}
}

// TestCandleCLIInvalid проверяет аргументы до открытия БД и публичного запроса.
func TestCandleCLIInvalid(t *testing.T) {
	t.Setenv("MOMENTUM_POSTGRES_DSN", "invalid")
	for i, v := range map[int]string{2: " bad", 4: "btc", 6: "1", 8: "1970-01-02T01:00:00Z", 10: "1970-01-02T00:00:00Z", 12: "0", 14: "0s"} {
		args, _ := candleCLIArgs("D", "cli")
		args[i] = v
		candleCLIRun(t, args, rejectedTransport{t}, storage.ErrCandleArgument, "", "", 0)
	}
}

// TestCandleCLIResume проверяет отдельные пулы, интервалы, перезапуск после отказа и сохранённый OHLCV.
func TestCandleCLIResume(t *testing.T) {
	db := testJournal(t)
	if err := storage.MigrateMomentumPostgres(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	for _, interval := range []string{"D", "60"} {
		args, w := candleCLIArgs(interval, "cli")
		newest := fmt.Sprintf(`[["%d","3","4","2","3","1.125","3"]]`, 2*w)
		older := fmt.Sprintf(`[["%d","5","6","4","5","2.25","11"]]`, w)
		candleCLIRun(t, args, candleCLIPage(t, interval, w, 3*w-1, 3*w, newest), nil, "progress", "", 1)
		candleCLIRun(t, args, markHTTP(func(*http.Request) (*http.Response, error) { return nil, errors.New("fake offline") }), history.ErrCandleImportFetch, "", "", 0)
		candleCLIRun(t, args, candleCLIPage(t, interval, w, 2*w-1, 3*w, older), nil, "complete", "", 2)
		candleCLIRun(t, args, rejectedTransport{t}, nil, "complete", "", 2)
		var entries string
		err := db.QueryRowContext(t.Context(), `SELECT string_agg(close::text||':'||volume::text,',' ORDER BY open_time) FROM momentum.candles
 WHERE environment='testnet' AND dataset_id='cli' AND symbol='BTCUSDT' AND interval_code=$1`, interval).Scan(&entries)
		if err != nil || entries != "5:2.25,3:1.125" {
			t.Fatalf("rows %q err=%v", entries, err)
		}
	}
}

// TestCandleCLIBlocked проверяет независимые наборы, неполные данные и нижнюю границу источника.
func TestCandleCLIBlocked(t *testing.T) {
	db := testJournal(t)
	if err := storage.MigrateMomentumPostgres(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	for _, reason := range []string{"empty", "unconfirmed", "source_boundary"} {
		args, w := candleCLIArgs("60", reason)
		var rt http.RoundTripper = candleCLIPage(t, "60", w, 3*w-1, 3*w, "[]")
		switch reason {
		case "unconfirmed":
			rt = candleCLIPage(t, "60", w, 3*w-1, 2*w+1, fmt.Sprintf(`[["%d","3","3","3","3","1","3"]]`, 2*w))
		case "source_boundary":
			args[8] = "1970-01-01T00:00:00Z"
			rt = rejectedTransport{t}
		}
		candleCLIRun(t, args, rt, storage.ErrCandleImportState, "blocked", reason, 1)
		candleCLIRun(t, args, rejectedTransport{t}, storage.ErrCandleImportState, "blocked", reason, 1)
	}
}

// TestCandleCLIUnknown проверяет отказ COMMIT и сверку состояния после неопределённой инициализации.
func TestCandleCLIUnknown(t *testing.T) {
	db := testJournal(t)
	ctx := t.Context()
	if err := storage.MigrateMomentumPostgres(ctx, db); err != nil {
		t.Fatal(err)
	}
	_, err := db.ExecContext(ctx, `CREATE CONSTRAINT TRIGGER reject_step AFTER UPDATE ON momentum.candle_import_progress
 DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION momentum.reject_rebalance_run_mutation()`)
	if err != nil {
		t.Fatal(err)
	}
	args, w := candleCLIArgs("60", "unknown")
	rt := candleCLIPage(t, "60", w, 3*w-1, 3*w, fmt.Sprintf(`[["%d","2","2","2","2","1","2"]]`, 2*w))
	candleCLIRun(t, args, rt, history.ErrCandleImportCommitUnknown, "unknown", "", 0)
	_, err = db.ExecContext(ctx, `DROP TRIGGER reject_step ON momentum.candle_import_progress;
 CREATE TRIGGER reject_init BEFORE INSERT ON momentum.candle_import_progress
 FOR EACH ROW EXECUTE FUNCTION momentum.reject_rebalance_run_mutation()`)
	if err != nil {
		t.Fatal(err)
	}
	candleCLIRun(t, args, rt, nil, "progress", "", 1)
	args[2] = "different"
	candleCLIRun(t, args, rejectedTransport{t}, storage.ErrCandleImportInitUnknown, "", "", 0)
}
