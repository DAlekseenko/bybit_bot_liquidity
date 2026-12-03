package backtest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"

	"bybit_bot_liquidity/internal/momentum/config"
	"bybit_bot_liquidity/internal/momentum/data"
	"bybit_bot_liquidity/internal/momentum/model"
	"bybit_bot_liquidity/internal/momentum/planner"
)

// PerformanceSource содержит только проверенные факты одного модельного прогона.
type PerformanceSource struct {
	Mode, StrategyID, RunID, DatasetID, SourceEnvironment   string
	ConfigSHA256, DatasetSHA256, ModelSHA256, JournalSHA256 string
	Start, End, SourceLoadedAt                              time.Time
	FundingCoverage                                         string
	Equity                                                  []PerformanceEquity
	Fills                                                   []PerformanceFill
	Funding                                                 []PerformanceFunding
}

// PerformanceEvent сохраняет время и нулевой индекс строки исходного журнала.
type PerformanceEvent struct {
	At    time.Time
	Order int
	Role  string
}

// PerformanceEquity хранит оценку в USDT в конкретной фазе расчёта.
type PerformanceEquity struct {
	PerformanceEvent
	EquityUSDT model.Decimal
}

// PerformanceFill описывает виртуальное исполнение в backtest.
type PerformanceFill struct {
	PerformanceEvent
	ExecutionID, Symbol                                string
	Side                                               model.FillSide
	Quantity, ExecutionPrice, FeeUSDT, RealizedPnLUSDT model.Decimal
}

// PerformanceFunding содержит отдельное наблюдение funding и проводку в USDT.
type PerformanceFunding struct {
	PerformanceEvent
	FundingID, Symbol              string
	Rate, MarkPrice, CashDeltaUSDT model.Decimal
}

// ReadPerformanceSource читает доверенный каталог и проверяет привязку к ожидаемым стратегии и запуску.
func ReadPerformanceSource(ctx context.Context, directory, strategyID, runID string) (PerformanceSource, error) {
	if ctx == nil || directory == "" || strategyID == "" || !journalHashPattern.MatchString(runID) {
		return PerformanceSource{}, ErrReplayBundle
	}
	files, err := readPerformanceFiles(ctx, directory)
	if err != nil {
		return PerformanceSource{}, errors.Join(ErrReplayBundle, err)
	}
	src, run, inputs, err := performanceHeader(files, strategyID, runID)
	if err != nil {
		return PerformanceSource{}, errors.Join(ErrReplayBundle, err)
	}
	if err = src.readJournal(ctx, files["journal.json"], run, inputs); err != nil {
		return PerformanceSource{}, errors.Join(ErrReplayBundle, err)
	}
	if err = ctx.Err(); err != nil {
		return PerformanceSource{}, errors.Join(ErrReplayBundle, err)
	}
	return src, nil
}

// readPerformanceFiles ограничивает число и размер обычных файлов и перепроверяет их после чтения.
func readPerformanceFiles(ctx context.Context, directory string) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dirInfo, err := os.Lstat(directory)
	if err != nil || !dirInfo.IsDir() {
		return nil, ErrReplayPublication
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	info, err := dir.Stat()
	if err != nil || !os.SameFile(info, dirInfo) {
		return nil, ErrReplayPublication
	}
	names, err := dir.Readdirnames(7)
	if err != nil || len(names) != 6 {
		return nil, ErrReplayPublication
	}
	files := make(map[string][]byte, 6)
	stats := make(map[string]os.FileInfo, 6)
	for _, name := range append(replayFileNames(), "SHA256SUMS") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		limit := int64(1 << 20)
		if name == "journal.json" {
			limit = 128 << 20
		}
		fi, err := root.Lstat(name)
		if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > limit {
			return nil, ErrReplayPublication
		}
		f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return nil, err
		}
		opened, e := f.Stat()
		if e != nil || !os.SameFile(fi, opened) {
			f.Close()
			return nil, ErrReplayPublication
		}
		raw, e := io.ReadAll(io.LimitReader(f, fi.Size()+1))
		closeErr := f.Close()
		if e != nil || closeErr != nil || int64(len(raw)) != fi.Size() {
			return nil, ErrReplayPublication
		}
		files[name], stats[name] = raw, fi
	}
	if err := validateReplayBundle(ReplayBundle{files}); err != nil {
		return nil, err
	}
	for name, first := range stats {
		last, err := root.Lstat(name)
		if err != nil || !os.SameFile(first, last) || last.Size() != first.Size() || !last.ModTime().Equal(first.ModTime()) {
			return nil, ErrReplayPublication
		}
	}
	last, err := os.Lstat(directory)
	if err != nil || !os.SameFile(dirInfo, last) || !dirInfo.ModTime().Equal(last.ModTime()) {
		return nil, ErrReplayPublication
	}
	return files, nil
}

