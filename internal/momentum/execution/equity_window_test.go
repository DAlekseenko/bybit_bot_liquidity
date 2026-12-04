package execution

import (
	"errors"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

// equityWindowFixture задаёт закреплённый mark 100 для двух BTC на начало интервала.
func equityWindowFixture(t *testing.T) (model.PortfolioSnapshot, EquityWindow) {
	t.Helper()
	at := time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)
	snapshot, err := model.NewPortfolioSnapshot(model.SnapshotInput{Environment: "testnet", AccountID: "acc", ConfigVersion: "v1",
		CapturedAt: at, Equity: dec(t, "1000"), Prices: map[string]model.Decimal{"BTC": dec(t, "100")}, Positions: map[string]model.Decimal{"BTC": dec(t, "2")}})
	if err != nil {
		t.Fatal(err)
	}
	end := at.Add(time.Minute)
	return snapshot, EquityWindow{From: at, Until: end, Fills: []model.ConfirmedFill{}, Cash: []LedgerEntry{}, Marks: map[string]MarkObservation{"BTC": {Time: end, Price: dec(t, "120")}}}
}

// equityWindowFill создаёт подтверждённое исполнение с расходом или rebate.
func equityWindowFill(t *testing.T, id, symbol string, at time.Time, side model.FillSide, qty, price, fee string) model.ConfirmedFill {
	t.Helper()
	return model.ConfirmedFill{ExecutionID: id, Symbol: symbol, ExecutedAt: at, Side: side, Quantity: dec(t, qty), ExecutionPrice: dec(t, price), FeeUSDT: dec(t, fee)}
}

// TestProjectReconciledEquity проверяет точный разбор разницы equity на нескольких инструментах.
func TestProjectReconciledEquity(t *testing.T) {
	s, w := equityWindowFixture(t)
	verify := func(w EquityWindow, want string) {
		t.Helper()
		got, err := ProjectReconciledEquity(s, w)
		if err != nil || !equalEquityAmount(got, dec(t, want)) {
			t.Fatalf("equity %v, ожидалось %s, ошибка %v", got, want, err)
		}
	}
	verify(w, "1040")
	w.Marks["BTC"] = MarkObservation{Time: w.From, Price: dec(t, "100")}
	w.Until = w.From
	verify(w, "1000")
	w.Marks = nil
	verify(w, "1000")
	w.Marks = map[string]MarkObservation{"BTC": {Time: w.From, Price: dec(t, "99")}}
	if _, err := ProjectReconciledEquity(s, w); !errors.Is(err, ErrEquityWindow) {
		t.Fatal("приняты разные mark на один исходный cutoff")
	}
	s, w = equityWindowFixture(t)
	sell := equityWindowFill(t, "1", "BTC", w.From.Add(time.Second), model.FillSell, "0.5", "110", "0.2")
	buy := equityWindowFill(t, "2", "ETH", w.Until, model.FillBuy, "2", "50", "-0.1")
	w.Fills = []model.ConfirmedFill{buy, sell, sell}
	w.Marks["ETH"] = MarkObservation{Time: w.Until, Price: dec(t, "52")}
	w.Cash = []LedgerEntry{
		{Kind: LedgerFunding, SourceID: "f1", Symbol: "BTC", OccurredAt: w.Until, AmountUSDT: dec(t, "-0.75")},
		{Kind: LedgerFunding, SourceID: "f2", Symbol: "ETH", OccurredAt: w.Until, AmountUSDT: dec(t, "0.25")},
		{Kind: LedgerTransfer, SourceID: "t1", OccurredAt: w.Until, AmountUSDT: dec(t, "5")},
		{Kind: LedgerTransfer, SourceID: "t2", OccurredAt: w.Until, AmountUSDT: dec(t, "-3")},
	}
	w.Cash = append(w.Cash, w.Cash[0])
	verify(w, "1040.4")
	if w.Fills[0].ExecutionID != buy.ExecutionID {
		t.Fatal("изменён порядок исходного журнала")
	}
	w.Marks, w.Cash = nil, []LedgerEntry{}
	w.Fills = []model.ConfirmedFill{sell, equityWindowFill(t, "3", "BTC", w.Until, model.FillSell, "1.5", "90", "0.030000000000000001")}
	verify(w, "989.769999999999999999")
}

