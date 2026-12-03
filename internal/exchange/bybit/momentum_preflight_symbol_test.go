package bybit

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

const symbolRuleWire = `{"symbol":"BTCUSDT","status":"Trading","contractType":"LinearPerpetual","settleCoin":"USDT","quoteCoin":"USDT","lotSizeFilter":{"qtyStep":"0.0000000000000000001","minOrderQty":"0.000000000000000001","maxMktOrderQty":"9007199254740993.000000000000000002","minNotionalValue":"5.0000000000000000001"}}`
const symbolTickWire = `{"symbol":"BTCUSDT","markPrice":"9007199254740993.000000000000000009"}`
const symbolFlatWire = `{"positionIdx":0,"symbol":"BTCUSDT","side":"","size":"0","avgPrice":"0","markPrice":"9007199254740993.000000000000000009","leverage":"1","positionIM":"0","autoAddMargin":0,"positionStatus":"Normal","updatedTime":"1700000001000"}`

// symbolResponses задаёт независимые времена трёх источников.
func symbolResponses() []string {
	return []string{inventoryPage(1700000001000, "", symbolRuleWire), inventoryPage(1700000002000, "", symbolTickWire), inventoryPage(1700000003000, "", symbolFlatWire)}
}

// symbolFactsClient маршрутизирует только три ожидаемых GET одного Testnet инструмента.
func symbolFactsClient(t *testing.T, replies []string) *Client {
	t.Helper()
	paths := []string{"/v5/market/instruments-info", "/v5/market/tickers", "/v5/position/list"}
	i := 0
	return newAuthenticatedClient(t, "https://api-testnet.bybit.com", "fake", "not-a-key", &http.Client{Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		if i >= len(paths) || r.URL.Path != paths[i] || r.URL.Host != "api-testnet.bybit.com" || r.Method != http.MethodGet {
			t.Fatalf("неожиданный запрос %v", r.URL)
		}
		assertQuery(t, r, map[string]string{"category": "linear", "symbol": "BTCUSDT"})
		signed := r.Header.Get("X-BAPI-SIGN") != ""
		if signed != (i == 2) || (r.Header.Get("X-BAPI-API-KEY") != "") != signed {
			t.Fatalf("подпись пути %s", r.URL.Path)
		}
		reply := replies[i]
		i++
		return httpResponse(200, reply), nil
	})})
}

// TestMomentumSymbolFacts сохраняет точность правил и цену из ticker при подтверждённой flat-позиции.
func TestMomentumSymbolFacts(t *testing.T) {
	facts, err := symbolFactsClient(t, symbolResponses()).GetMomentumSymbolFacts(t.Context(), "BTCUSDT")
	if err != nil || facts.Symbol != "BTCUSDT" || facts.Status != "Trading" || facts.Position.Side != "" || wireOf(t, facts.Position.Size) != "0" ||
		wireOf(t, facts.MarkPrice) != "9007199254740993.000000000000000009" || wireOf(t, facts.QtyStep) != "0.0000000000000000001" ||
		wireOf(t, facts.MaxMarketQty) != "9007199254740993.000000000000000002" || wireOf(t, facts.MinNotional) != "5.0000000000000000001" ||
		!facts.RulesTime.Equal(time.UnixMilli(1700000001000)) || !facts.MarkTime.Equal(time.UnixMilli(1700000002000)) || !facts.Position.ServerTime.Equal(time.UnixMilli(1700000003000)) {
		t.Fatalf("факты %+v, %v", facts, err)
	}
}

// TestMomentumSymbolFactsRejected отклоняет неполные, неоднозначные и несогласованные ответы до исполнения.
func TestMomentumSymbolFactsRejected(t *testing.T) {
	for _, tc := range []struct {
		name          string
		i             int
		before, after string
	}{
		{"wrong contract", 0, "LinearPerpetual", "LinearFutures"},
		{"wrong settle", 0, `"settleCoin":"USDT"`, `"settleCoin":"USDC"`},
		{"wrong rules symbol", 0, "BTCUSDT", "ETHUSDT"},
		{"missing cursor", 0, `"nextPageCursor":"",`, ""},
		{"partial instruments", 0, `"nextPageCursor":""`, `"nextPageCursor":"more"`},
		{"zero step", 0, "0.0000000000000000001", "0"},
		{"bad maximum", 0, "9007199254740993.000000000000000002", "0.0000000000000000001"},
		{"wrong mark symbol", 1, "BTCUSDT", "ETHUSDT"},
		{"missing mark", 1, "markPrice", "lastPrice"},
		{"missing mark time", 1, "1700000002000", "0"},
		{"absent position", 2, symbolFlatWire, ""},
		{"two positions", 2, symbolFlatWire, symbolFlatWire + "," + symbolFlatWire},
		{"wrong position symbol", 2, "BTCUSDT", "ETHUSDT"},
		{"absent final cursor", 2, `"nextPageCursor":"",`, ""},
		{"nonterminal position", 2, `"nextPageCursor":""`, `"nextPageCursor":"more"`},
		{"null position cursor", 2, `"nextPageCursor":""`, `"nextPageCursor":null`},
		{"missing flat side", 2, `"side":"",`, ""},
		{"null flat side", 2, `"side":""`, `"side":null`},
		{"no settings", 2, "leverage", "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := symbolResponses()
			replies[tc.i] = strings.Replace(replies[tc.i], tc.before, tc.after, 1)
			facts, err := symbolFactsClient(t, replies).GetMomentumSymbolFacts(t.Context(), "BTCUSDT")
			if !errors.Is(err, ErrSymbolFacts) || facts.Symbol != "" {
				t.Fatalf("приняты непроверенные факты %+v: %v", facts, err)
			}
		})
	}
}

// TestMomentumSymbolNetworkGuard блокирует Mainnet, редиректы и недопустимый символ до приватного запроса.
func TestMomentumSymbolNetworkGuard(t *testing.T) {
	calls := 0
	rt := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "api-testnet.bybit.com" || r.Header.Get("X-BAPI-SIGN") != "" {
			t.Fatal("переход к чужому источнику")
		}
		response := httpResponse(302, "")
		response.Header.Set("Location", "https://example.invalid/private")
		return response, nil
	})
	for _, tc := range []struct {
		host, symbol string
		want         error
	}{{"api.bybit.com", "BTCUSDT", ErrInvalidArgument}, {"api-testnet.bybit.com", "btc", ErrInvalidArgument}, {"api-testnet.bybit.com", "BTCUSDT", ErrSymbolFacts}} {
		c := newAuthenticatedClient(t, "https://"+tc.host, "fake", "dummy", &http.Client{Transport: rt})
		if _, err := c.GetMomentumSymbolFacts(t.Context(), tc.symbol); !errors.Is(err, tc.want) {
			t.Fatalf("guard %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("число запросов %d", calls)
	}
}