// canonicalJSON требует точного wire, включая порядок полей и обязательные значения.
func canonicalJSON(raw []byte, v any) bool {
	if json.Unmarshal(raw, v) != nil {
		return false
	}
	canonical, err := json.Marshal(v)
	return err == nil && bytes.Equal(raw, canonical)
}

type performanceInputs struct {
	manifest data.ManifestInput
	config   config.Values
	model    SimulationParameters
}

// performanceHeader связывает конфигурацию, manifest источника, идентификатор запуска и модель.
func performanceHeader(files map[string][]byte, strategy, runID string) (PerformanceSource, replayRunManifest, performanceInputs, error) {
	var run replayRunManifest
	var inputs performanceInputs
	fail := func() (PerformanceSource, replayRunManifest, performanceInputs, error) {
		return PerformanceSource{}, replayRunManifest{}, performanceInputs{}, ErrReplayBundle
	}
	cfg, err := config.Parse(files["config.json"])
	if err != nil || !canonicalJSON(files["run.json"], &run) {
		return fail()
	}
	cfgRaw, hash, err := cfg.Snapshot()
	v := cfg.Values()
	if err != nil || !bytes.Equal(cfgRaw, files["config.json"]) || hash != run.ConfigSHA256 || v.StrategyID != strategy || v.Mode != "backtest" ||
		run.RunID != runID || run.Format != "momentum/replay-run/v1" || run.Status != "complete" || run.StartPolicy != v.StartPolicy || !slices.Equal(run.Symbols, v.Symbols) ||
		run.ApprovalReference == "" || strings.TrimSpace(run.ApprovalReference) != run.ApprovalReference || run.AdmissionPolicyRevision != "d01-next-open-frozen-share/v1" {
		return fail()
	}
	start, e1 := time.Parse(time.RFC3339Nano, run.Start)
	end, e2 := time.Parse(time.RFC3339Nano, run.End)
	if e1 != nil || e2 != nil || !start.Before(end) || journalTime(start.Truncate(time.Hour)) != run.Start || journalTime(end.Truncate(time.Hour)) != run.End {
		return fail()
	}
	src := v.DataSource
	manifest, err := data.DecodeManifest(files["source-manifest.json"], data.ManifestSelector{Environment: src.Environment, DatasetID: src.DatasetID, SHA256: src.ManifestSHA256})
	if err != nil || run.DatasetManifestSHA256 != src.ManifestSHA256 || start.Before(manifest.Range.Start) || end.After(manifest.Range.End) || run.SourceModelAssumptions != manifest.ModelAssumptions ||
		baselineIdentity(baselineReplayIdentity{"momentum/baseline-replay/v1", hash, src.ManifestSHA256, run.SimulationModelSHA256, run.Start, run.End}) != runID ||
		journalDigest(files["journal.json"]) != run.JournalSHA256 || !performanceModel(files["simulation-model.json"], cfg, manifest, run, &inputs.model) {
		return fail()
	}
	inputs.manifest, inputs.config = manifest, v
	return PerformanceSource{Mode: v.Mode, StrategyID: strategy, RunID: runID, DatasetID: src.DatasetID, SourceEnvironment: src.Environment,
		ConfigSHA256: hash, DatasetSHA256: src.ManifestSHA256, ModelSHA256: run.SimulationModelSHA256, JournalSHA256: run.JournalSHA256, Start: start, End: end,
		SourceLoadedAt: manifest.LoadedAt, FundingCoverage: run.ExpectedFundingCoverage}, run, inputs, nil
}