// TestProjectReconciledEquityIncomplete отклоняет неполные, пограничные и противоречивые свидетельства.
func TestProjectReconciledEquityIncomplete(t *testing.T) {
	for _, mode := range []string{"baseline", "from", "end", "no-fills", "no-cash", "no-mark", "mark-time", "bad-mark", "open-before", "fill-after", "overclose", "side", "same-time-direction", "duplicate", "duplicate-invalid", "cash-from", "cash-after", "source", "kind", "cash-symbol", "cash-amount", "cash-conflict", "no-initial-mark", "short"} {
		t.Run(mode, func(t *testing.T) {
			s, w := equityWindowFixture(t)
			w.Fills = []model.ConfirmedFill{equityWindowFill(t, "e", "BTC", w.Until, model.FillSell, "1", "101", "0.01")}
			w.Cash = []LedgerEntry{{Kind: LedgerTransfer, SourceID: "t", OccurredAt: w.Until, AmountUSDT: dec(t, "1")}}
			switch mode {
			case "baseline":
				s = model.PortfolioSnapshot{}
			case "from":
				w.From = w.From.Add(time.Second)
			case "end":
				w.Until = w.From.Add(-time.Millisecond)
			case "no-fills":
				w.Fills = nil
			case "no-cash":
				w.Cash = nil
			case "no-mark":
				w.Marks = nil
			case "mark-time":
				w.Marks["BTC"] = MarkObservation{Time: w.Until.Add(-time.Nanosecond), Price: dec(t, "120")}
			case "bad-mark":
				w.Marks["BTC"] = MarkObservation{Time: w.Until, Price: dec(t, "0")}
			case "open-before":
				w.Fills[0].ExecutedAt = w.From
			case "fill-after":
				w.Fills[0].ExecutedAt = w.Until.Add(time.Nanosecond)
			case "overclose":
				w.Fills[0].Quantity = dec(t, "2.000000000000000001")
			case "side":
				w.Fills[0].Side = ""
			case "same-time-direction":
				w.Fills = append(w.Fills, equityWindowFill(t, "e2", "BTC", w.Until, model.FillBuy, "1", "99", "0"))
			case "duplicate", "duplicate-invalid":
				other := w.Fills[0]
				other.FeeUSDT = dec(t, "0.010000000000000001")
				if mode == "duplicate-invalid" {
					other.FeeUSDT = model.Decimal{}
				}
				w.Fills = append(w.Fills, other)
			case "cash-from":
				w.Cash[0].OccurredAt = w.From
			case "cash-after":
				w.Cash[0].OccurredAt = w.Until.Add(time.Nanosecond)
			case "source":
				w.Cash[0].SourceID = " "
			case "kind":
				w.Cash[0].Kind = "FEE"
			case "cash-symbol":
				w.Cash[0].Kind = LedgerFunding
			case "cash-amount":
				w.Cash[0].AmountUSDT = model.Decimal{}
			case "cash-conflict":
				other := w.Cash[0]
				other.AmountUSDT = dec(t, "1.000000000000000001")
				w.Cash = append(w.Cash, other)
			case "no-initial-mark", "short":
				q := dec(t, "1")
				if mode == "short" {
					q = dec(t, "-1")
				}
				var err error
				s, err = model.NewPortfolioSnapshot(model.SnapshotInput{Environment: s.Environment(), AccountID: s.AccountID(), ConfigVersion: s.ConfigVersion(),
					CapturedAt: w.From, Equity: s.Equity(), Positions: map[string]model.Decimal{"MISSING": q}, Prices: s.Prices()})
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := ProjectReconciledEquity(s, w); !errors.Is(err, ErrEquityWindow) {
				t.Fatalf("ожидался отказ, получено %v", err)
			}
		})
	}
}
