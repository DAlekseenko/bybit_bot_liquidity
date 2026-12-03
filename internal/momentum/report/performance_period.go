package report

import (
	"sort"
	"time"

	"bybit_bot_liquidity/internal/momentum/backtest"
	"bybit_bot_liquidity/internal/momentum/model"
)

// PeriodValue различает измеренный ноль и недоступное значение с причиной.
type PeriodValue struct {
	Available bool
	Reason    string
	Value     model.Decimal
}

// PerformancePeriod содержит метрики запрошенного UTC-интервала одного backtest.
// PnLUSDT равен изменению equity: в модельном прогоне нет внешних переводов,
// а комиссии и funding уже учтены в капитале. ReturnRatio измеряется в долях.
type PerformancePeriod struct {
	Mode, StrategyID, RunID, DatasetID, SourceEnvironment            string
	ConfigSHA256, DatasetSHA256, ModelSHA256, JournalSHA256          string
	From, To, SourceStart, SourceEnd, SourceLoadedAt                 time.Time
	FundingCoverage                                                  string
	EquityReason, TradesReason                                       string
	Initial, Opening, Closing                                        *backtest.PerformanceEquity
	Equity                                                           []backtest.PerformanceEquity
	Fills                                                            []backtest.PerformanceFill
	PnLUSDT, ReturnRatio, FeesUSDT, ObservedFundingUSDT, FundingUSDT PeriodValue
	HourlyDrawdown                                                   Drawdown
}

// ProjectPerformancePeriod использует события [from,to) и последнюю equity каждого часа.
// Единственное исключение для ряда — terminal equity на правой границе самого прогона.
// В начале прогона опора есть отдельная initial до сделок; в частичном периоде опора —
// последняя equity часа перед первым включённым часом. Между отсчётами нет интерполяции.
func ProjectPerformancePeriod(src backtest.PerformanceSource, from, to time.Time) (PerformancePeriod, error) {
	if src.Mode != "backtest" || src.RunID == "" || src.StrategyID == "" || src.SourceLoadedAt.IsZero() ||
		src.Start.IsZero() || !src.Start.Before(src.End) || from.IsZero() || to.IsZero() || to.Before(from) {
		return PerformancePeriod{}, ErrInvalidReportInput
	}
	p := PerformancePeriod{Mode: src.Mode, StrategyID: src.StrategyID, RunID: src.RunID, DatasetID: src.DatasetID, SourceEnvironment: src.SourceEnvironment,
		ConfigSHA256: src.ConfigSHA256, DatasetSHA256: src.DatasetSHA256, ModelSHA256: src.ModelSHA256, JournalSHA256: src.JournalSHA256,
		From: from.UTC(), To: to.UTC(), SourceStart: src.Start.UTC(), SourceEnd: src.End.UTC(), SourceLoadedAt: src.SourceLoadedAt.UTC(), FundingCoverage: src.FundingCoverage}
	switch {
	case from.Before(src.Start) || to.After(src.End):
		p.EquityReason = "outside_source_range"
	case from.Equal(to):
		p.EquityReason = "empty_period"
	case len(src.Equity) == 0:
		p.EquityReason = "no_equity_observations"
	}
	if p.EquityReason != "" {
		p.unavailableEquity()
		p.TradesReason = p.EquityReason
		p.FeesUSDT, p.ObservedFundingUSDT, p.FundingUSDT = p.PnLUSDT, p.PnLUSDT, p.PnLUSDT
		return p, nil
	}
	if err := p.projectEquity(src.Equity); err != nil {
		return PerformancePeriod{}, err
	}
	if err := p.eventTotals(src); err != nil {
		return PerformancePeriod{}, err
	}
	return p, nil
}

// unavailableEquity объясняет пропущенную доходность, P&L и максимальную просадку.
func (p *PerformancePeriod) unavailableEquity() {
	p.PnLUSDT = PeriodValue{Reason: p.EquityReason}
	p.ReturnRatio = p.PnLUSDT
	p.HourlyDrawdown = Drawdown{Reason: p.EquityReason}
}