// performanceModel заново связывает параметры с исходными pins штатным конструктором.
func performanceModel(raw []byte, cfg config.Config, manifest data.ManifestInput, run replayRunManifest, out *SimulationParameters) bool {
	var w simulationWire
	if !canonicalJSON(raw, &w) || len(w.MarketRules) != len(run.Symbols) || w.SlippageRate != "0" || w.FundingMode != run.FundingMode || w.ExpectedFundingCoverage != run.ExpectedFundingCoverage ||
		w.HistoricalMargin != run.HistoricalMargin || w.Liquidation != run.Liquidation || w.EquityStop != run.EquityStop || w.EventOrderVersion != run.EventOrderVersion ||
		w.SignalModelRevision != run.SignalModelRevision || w.ExecutionReferenceRevision != run.ExecutionReferenceRevision || w.MarkObservationRevision != run.MarkObservationRevision {
		return false
	}
	p := SimulationParameters{SlippageRate: model.Zero(), MarkMaxAge: time.Duration(w.MarkMaxAgeNS), Rules: map[string]planner.MarketDeltaRules{}}
	var err error
	if p.FeeRate, err = model.ParseRate(w.OneSidedFeeRate); err != nil {
		return false
	}
	for _, rule := range w.MarketRules {
		r := planner.MarketDeltaRules{}
		for _, part := range []struct {
			dst *model.Decimal
			src string
		}{{&r.QtyStep, rule.QtyStep}, {&r.MinQty, rule.MinQty}, {&r.MaxMarketQty, rule.MaxMarketQty}, {&r.MinIncreaseNotional, rule.MinIncreaseNotional}} {
			if *part.dst, err = model.ParseAmount(part.src); err != nil {
				return false
			}
		}
		p.Rules[rule.Symbol] = r
	}
	m, err := NewSimulationModel(cfg, manifest, p)
	if err != nil {
		return false
	}
	saved, h, err := m.Snapshot()
	if err != nil || !bytes.Equal(raw, saved) || h != run.SimulationModelSHA256 {
		return false
	}
	*out = p
	return true
}

// UnmarshalJSON читает существующий wire точной дроби без округления.
func (v *journalAmount) UnmarshalJSON(raw []byte) error {
	var wire struct{ Numerator, Denominator string }
	if len(raw) > 2550 || json.Unmarshal(raw, &wire) != nil {
		return ErrReplayJournal
	}
	value, err := model.ParseCanonicalRatio(wire.Numerator, wire.Denominator)
	if err != nil {
		return ErrReplayJournal
	}
	v.value = value
	return nil
}

// replayReader хранит состояние текущего часа, нужное для проверки порядка и полноты.
type replayReader struct {
	cutoffPrices map[string]model.Decimal
	inputs       performanceInputs
	wallet       model.Decimal
	positions    map[string]model.LongPosition
	assessments  []model.LongFundingAssessment
	accountRows  []journalAccountingRow
	cycleRows    []journalRow
	tradePlan    model.TradePlan
	*PerformanceSource
	run                             replayRunManifest
	at                              time.Time
	phase, cycle, plan, lastFunding string
	fundingStreams                  map[string]string
	deltas                          []journalDelta
	counts                          ReplayJournalCounts
}

