package paper

import (
	"errors"
	"testing"

	"bybit_bot_liquidity/internal/momentum/backtest"
	s "bybit_bot_liquidity/internal/momentum/storage"
)

// TestRecoveryExplicitSimulation повторяет модель в read/recovery/CheckData и отбрасывает отказ выбранной стратегии.
func TestRecoveryExplicitSimulation(t *testing.T) {
	x := newFillFixture(t, false)
	calls := 0
	reject := false
	blocked := errors.New("отказ тестовой модели")
	simulate := func(in FillInput) (backtest.BaselineFillBatchResult, error) {
		calls++
		if reject {
			return backtest.BaselineFillBatchResult{}, blocked
		}
		return SimulateBaselineFills(in)
	}
	request := RecoveryRequest{DB: x.Pool(), Scope: x.r.Key.Scope, PlanBuilder: x.in.PlanBuilder, Admission: x.in.Admission, Simulation: simulate}
	ctx := t.Context()
	_, err := request.ReadCycle(ctx, x.r.Key.RunID, nil)
	requireCycleSuccess(t, err)
	if calls != 1 {
		t.Fatal("именованное чтение пропустило политику")
	}
	recovered, err := Recover(ctx, request)
	requireCycleSuccess(t, err)
	if calls < 2 {
		t.Fatal("recovery пропустил политику")
	}
	facts, err := s.ReadPaperRunFacts(ctx, x.Pool(), request.Scope, x.r.Key.RunID)
	requireCycleSuccess(t, err)
	reject = true
	if err = recovered.Proof().CheckData(facts); !errors.Is(err, blocked) {
		t.Fatal("повтор внутри CAS пропустил модель", err)
	}
	if _, err = request.ReadCycle(ctx, x.r.Key.RunID, nil); !errors.Is(err, blocked) {
		t.Fatal("несовместимая модель принята")
	}
	if _, err = Recover(ctx, request); !errors.Is(err, blocked) {
		t.Fatal("несовместимое восстановление")
	}
}
