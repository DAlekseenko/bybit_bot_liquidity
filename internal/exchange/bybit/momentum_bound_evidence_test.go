package bybit

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

const testScopeUID = "9007199254740993"

// TestBoundStartupEvidence проверяет привязку ключа к UID и последовательность чтения.
func TestBoundStartupEvidence(t *testing.T) {
	var paths []string
	account := StartupAccountMapping{"treasury", testScopeUID}
	client := evidenceClient(t, func(req *http.Request) (any, int64) {
		paths = append(paths, req.URL.Path)
		if req.URL.Path == "/v5/user/query-api" {
			if req.URL.RawQuery != "" || req.Header.Get("X-BAPI-SIGN") == "" {
				t.Fatal("отсутствует подпись или переданы лишние параметры")
			}
			return map[string]any{"userID": uint64(9007199254740993), "parentUid": "123"}, evidenceEpoch + 2
		}
		return evidencePage(""), evidenceEpoch + 1
	})
	got, err := client.ReadBoundMomentumStartupEvidence(t.Context(), account, evidenceRequest())
	want := []string{"/v5/user/query-api", "/v5/position/list", "/v5/order/realtime", "/v5/execution/list", "/v5/account/transaction-log"}
	if err != nil || !reflect.DeepEqual(paths, want) || got.Environment != "testnet" || got.Account != account ||
		got.VerifiedAt.UnixMilli() != evidenceEpoch+2 || got.Evidence.Windows != 1 {
		t.Fatalf("снимок %+v, последовательность %v, ошибка %v", got, paths, err)
	}
}

// TestBoundStartupEvidenceFailure проверяет закрытый отказ и отсутствие чувствительных данных в ошибках.
func TestBoundStartupEvidenceFailure(t *testing.T) {
	const secret = "synthetic-sensitive-marker"
	const valid = `{"retCode":0,"time":1700000000000,"result":{"userID":9007199254740993}}`
	for _, tc := range []struct {
		name, wire    string
		status, calls int
		want          error
	}{
		{"http", secret, 403, 1, ErrAccountIdentityUnavailable},
		{"api", `{"retCode":42,"retMsg":"` + secret + `"}`, 200, 1, ErrAccountIdentityUnavailable},
		{"json", "{" + secret, 200, 1, ErrAccountIdentityUnavailable},
		{"string", strings.Replace(valid, testScopeUID, `"`+secret+`"`, 1), 200, 1, ErrAccountIdentityUnavailable},
		{"missing", strings.Replace(valid, "userID", "parentUID", 1), 200, 1, ErrAccountIdentityUnavailable},
		{"negative", strings.Replace(valid, testScopeUID, "-1", 1), 200, 1, ErrAccountIdentityUnavailable},
		{"stale", strings.Replace(valid, "1700000000000", "1699999999999", 1), 200, 1, ErrAccountIdentityUnavailable},
		{"different", strings.Replace(valid, testScopeUID, "9007199254740992", 1), 200, 1, ErrAccountIdentityMismatch},
		{"bad-scope", "", 0, 0, ErrInvalidArgument},
		{"mainnet", "", 0, 0, ErrAccountIdentityUnavailable},
		{"canceled", "", 0, 0, context.Canceled},
		{"inventory", valid, 200, 2, ErrStartupEvidenceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			scope := StartupAccountMapping{"alias", testScopeUID}
			host := "https://api-testnet.bybit.com"
			switch tc.name {
			case "bad-scope":
				scope.UID = "0" + scope.UID
			case "mainnet":
				host = "https://api.bybit.com"
			case "canceled":
				cancel()
			}
			n := 0
			client := testPostClient(t, host, roundTripperFunc(func(req *http.Request) (*http.Response, error) {
				n++
				if n > 1 {
					return timeResponse(req, 503, secret), nil
				}
				resp := timeResponse(req, tc.status, tc.wire)
				resp.Header = http.Header{"X-Secret": {secret}}
				return resp, nil
			}))
			got, err := client.ReadBoundMomentumStartupEvidence(ctx, scope, evidenceRequest())
			if !errors.Is(err, tc.want) || strings.Contains(err.Error(), secret) || n != tc.calls || !reflect.DeepEqual(got, BoundStartupEvidence{}) {
				t.Fatalf("снимок=%+v, ошибка=%v, запросов=%d", got, err, n)
			}
		})
	}
}