// readJournal читает массив построчно, сохраняя границы ресурсов и проверяя форму исходного JSON.
func (src *PerformanceSource) readJournal(ctx context.Context, raw []byte, run replayRunManifest, inputs performanceInputs) error {
	header, err := json.Marshal(struct{ Format, RunID, Start, End string }{"momentum/replay-journal/v1", src.RunID, run.Start, run.End})
	if err != nil {
		return ErrReplayJournal
	}
	header = append(header[:len(header)-1], []byte(`,"Rows":`)...)
	array, ok := bytes.CutPrefix(raw, header)
	if !ok || len(array) < 3 || array[0] != '[' || !bytes.HasSuffix(array, []byte("]}")) {
		return ErrReplayJournal
	}
	r := replayReader{PerformanceSource: src, run: run, at: src.Start, phase: "initial", fundingStreams: map[string]string{}}
	r.inputs = inputs
	r.wallet, err = model.ParsePrice(inputs.config.InitialEquity)
	if err != nil {
		return err
	}
	r.positions = make(map[string]model.LongPosition, len(run.Symbols))
	for _, symbol := range run.Symbols {
		r.positions[symbol] = model.LongPosition{Quantity: model.Zero(), CostBasisUSDT: model.Zero()}
	}
	for _, s := range inputs.manifest.Streams {
		if s.Kind == "funding" {
			r.fundingStreams[s.Symbol] = s.Content.SHA256
		}
	}
	const maxRow = 1 << 20
	offset, end := 1, len(array)-2
	for order := 0; offset < end; order++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		if order >= 500000 || array[offset] != '{' {
			return ErrReplayJournal
		}
		// Ограничиваем decoder до выделения памяти даже для испорченной гигантской строки.
		d := json.NewDecoder(bytes.NewReader(array[offset:min(end, offset+maxRow)]))
		var row journalRow
		if err := d.Decode(&row); err != nil {
			return ErrReplayJournal
		}
		next := offset + int(d.InputOffset())
		canonical, err := json.Marshal(row)
		if err != nil || !bytes.Equal(array[offset:next], canonical) {
			return ErrReplayJournal
		}
		if err := r.row(row, order); err != nil {
			return fmt.Errorf("%w: row %d", err, order)
		}
		offset = next
		if offset == end {
			break
		}
		if array[offset] != ',' || offset+1 == end {
			return ErrReplayJournal
		}
		offset++
	}
	if r.phase != "done" || r.counts != run.Counts {
		return ErrReplayJournal
	}
	return nil
}

