package execution

import (
	"testing"

	"bybit_bot_liquidity/internal/momentum/model"
)

// closeInput строит состояние: HALTED, позиция BTCUSDT 0.01, шаг закрытия 0.001.
func closeInput(t *testing.T) CloseAllInput {
	return CloseAllInput{Halted: true, Namespace: "cm-", Symbols: []string{"BTCUSDT", "ETHUSDT", "HYPEUSDT"},
		Inventory: model.AccountInventory{Positions: []model.AccountPosition{{Symbol: "BTCUSDT", Side: "Buy", Size: dec(t, "0.01")}}},
		MinQty:    map[string]model.Decimal{"BTCUSDT": dec(t, "0.001"), "ETHUSDT": dec(t, "0.01"), "HYPEUSDT": dec(t, "0.1")},
		Closes:    map[string]Lifecycle{}, Ledger: map[string]model.Decimal{"BTCUSDT": dec(t, "0.01")}}
}

// TestCloseAllSequence проверяет halt → cancel → close → verify → CLOSED и повтор без дубля.
func TestCloseAllSequence(t *testing.T) {
	in := closeInput(t)
	in.Halted = false
	if step := NextCloseAll(in); step.Phase != CloseAllPersistHalt || len(step.Close)+len(step.Cancel) != 0 {
		t.Fatalf("halt must be persisted before any action: %+v", step)
	}
	in = closeInput(t)
	in.Inventory.Orders = []model.AccountOrder{{OrderID: "o1", OrderLinkID: "cm-open", Symbol: "ETHUSDT"}}
	if step := NextCloseAll(in); step.Phase != CloseAllCancelling || len(step.Cancel) != 1 || len(step.Close) != 0 {
		t.Fatalf("pending opening order must be cancelled first: %+v", step)
	}
	in.Inventory.Orders = nil
	step := NextCloseAll(in)
	if step.Phase != CloseAllClosing || len(step.Close) != 1 || step.Close[0].Symbol != "BTCUSDT" {
		t.Fatalf("own position must be closed: %+v", step)
	}
	if q, _ := step.Close[0].Quantity.WireDecimal(); q != "0.01" {
		t.Fatalf("close qty=%s", q)
	}
	in.Closes["BTCUSDT"] = apply(t, newOrder(t), Evidence{Kind: EvidenceSent}, Evidence{Kind: EvidenceTimeout})
	if step = NextCloseAll(in); step.Phase != CloseAllVerifying || len(step.Close) != 0 {
		t.Fatalf("unknown close must not be repeated or reported closed: %+v", step)
	}
	in.Closes["BTCUSDT"] = apply(t, newOrder(t), fill(t, "e1", "0.004"), status(t, "PartiallyFilledCanceled", "0.004"))
	in.Inventory.Positions[0].Size = dec(t, "0.006")
	in.Ledger["BTCUSDT"] = dec(t, "0.006")
	if step = NextCloseAll(in); step.Phase != CloseAllClosing || len(step.Close) != 1 {
		t.Fatalf("partial close after reconnect must close the remainder: %+v", step)
	}
	in.Closes["BTCUSDT"] = apply(t, newOrder(t), Evidence{Kind: EvidenceAccepted, OrderID: "o1"}, fill(t, "e1", "0.01"))
	in.Inventory.Positions = nil
	in.Ledger["BTCUSDT"] = model.Zero()
	if step = NextCloseAll(in); step.Phase != CloseAllClosed {
		t.Fatalf("flat account must be CLOSED: %+v", step)
	}
	if again := NextCloseAll(in); again.Phase != CloseAllClosed || len(again.Close) != 0 {
		t.Fatalf("repeated command must not duplicate: %+v", again)
	}
}

