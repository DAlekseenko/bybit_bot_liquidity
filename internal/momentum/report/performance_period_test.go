package report

import (
	"archive/zip"
	"errors"
	"os"
	"testing"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/model"
)

// samplePeriodSource создаёт наблюдения внутри одного часа и на правой границе.
func samplePeriodSource(t *testing.T) backtest.PerformanceSource {
	t.Helper()
	start := time.Date(2025, 7, 7, 0, 0, 0, 0, time.UTC)
	value := func(n string) model.Decimal {
		t.Helper()
		v, err := model.ParseAmount(n)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	third, err := model.ParseCanonicalRatio("1", "3")
	if err != nil {
		t.Fatal(err)
	}
	ev := func(h, order int, role string) backtest.PerformanceEvent {
		return backtest.PerformanceEvent{At: start.Add(time.Duration(h) * time.Hour), Order: order, Role: role}
	}
	return backtest.PerformanceSource{Mode: "backtest", StrategyID: "strategy", RunID: "run", DatasetID: "dataset", SourceEnvironment: "testnet",
		Start: start, End: start.Add(2 * time.Hour), SourceLoadedAt: start.Add(24 * time.Hour), FundingCoverage: "unknown",
		Equity: []backtest.PerformanceEquity{
			{PerformanceEvent: ev(0, 0, "initial"), EquityUSDT: value("100")}, {PerformanceEvent: ev(0, 2, "pretrade"), EquityUSDT: value("105")},
			{PerformanceEvent: ev(0, 6, "posttrade"), EquityUSDT: value("102")}, {PerformanceEvent: ev(1, 9, "hourly"), EquityUSDT: value("95")}, {PerformanceEvent: ev(2, 10, "terminal"), EquityUSDT: value("95")}},
		Fills:   []backtest.PerformanceFill{{PerformanceEvent: ev(0, 5, "increase"), ExecutionID: "prior", FeeUSDT: third}, {PerformanceEvent: ev(1, 8, "reduce"), ExecutionID: "next", FeeUSDT: third}},
		Funding: []backtest.PerformanceFunding{{PerformanceEvent: ev(0, 1, "funding"), FundingID: "first", CashDeltaUSDT: third}, {PerformanceEvent: ev(1, 7, "funding"), FundingID: "second", CashDeltaUSDT: value("-1")}},
	}
}

// checkPeriodRatio сравнивает точные числитель и знаменатель доступной величины.
func checkPeriodRatio(t *testing.T, v PeriodValue, n, d string) {
	t.Helper()
	gotN, gotD, err := v.Value.CanonicalRatio()
	if err != nil || !v.Available || v.Reason != "" || gotN != n || gotD != d {
		t.Fatalf("got (%v, %s, %s/%s), want %s/%s", v.Available, v.Reason, gotN, gotD, n, d)
	}
}

// TestPerformancePeriodExact проверяет независимую начальную вершину, границы и funding.
func TestPerformancePeriodExact(t *testing.T) {
	src := samplePeriodSource(t)
	src.Equity[1], src.Equity[2] = src.Equity[2], src.Equity[1]
	p, err := ProjectPerformancePeriod(src, src.Start, src.End)
	if err != nil || len(p.Equity) != 3 || p.Equity[0].Order != 6 || p.Initial.Order != 0 || p.Opening.Order != 0 || p.Closing.Role != "terminal" ||
		p.Mode != "backtest" || p.RunID != src.RunID || p.SourceLoadedAt != src.SourceLoadedAt || p.FundingCoverage != "unknown" || len(p.Fills) != 2 {
		t.Fatal(p, err)
	}
	checkPeriodRatio(t, p.PnLUSDT, "-5", "1")
	checkPeriodRatio(t, p.ReturnRatio, "-1", "20")
	checkPeriodRatio(t, PeriodValue{Available: p.HourlyDrawdown.Available, Value: p.HourlyDrawdown.Ratio}, "7", "102")
	checkPeriodRatio(t, p.FeesUSDT, "2", "3")
	checkPeriodRatio(t, p.ObservedFundingUSDT, "-2", "3")
	if p.FundingUSDT.Available || p.FundingUSDT.Reason == "" {
		t.Fatal("unknown coverage")
	}
	first, err := ProjectPerformancePeriod(src, src.Start, src.Start.Add(time.Hour))
	if err != nil || len(first.Equity) != 1 || len(first.Fills) != 1 || first.Fills[0].ExecutionID != "prior" {
		t.Fatal(first, err)
	}
	checkPeriodRatio(t, first.PnLUSDT, "2", "1")
	checkPeriodRatio(t, first.ObservedFundingUSDT, "1", "3")
	partial, err := ProjectPerformancePeriod(src, src.Start.Add(time.Hour).In(time.FixedZone("MSK", 3*3600)), src.End)
	if err != nil || partial.From.Location() != time.UTC || partial.Opening.Order != 6 || len(partial.Fills) != 1 || partial.Fills[0].ExecutionID != "next" {
		t.Fatal(partial, err)
	}
	checkPeriodRatio(t, partial.ReturnRatio, "-7", "102")
	checkPeriodRatio(t, partial.ObservedFundingUSDT, "-1", "1")
	// Полная доходность и первая просадка включают изменение капитала в самом первом часе.
	src.Equity[0].EquityUSDT, _ = model.ParseAmount("200")
	p, err = ProjectPerformancePeriod(src, src.Start, src.End)
	if err != nil || !p.HourlyDrawdown.PeakAt.Equal(src.Start) {
		t.Fatal(p, err)
	}
	checkPeriodRatio(t, PeriodValue{Available: p.HourlyDrawdown.Available, Value: p.HourlyDrawdown.Ratio}, "21", "40")
}

// TestPerformancePeriodUnavailable проверяет пустоту, временные пробелы, опору и неизвестный funding.
func TestPerformancePeriodUnavailable(t *testing.T) {
	for _, tc := range []string{"empty", "outside", "no equity", "missing initial", "missing previous", "missing middle", "subhour", "zero opening", "no funding", "complete funding", "invalid source", "duplicate fill"} {
		t.Run(tc, func(t *testing.T) {
			src := samplePeriodSource(t)
			from, to := src.Start, src.End
			switch tc {
			case "empty":
				to = from
			case "outside":
				from = from.Add(-time.Minute)
			case "no equity":
				src.Equity = nil
			case "missing initial":
				src.Equity = src.Equity[1:]
			case "missing previous":
				src.Equity = src.Equity[3:]
				from = from.Add(time.Hour)
			case "missing middle":
				src.Equity = append(src.Equity[:3], src.Equity[4:]...)
			case "subhour":
				from = from.Add(time.Minute)
				to = from.Add(time.Minute)
			case "zero opening":
				src.Equity[0].EquityUSDT = model.Zero()
			case "no funding":
				src.Funding = nil
			case "complete funding":
				src.Funding = nil
				src.FundingCoverage = "complete"
			case "invalid source":
				src.Mode = "testnet"
			case "duplicate fill":
				src.Fills = append(src.Fills, src.Fills[0])
			}
			p, err := ProjectPerformancePeriod(src, from, to)
			switch tc {
			case "invalid source", "duplicate fill":
				if !errors.Is(err, ErrInvalidReportInput) {
					t.Fatal(err)
				}
			case "no funding":
				if err != nil || p.ObservedFundingUSDT.Available || p.ObservedFundingUSDT.Reason == "" || p.FundingUSDT.Available {
					t.Fatal(p, err)
				}
			case "complete funding":
				if err != nil {
					t.Fatal(err)
				}
				checkPeriodRatio(t, p.ObservedFundingUSDT, "0", "1")
				checkPeriodRatio(t, p.FundingUSDT, "0", "1")
			case "zero opening":
				if err != nil || p.ReturnRatio.Available || p.ReturnRatio.Reason == "" || p.HourlyDrawdown.Available || !p.PnLUSDT.Available {
					t.Fatal(p, err)
				}
			default:
				if err != nil || p.ReturnRatio.Available || p.ReturnRatio.Reason == "" || p.HourlyDrawdown.Available || p.PnLUSDT.Available {
					t.Fatal(p, err)
				}
			}
		})
	}
}

// TestPerformancePeriodPublishedCorpus читает часовой ReplayBaseline из backtest.runnerFixture("now",""),
// опубликованный BuildReplayBundle с approval «offline/report-test/v1».
func TestPerformancePeriodPublishedCorpus(t *testing.T) {
	const runID = "5af7d48ea42673847d2e953073a4288816ae2fba545627e11af1eb4f2bc85d6b"
	archive, err := zip.OpenReader("testdata/replay-period.zip")
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	dir := t.TempDir()
	if err := os.CopyFS(dir, archive); err != nil {
		t.Fatal(err)
	}
	src, err := backtest.ReadPerformanceSource(t.Context(), dir, "momentum-v1", runID)
	if err != nil {
		t.Fatal(err)
	}
	p, err := ProjectPerformancePeriod(src, src.Start, src.End)
	if err != nil || p.Initial.Role != "initial" || len(p.Equity) != 2 || p.Equity[0].Role != "posttrade" || p.Equity[1].Role != "terminal" || len(p.Fills) != 3 || len(src.Funding) != 3 || !p.ReturnRatio.Available || !p.HourlyDrawdown.Available || !p.ObservedFundingUSDT.Available || p.FundingUSDT.Available || p.DatasetSHA256 != src.DatasetSHA256 {
		t.Fatal(p, err)
	}
	checkPeriodRatio(t, PeriodValue{Available: true, Value: p.Initial.EquityUSDT}, "9000", "1")
}