// row проверяет последовательность funding, оценки, плана и моделируемых исполнений.
func (r *replayReader) row(row journalRow, order int) error {
	if row.At != journalTime(r.at) || r.phase == "done" {
		return ErrReplayJournal
	}
	event := PerformanceEvent{At: r.at, Order: order, Role: row.Role}
	cyclic := r.at.Before(r.End) && (r.at.Equal(r.Start) && r.run.StartPolicy == "now" || r.at.Weekday() == time.Monday && r.at.Hour() == 0)
	if r.phase == "initial" {
		cyclic = false
	}
	if cyclic {
		kind := "weekly"
		if r.at.Equal(r.Start) && r.run.StartPolicy == "now" {
			kind = "onboarding"
		}
		cycle := baselineIdentity([]string{"momentum/baseline-cycle/v1", r.RunID, kind, row.At})
		if row.CycleID != cycle || !journalHashPattern.MatchString(row.PlanHash) || r.plan != "" && row.PlanHash != r.plan {
			return ErrReplayJournal
		}
		r.cycle, r.plan = cycle, row.PlanHash
	} else if row.CycleID != "" || row.PlanHash != "" {
		return ErrReplayJournal
	}
	switch {
	case row.Funding != nil && row.Role == "funding" && row.Fill == nil && row.Plan == nil && row.Accounting == nil:
		f := row.Funding
		stream, ok := r.fundingStreams[f.Symbol]
		if r.phase != "boundary" || !r.at.Before(r.End) || !ok || !slices.Contains(r.run.Symbols, f.Symbol) || f.Symbol <= r.lastFunding || f.FundingID != replayFundingID(stream, f.Symbol, r.at) || row.ID != baselineIdentity([]string{r.RunID, "funding", f.FundingID}) {
			return ErrReplayJournal
		}
		r.assessments = append(r.assessments, model.LongFundingAssessment{FundingID: f.FundingID, Symbol: f.Symbol,
			Event: model.FundingEvent{FundingTime: r.at, Rate: f.Rate.value}, MarkPrice: f.MarkPrice.value})
		r.accountRows = append(r.accountRows, row.journalAccountingRow)
		r.lastFunding = f.Symbol
		r.Funding = append(r.Funding, PerformanceFunding{event, f.FundingID, f.Symbol, f.Rate.value, f.MarkPrice.value, f.CashDeltaUSDT.value})
		r.counts.FundingAssessmentCount++
	case row.Accounting != nil && row.Plan == nil && row.Fill == nil && row.Funding == nil:
		role := "hourly"
		switch {
		case r.phase == "initial":
			role = "initial"
		case r.phase == "fills" && len(r.deltas) == 0:
			role = "posttrade"
		case r.phase != "boundary":
			return ErrReplayJournal
		case r.at.Equal(r.End):
			role = "terminal"
		case cyclic:
			role = "pretrade"
		}
		a := row.Accounting
		if row.Role != role || role == "posttrade" && !r.verifyCycle() || !r.verifyAccounting(row) {
			return ErrReplayJournal
		}
		r.Equity = append(r.Equity, PerformanceEquity{event, a.EquityUSDT.value})
		r.counts.EquitySampleCount++
		switch role {
		case "pretrade":
			r.phase = "plan"
		case "initial":
			r.phase = "boundary"
		case "terminal":
			r.phase = "done"
		default:
			r.at = r.at.Add(time.Hour)
			r.phase = "boundary"
			r.plan, r.cycle, r.lastFunding = "", "", ""
		}
	case row.Plan != nil && row.Role == "plan" && row.Fill == nil && row.Funding == nil && row.Accounting == nil:
		p := row.Plan
		t, err := model.DecodeTradePlan(p.Payload)
		meta := t.Metadata()
		if err != nil || r.phase != "plan" || p.Status != "complete" || p.CycleID != r.cycle || p.PlanHash != r.plan || p.ProjectionPlanHash != r.plan || p.PayloadSHA256 != journalDigest(p.Payload) ||
			t.Hash() != r.plan || meta.RunID != r.cycle || meta.StrategyID != r.StrategyID || meta.ConfigHash != r.ConfigSHA256 || !meta.ScheduledAt.Equal(r.at) ||
			row.ID != baselineIdentity([]string{r.RunID, "plan", r.cycle}) || r.cycle != baselineIdentity([]string{"momentum/baseline-cycle/v1", r.RunID, p.Kind, row.At}) {
			return ErrReplayJournal
		}
		if t.Snapshot().Environment() != "backtest" || t.Snapshot().AccountID() != "simulation/"+r.RunID || t.Snapshot().ConfigVersion() != r.inputs.config.ProfileVersion ||
			meta.ProfileID != r.inputs.config.Profile || meta.ModelID != r.inputs.config.ModelID || meta.FormulaID != "D-01" || meta.Revision != 1 || meta.PreviousHash != "" ||
			!meta.EquityCutoffAt.Equal(r.at) || !t.Snapshot().CapturedAt().Equal(r.at) || !sameApplyDecimal(t.Snapshot().Equity(), r.Equity[len(r.Equity)-1].EquityUSDT) {
			return ErrReplayJournal
		}
		if !samePrices(t.Snapshot().Prices(), r.cutoffPrices) {
			return ErrReplayJournal
		}
		r.tradePlan = t
		r.cycleRows = []journalRow{row}
		r.deltas = p.Deltas
		r.phase = "fills"
		r.counts.CycleCount++
	case row.Fill != nil && row.Plan == nil && row.Funding == nil && row.Accounting == nil:
		f := row.Fill
		if r.phase != "fills" || len(r.deltas) == 0 {
			return ErrReplayJournal
		}
		d := r.deltas[0]
		role, side := "increase", model.FillBuy
		if d.ReduceOnly {
			role, side = "reduce", model.FillSell
		}
		id := baselineIdentity([]string{"momentum/baseline-zero-slip-fill/v1", r.RunID, r.cycle, r.plan, role, f.Symbol})
		if row.Role != role || f.Side != side || d.Symbol != f.Symbol || !slices.Contains(r.run.Symbols, f.Symbol) || !sameApplyDecimal(d.CandidateQty.value, f.Quantity.value) || f.ExecutionID != id || row.ID != baselineIdentity([]string{r.RunID, "fill", id}) {
			return ErrReplayJournal
		}
		r.cycleRows = append(r.cycleRows, row)
		r.deltas = r.deltas[1:]
		r.Fills = append(r.Fills, PerformanceFill{event, id, f.Symbol, f.Side, f.Quantity.value, f.ExecutionPrice.value, f.FeeUSDT.value, f.RealizedPnLUSDT.value})
		r.counts.SimulatedFillCount++
	default:
		return ErrReplayJournal
	}
	return nil
}