// projectEquity выбирает фактические отсчёты и ищет точно предшествующую опору.
func (p *PerformancePeriod) projectEquity(input []backtest.PerformanceEquity) error {
	first := p.From.Truncate(time.Hour)
	if first.Before(p.From) {
		first = first.Add(time.Hour)
	}
	last := p.To.Truncate(time.Hour)
	if last.Equal(p.To) && !p.To.Equal(p.SourceEnd) {
		last = last.Add(-time.Hour)
	}
	hours := make(map[time.Time]backtest.PerformanceEquity)
	for _, point := range input {
		point.At = point.At.UTC()
		if point.At.Before(p.SourceStart) || point.At.After(p.SourceEnd) || !point.At.Truncate(time.Hour).Equal(point.At) || point.Order < 0 {
			return ErrInvalidReportInput
		}
		if _, err := point.EquityUSDT.Cmp(model.Zero()); err != nil {
			return ErrInvalidReportInput
		}
		if point.Role == "initial" {
			if p.Initial != nil || !point.At.Equal(p.SourceStart) {
				return ErrInvalidReportInput
			}
			p.Initial = &point
			continue
		}
		if point.Role != "hourly" && point.Role != "posttrade" && point.Role != "pretrade" && point.Role != "terminal" || (point.Role == "terminal") != point.At.Equal(p.SourceEnd) {
			return ErrInvalidReportInput
		}
		if point.At.Before(first.Add(-time.Hour)) || point.At.After(last) {
			continue
		}
		old, found := hours[point.At]
		if found && old.Order == point.Order {
			return ErrInvalidReportInput
		}
		if !found || point.Order > old.Order {
			hours[point.At] = point
		}
	}
	if p.From.Equal(p.SourceStart) {
		p.Opening = p.Initial
	} else if previous, ok := hours[first.Add(-time.Hour)]; ok && previous.Role != "pretrade" {
		p.Opening = &previous
	}
	for at, point := range hours {
		if !at.Before(first) {
			p.Equity = append(p.Equity, point)
		}
	}
	sort.Slice(p.Equity, func(i, j int) bool { return p.Equity[i].At.Before(p.Equity[j].At) })
	if len(p.Equity) == 0 {
		p.EquityReason = "no_hourly_samples"
		if !first.After(last) {
			p.EquityReason = "missing_hourly_sample"
		}
	} else {
		p.Closing = &p.Equity[len(p.Equity)-1]
		switch {
		case p.Opening == nil:
			p.EquityReason = "missing_opening_equity"
		case !p.Equity[0].At.Equal(first) || !p.Closing.At.Equal(last):
			p.EquityReason = "missing_hourly_sample"
		}
		for i, point := range p.Equity {
			if point.Role == "pretrade" || i > 0 && !point.At.Equal(p.Equity[i-1].At.Add(time.Hour)) {
				p.EquityReason = "missing_hourly_sample"
				break
			}
		}
	}
	if p.EquityReason != "" {
		p.unavailableEquity()
		return nil
	}
	return p.equityMetrics()
}

// equityMetrics применяет точную арифметику к опоре и проверенному часовому ряду.
func (p *PerformancePeriod) equityMetrics() error {
	delta, err := p.Closing.EquityUSDT.Sub(p.Opening.EquityUSDT)
	if err != nil {
		return ErrInvalidReportInput
	}
	p.PnLUSDT = PeriodValue{Available: true, Value: delta}
	if sign, _ := p.Opening.EquityUSDT.Cmp(model.Zero()); sign > 0 {
		ratio, err := delta.Quo(p.Opening.EquityUSDT)
		if err != nil {
			return ErrInvalidReportInput
		}
		p.ReturnRatio = PeriodValue{Available: true, Value: ratio}
	} else {
		p.ReturnRatio = PeriodValue{Reason: "non_positive_opening_equity"}
	}
	points := []EquityPoint{{At: p.Opening.At, EquityUSDT: p.Opening.EquityUSDT}}
	values := []model.Decimal{p.Opening.EquityUSDT}
	for _, sample := range p.Equity {
		points = append(points, EquityPoint{At: sample.At, EquityUSDT: sample.EquityUSDT})
		values = append(values, sample.EquityUSDT)
	}
	p.HourlyDrawdown, err = drawdownValues(points, values)
	return err
}

// eventTotals оставляет только события периода и отдельно показывает полноту funding.
func (p *PerformancePeriod) eventTotals(src backtest.PerformanceSource) error {
	fees, funding := model.Zero(), model.Zero()
	seenFill := make(map[string]bool)
	for _, f := range src.Fills {
		if f.At.Before(p.From) || !f.At.Before(p.To) {
			continue
		}
		if f.ExecutionID == "" || seenFill[f.ExecutionID] {
			return ErrInvalidReportInput
		}
		seenFill[f.ExecutionID] = true
		f.At = f.At.UTC()
		var err error
		fees, err = fees.Add(f.FeeUSDT)
		if err != nil {
			return ErrInvalidReportInput
		}
		p.Fills = append(p.Fills, f)
	}
	sort.Slice(p.Fills, func(i, j int) bool { return p.Fills[i].Order < p.Fills[j].Order })
	p.FeesUSDT = PeriodValue{Available: true, Value: fees}
	seenFunding := make(map[string]bool)
	for _, f := range src.Funding {
		if f.At.Before(p.From) || !f.At.Before(p.To) {
			continue
		}
		if f.FundingID == "" || seenFunding[f.FundingID] {
			return ErrInvalidReportInput
		}
		seenFunding[f.FundingID] = true
		var err error
		funding, err = funding.Add(f.CashDeltaUSDT)
		if err != nil {
			return ErrInvalidReportInput
		}
	}
	p.FundingUSDT = PeriodValue{Reason: "funding_coverage_unverified"}
	if len(seenFunding) > 0 || p.FundingCoverage == "complete" {
		p.ObservedFundingUSDT = PeriodValue{Available: true, Value: funding}
	} else {
		p.ObservedFundingUSDT = PeriodValue{Reason: "no_funding_observations"}
	}
	if p.FundingCoverage == "complete" {
		p.FundingUSDT = p.ObservedFundingUSDT
	}
	if p.EquityReason == "missing_hourly_sample" {
		p.TradesReason = p.EquityReason
		if len(seenFunding) == 0 {
			p.ObservedFundingUSDT = PeriodValue{Reason: p.EquityReason}
		}
		p.FeesUSDT = PeriodValue{Reason: p.EquityReason}
		p.FundingUSDT = PeriodValue{Reason: p.EquityReason}
	}
	return nil
}
