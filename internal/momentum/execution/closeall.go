package execution

import (
	"sort"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

// CloseAllPhase — фаза команды close_all_and_halt.
type CloseAllPhase string

// Фазы: сначала halt, потом отмена своих заявок, закрытие, проверка нуля.
const (
	CloseAllPersistHalt CloseAllPhase = "PERSIST_HALT" // сохранить HALTED до любых действий
	CloseAllCancelling  CloseAllPhase = "CANCELLING"   // отменить свои активные заявки
	CloseAllClosing     CloseAllPhase = "CLOSING"      // отправить reduce-only закрытия
	CloseAllVerifying   CloseAllPhase = "VERIFYING"    // ждать fills/подтверждения нуля
	CloseAllClosed      CloseAllPhase = "CLOSED"
	CloseAllBlocked     CloseAllPhase = "BLOCKED" // нужна ручная сверка; не CLOSED
)

// CloseAllInput — состояние счёта и уже отправленных закрытий.
type CloseAllInput struct {
	Halted    bool          // control_revisions уже HALTED
	Now       time.Time     // часы вызывающего кода
	MaxAge    time.Duration // предельный возраст серверного инвентаря
	Namespace string
	Symbols   []string // universe стратегии: закрываются только эти позиции
	Inventory model.AccountInventory
	MinQty    map[string]model.Decimal // минимальный объём закрытия по символу
	Ledger    map[string]model.Decimal // прочитанный разреженный ledger: пустая карта подтверждает ноль
	Closes    map[string]Lifecycle     // последнее закрытие по символу
	Openings  []Lifecycle              // все сохранённые входы; до закрытий требуется урегулировать каждый
}

// CloseOrder — reduce-only закрытие позиции символа на её текущий размер.
type CloseOrder struct {
	Symbol   string
	Quantity model.Decimal
}

// CloseAllStep — решение команды; повтор с тем же состоянием даёт тот же шаг.
type CloseAllStep struct {
	Phase    CloseAllPhase
	Cancel   []model.AccountOrder
	Close    []CloseOrder
	Findings []Finding
}

// NextCloseAll выводит шаг close_all_and_halt. HALTED сохраняется до действий;
// свои заявки на вход отменяются и урегулируются до закрытий; закрываются только позиции
// universe стратегии и только при совпадении размера с ledger; чужие позиции,
// ручные докупки и заявки лишь попадают в Findings. CLOSED —
// только когда биржа подтверждает нулевые позиции, своих заявок нет, все
// входы и закрытия урегулированы и расхождений нет; dust и неизвестный исход не CLOSED.
// Закрытие не повторяется, пока предыдущее по символу не урегулировано.
func NextCloseAll(in CloseAllInput) CloseAllStep {
	if !in.Halted {
		return CloseAllStep{Phase: CloseAllPersistHalt}
	}
	var step CloseAllStep
	inFlight := false
	activeCloses := map[string]bool{}
	positions := map[string]bool{}
	universe, missing := in.evidenceScope()
	if missing != "" {
		step.Phase = CloseAllBlocked
		step.find(FindingInvalidInput, missing)
		return step
	}
	for _, o := range in.Inventory.Orders {
		if model.OrderOwnedBy(o, in.Namespace) {
			if l, ok := in.Closes[o.Symbol]; ok && l.valid() && l.orderLinkID == o.OrderLinkID &&
				(l.OrderID() == "" || l.OrderID() == o.OrderID) && o.ReduceOnly && o.Side == "Sell" {
				// Уже отправленное закрытие ждём, не отменяем; активный снимок ещё не доказывает ноль.
				inFlight = true
				activeCloses[o.Symbol] = true
				continue
			}
			step.Cancel = append(step.Cancel, o)
		} else {
			step.find(FindingForeignOrder, o.Symbol+"/"+o.OrderID)
		}
	}
	if len(step.Cancel) > 0 {
		step.Phase = CloseAllCancelling
		step.sortFindings()
		return step
	}
	for _, l := range in.Openings {
		if !l.Settled() {
			step.Phase = CloseAllVerifying
			step.sortFindings()
			return step
		}
	}
	for _, l := range in.Closes {
		if !l.Settled() {
			inFlight = true
		}
	}
	for _, p := range in.Inventory.Positions {
		size, err := p.Size.Cmp(model.Zero())
		if err != nil {
			step.find(FindingPositionMismatch, p.Symbol)
			continue
		}
		if size == 0 {
			continue
		}
		positions[p.Symbol] = true
		if activeCloses[p.Symbol] {
			continue
		}
		if !universe[p.Symbol] {
			step.find(FindingForeignPosition, p.Symbol)
			continue
		}
		if l, ok := in.Closes[p.Symbol]; ok && !l.Settled() {
			continue
		}
		owned, ok := in.Ledger[p.Symbol]
		if same, err := p.Size.Cmp(owned); !ok || err != nil || same != 0 {
			// Ручная позиция или докупка: биржевой размер не равен ledger — не закрываем.
			step.find(FindingPositionMismatch, p.Symbol)
		} else if min, ok := in.MinQty[p.Symbol]; !ok || p.Side != "Buy" {
			step.find(FindingPositionMismatch, p.Symbol)
		} else if below, err := p.Size.Cmp(min); err != nil || below < 0 {
			step.find(FindingPositionMismatch, p.Symbol+"/dust")
		} else {
			step.Close = append(step.Close, CloseOrder{Symbol: p.Symbol, Quantity: p.Size})
		}
	}
	for symbol, qty := range in.Ledger {
		if size, err := qty.Cmp(model.Zero()); !positions[symbol] && (err != nil || size != 0) {
			step.find(FindingPositionMismatch, symbol)
		}
	}
	step.sortFindings()
	switch {
	case len(step.Close) > 0:
		step.Phase = CloseAllClosing
	case inFlight:
		step.Phase = CloseAllVerifying
	case len(step.Findings) > 0:
		step.Phase = CloseAllBlocked
	default:
		step.Phase = CloseAllClosed
	}
	return step
}

// evidenceScope проверяет полноту снимка до выбора любого действия и возвращает область стратегии.
func (in CloseAllInput) evidenceScope() (map[string]bool, string) {
	switch {
	case in.Namespace == "" || strings.TrimSpace(in.Namespace) != in.Namespace:
		return nil, "namespace"
	case len(in.Symbols) == 0:
		return nil, "symbols"
	case in.Now.IsZero() || in.MaxAge <= 0:
		return nil, "freshness_policy"
	case in.Inventory.ServerTime.IsZero():
		return nil, "inventory_time"
	case in.Inventory.ServerTime.After(in.Now):
		return nil, "inventory_future"
	case in.Inventory.ServerTime.Before(in.Now.Add(-in.MaxAge)):
		return nil, "inventory_stale"
	case in.Inventory.Positions == nil:
		return nil, "positions"
	case in.Inventory.Orders == nil:
		return nil, "orders"
	case in.Ledger == nil:
		return nil, "ledger"
	case in.Openings == nil:
		return nil, "openings"
	case in.Closes == nil:
		return nil, "closes"
	}
	universe := make(map[string]bool, len(in.Symbols))
	for _, symbol := range in.Symbols {
		if symbol == "" || strings.TrimSpace(symbol) != symbol || universe[symbol] {
			return nil, "symbols"
		}
		universe[symbol] = true
	}
	for symbol, qty := range in.Ledger {
		if sign, err := qty.Cmp(model.Zero()); err != nil || sign < 0 || (sign != 0 && !universe[symbol]) {
			return nil, "ledger"
		}
	}
	for _, l := range in.Openings {
		if !l.valid() {
			return nil, "openings"
		}
	}
	for symbol, l := range in.Closes {
		if !universe[symbol] || !l.valid() {
			return nil, "closes"
		}
	}
	return universe, ""
}

// find добавляет расхождение.
func (s *CloseAllStep) find(kind FindingKind, subject string) {
	s.Findings = append(s.Findings, Finding{Kind: kind, Subject: subject})
}

// sortFindings упорядочивает расхождения для детерминированного отчёта.
func (s *CloseAllStep) sortFindings() {
	sort.Slice(s.Findings, func(i, j int) bool {
		a, b := s.Findings[i], s.Findings[j]
		return a.Kind < b.Kind || (a.Kind == b.Kind && a.Subject < b.Subject)
	})
}