// verifyAccounting пересчитывает проводки и оценки штатной чистой функцией из предыдущего состояния.
func (r *replayReader) verifyAccounting(row journalRow) bool {
	marks := make(map[string]model.LongMarkObservation, len(r.run.Symbols))
	for _, v := range row.Accounting.Valuations {
		at, err := time.Parse(time.RFC3339Nano, v.ObservedAt)
		if err != nil {
			return false
		}
		marks[v.Symbol] = model.LongMarkObservation{Symbol: v.Symbol, ObservedAt: at, Price: v.MarkPrice.value}
	}
	actual, err := ProjectAccountingStep(AccountingInput{Symbols: r.run.Symbols, AsOf: r.at, MarkMaxAge: r.inputs.model.MarkMaxAge, WalletUSDT: r.wallet, Positions: r.positions, Marks: marks, Funding: r.assessments})
	if err != nil {
		return false
	}
	expected, err := journalAccountingRows(r.RunID, r.cycle, r.plan, row.Role, actual, r.run.Symbols)
	r.accountRows = append(r.accountRows, row.journalAccountingRow)
	if err != nil || !sameJournalValues(expected, r.accountRows) {
		return false
	}
	if row.Role == "pretrade" {
		r.cutoffPrices = make(map[string]model.Decimal, len(marks))
		for symbol, mark := range marks {
			r.cutoffPrices[symbol] = mark.Price
		}
	}
	r.wallet = actual.WalletUSDT
	r.assessments, r.accountRows = nil, nil
	return true
}

// verifyCycle проверяет весь блок исполнений по плану, остаткам, комиссиям и модели учёта.
func (r *replayReader) verifyCycle() bool {
	projection, err := planner.ProjectBaselineDeltas(r.run.Symbols, r.tradePlan, r.inputs.model.Rules)
	if err != nil || len(r.cycleRows) == 0 || len(r.cycleRows) > len(r.run.Symbols)+1 {
		return false
	}
	input := BaselineFillBatchInput{Symbols: r.run.Symbols, Plan: r.tradePlan, Rules: r.inputs.model.Rules, WalletUSDT: r.wallet, Positions: r.positions}
	for _, row := range r.cycleRows[1:] {
		f := row.Fill
		notional, err := f.Quantity.value.Mul(f.ExecutionPrice.value)
		if err != nil {
			return false
		}
		fee, err := notional.Mul(r.inputs.model.FeeRate)
		if err != nil || !sameApplyDecimal(fee, f.FeeUSDT.value) {
			return false
		}
		input.Fills = append(input.Fills, model.ConfirmedFill{ExecutionID: f.ExecutionID, Symbol: f.Symbol, Side: f.Side, Quantity: f.Quantity.value, ExecutionPrice: f.ExecutionPrice.value, FeeUSDT: f.FeeUSDT.value, ExecutedAt: r.at})
	}
	batch, err := ApplyFullBaselineFillBatch(input)
	if err != nil {
		return false
	}
	expected, err := journalCycleRows(r.RunID, r.cycleRows[0].Plan.Kind, r.at, PreparedBaselineCycle{RunID: r.RunID, CycleID: r.cycle, Plan: r.tradePlan, Projection: projection}, batch)
	if err != nil || !sameJournalValues(expected, r.cycleRows) {
		return false
	}
	r.wallet, r.positions = batch.WalletUSDT, batch.Positions
	r.cycleRows = nil
	return true
}

// sameJournalValues сравнивает точные поля существующих канонических wire-моделей.
func sameJournalValues(a, b any) bool {
	left, e1 := json.Marshal(a)
	right, e2 := json.Marshal(b)
	return e1 == nil && e2 == nil && bytes.Equal(left, right)
}

// samePrices сопоставляет снимок плана с фактическими mark-оценками перед сделками.
func samePrices(left, right map[string]model.Decimal) bool {
	if len(left) != len(right) {
		return false
	}
	for symbol, value := range left {
		if !sameApplyDecimal(value, right[symbol]) {
			return false
		}
	}
	return true
}