// TestCloseAllBlocks проверяет, что dust, чужие позиции и заявки не дают ложный CLOSED и не закрываются.
func TestCloseAllBlocks(t *testing.T) {
	in := closeInput(t)
	in.Ledger["BTCUSDT"] = dec(t, "0.0005")
	in.Inventory.Positions = []model.AccountPosition{{Symbol: "BTCUSDT", Side: "Buy", Size: dec(t, "0.0005")},
		{Symbol: "SOLUSDT", Side: "Buy", Size: dec(t, "3")}}
	in.Inventory.Orders = []model.AccountOrder{{OrderID: "m1", Symbol: "ETHUSDT"}}
	step := NextCloseAll(in)
	if step.Phase != CloseAllBlocked || len(step.Close) != 0 || len(step.Cancel) != 0 {
		t.Fatalf("blocked=%+v", step)
	}
	got := ""
	for _, f := range step.Findings {
		got += string(f.Kind) + ":" + f.Subject + ";"
	}
	if got != "foreign_order:ETHUSDT/m1;foreign_position:SOLUSDT;position_mismatch:BTCUSDT/dust;" {
		t.Fatalf("findings=%s", got)
	}
	manual := closeInput(t)
	manual.Inventory.Positions[0].Size = dec(t, "0.5") // ручная докупка к позиции стратегии
	if step := NextCloseAll(manual); step.Phase != CloseAllBlocked || len(step.Close) != 0 {
		t.Fatalf("manual exposure must not be closed: %+v", step)
	}
	for _, positions := range [][]model.AccountPosition{nil, {{Symbol: "BTCUSDT", Size: model.Zero()}}} {
		in := closeInput(t)
		in.Inventory.Positions = positions
		if step := NextCloseAll(in); step.Phase != CloseAllBlocked || len(step.Findings) != 1 || step.Findings[0].Kind != FindingPositionMismatch {
			t.Fatalf("ledger remainder must block CLOSED: %+v", step)
		}
	}
}

// TestCloseAllOpeningSettlement запрещает закрытия и CLOSED до подтверждения всех входов.
func TestCloseAllOpeningSettlement(t *testing.T) {
	for _, l := range []Lifecycle{
		{}, newOrder(t), apply(t, newOrder(t), Evidence{Kind: EvidenceSent}),
		apply(t, newOrder(t), Evidence{Kind: EvidenceTimeout}, Evidence{Kind: EvidenceNotFound}),
		apply(t, newOrder(t), Evidence{Kind: EvidenceAccepted, OrderID: "o1"}),
		apply(t, newOrder(t), fill(t, "partial", "0.004")),
		apply(t, newOrder(t), status(t, "PartiallyFilledCanceled", "0.004")),
	} {
		for _, flat := range []bool{false, true} {
			in := closeInput(t)
			in.Openings = []Lifecycle{apply(t, newOrder(t), status(t, "Cancelled", "0")), l}
			if flat {
				in.Inventory.Positions = nil
			}
			if step := NextCloseAll(in); step.Phase != CloseAllVerifying || len(step.Close)+len(step.Cancel) != 0 {
				t.Fatalf("unresolved opening %s flat=%v: %+v", l.State(), flat, step)
			}
		}
	}
	in := closeInput(t)
	in.Openings = []Lifecycle{apply(t, newOrder(t), status(t, "PartiallyFilledCanceled", "0.004"), fill(t, "partial", "0.004"))}
	if step := NextCloseAll(in); step.Phase != CloseAllClosing {
		t.Fatalf("settled opening must allow closing: %+v", step)
	}
	in.Inventory.Positions = nil
	in.Ledger["BTCUSDT"] = model.Zero()
	if step := NextCloseAll(in); step.Phase != CloseAllClosed {
		t.Fatalf("flat settled account: %+v", step)
	}
}

// TestCloseAllTracksClose сохраняет активное закрытие, но отменяет другую заявку того же символа.
func TestCloseAllTracksClose(t *testing.T) {
	l, err := NewLifecycle("cm-close", dec(t, "0.01"))
	if err != nil {
		t.Fatal(err)
	}
	for _, evidence := range [][]Evidence{
		{Evidence{Kind: EvidenceSent}, {Kind: EvidenceTimeout}},
		{status(t, "New", "0")}, {fill(t, "partial", "0.004")}, {fill(t, "full", "0.01")},
	} {
		in := closeInput(t)
		in.Closes["BTCUSDT"] = apply(t, l, evidence...)
		in.Inventory.Orders = []model.AccountOrder{{OrderID: "o1", OrderLinkID: "cm-close", Symbol: "BTCUSDT", Side: "Sell", ReduceOnly: true}}
		if step := NextCloseAll(in); step.Phase != CloseAllVerifying || len(step.Close)+len(step.Cancel) != 0 {
			t.Fatalf("must await own close: %+v", step)
		}
		in.Inventory.Orders = append(in.Inventory.Orders, model.AccountOrder{OrderID: "o2", OrderLinkID: "cm-open", Symbol: "BTCUSDT"})
		if step := NextCloseAll(in); step.Phase != CloseAllCancelling || len(step.Cancel) != 1 || step.Cancel[0].OrderID != "o2" {
			t.Fatalf("cancel only the opening: %+v", step)
		}
	}
}
