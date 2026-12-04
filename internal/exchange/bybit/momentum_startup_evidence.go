package bybit

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

var (
	// ErrStartupEvidenceUnavailable означает, что единый набор ответов источников не получен.
	ErrStartupEvidenceUnavailable = errors.New("startup evidence unavailable")
	// ErrStartupEvidenceLimit означает исчерпание общего бюджета страниц или строк истории.
	ErrStartupEvidenceLimit = errors.New("startup evidence history limit exceeded")
)

// StartupEvidenceRequest задаёт символы исполнений, UTC-период [Start, End) и бюджет всех лент истории.
type StartupEvidenceRequest struct {
	Start, End           time.Time
	Symbols              []string
	MaxPages, MaxRecords int
}

// StartupEvidence содержит исчерпанные ответы API. Пустая история не доказывает отсутствия исполнения.
type StartupEvidence struct {
	Inventory                         model.AccountInventory
	Executions                        []ExecutionRecord
	Transactions                      []TransactionRecord
	Start, End, OldestServerTime      time.Time
	Symbols                           []string
	Windows, HistoryPages, RawRecords int
}

// ReadMomentumStartupEvidence читает все USDT-linear позиции и заявки, затем запрошенные ленты истории.
// Windows считает смежные интервалы, исчерпанные по всем лентам. Срок хранения истории устанавливается отдельно.
func (c *Client) ReadMomentumStartupEvidence(ctx context.Context, req StartupEvidenceRequest) (StartupEvidence, error) {
	if c == nil || ctx == nil || !req.valid() {
		return StartupEvidence{}, ErrInvalidArgument
	}
	if err := ctx.Err(); err != nil {
		return StartupEvidence{}, errors.Join(ErrStartupEvidenceUnavailable, err)
	}
	inv, err := c.GetMomentumAccountInventory(ctx)
	if err != nil {
		return StartupEvidence{}, fmt.Errorf("inventory: %w", errors.Join(ErrStartupEvidenceUnavailable, err))
	}
	if inv.Orders == nil || inv.Positions == nil || inv.ServerTime.Before(req.End.Add(-time.Millisecond)) {
		return StartupEvidence{}, fmt.Errorf("inventory: %w", errors.Join(ErrStartupEvidenceUnavailable, ErrHistoryData))
	}
	snapshot := StartupEvidence{Inventory: inv, Start: req.Start.UTC(), End: req.End.UTC(),
		Symbols: slices.Clone(req.Symbols), OldestServerTime: inv.ServerTime}
	slices.Sort(snapshot.Symbols)
	executions := map[string]ExecutionRecord{}
	transactions := map[string]TransactionRecord{}
	for start := snapshot.Start; start.Before(snapshot.End); {
		next := start.Add(7 * 24 * time.Hour)
		if next.After(snapshot.End) {
			next = snapshot.End
		}
		window := HistoryWindow{Start: start, End: next.Add(-time.Millisecond)}
		for _, symbol := range snapshot.Symbols {
			fetch := func(ctx context.Context, w HistoryWindow) (HistoryPage[ExecutionRecord], error) {
				return c.MomentumExecutions(ctx, symbol, w)
			}
			err := readEvidencePages(ctx, req, &snapshot, window, fetch, func(row ExecutionRecord) error {
				if prev, ok := executions[row.ExecutionID]; ok && !sameExecution(prev, row) {
					return ErrHistoryData
				}
				executions[row.ExecutionID] = row
				return nil
			})
			if err != nil {
				return StartupEvidence{}, fmt.Errorf("executions %s: %w", symbol, errors.Join(ErrStartupEvidenceUnavailable, err))
			}
		}
		err := readEvidencePages(ctx, req, &snapshot, window, c.MomentumTransactions, func(row TransactionRecord) error {
			if prev, ok := transactions[row.ID]; ok && !sameTransaction(prev, row) {
				return ErrHistoryData
			}
			transactions[row.ID] = row
			return nil
		})
		if err != nil {
			return StartupEvidence{}, fmt.Errorf("transactions: %w", errors.Join(ErrStartupEvidenceUnavailable, err))
		}
		snapshot.Windows++
		start = next
	}
	for _, id := range slices.Sorted(maps.Keys(executions)) {
		snapshot.Executions = append(snapshot.Executions, executions[id])
	}
	for _, id := range slices.Sorted(maps.Keys(transactions)) {
		snapshot.Transactions = append(snapshot.Transactions, transactions[id])
	}
	if err := ctx.Err(); err != nil {
		return StartupEvidence{}, errors.Join(ErrStartupEvidenceUnavailable, err)
	}
	return snapshot, nil
}

// valid проверяет представимость точных миллисекунд в протоколе V5 и однозначность списка символов.
func (r StartupEvidenceRequest) valid() bool {
	if !r.End.After(r.Start) || r.Start.UnixMilli() <= 0 || !time.UnixMilli(r.Start.UnixMilli()).Equal(r.Start) ||
		!time.UnixMilli(r.End.UnixMilli()).Equal(r.End) || len(r.Symbols) == 0 || r.MaxPages < 1 || r.MaxRecords < 1 {
		return false
	}
	seen := make(map[string]bool, len(r.Symbols))
	for _, symbol := range r.Symbols {
		if !markPriceSymbolPattern.MatchString(symbol) || !strings.HasSuffix(symbol, "USDT") || len(symbol) <= 4 || seen[symbol] {
			return false
		}
		seen[symbol] = true
	}
	return true
}

// readEvidencePages требует терминальный курсор в каждой ленте и учитывает повторы строк в общем бюджете.
func readEvidencePages[T any](ctx context.Context, req StartupEvidenceRequest, snapshot *StartupEvidence, window HistoryWindow,
	fetch func(context.Context, HistoryWindow) (HistoryPage[T], error), keep func(T) error) error {
	seen := map[string]bool{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if snapshot.HistoryPages >= req.MaxPages {
			return ErrStartupEvidenceLimit
		}
		page, err := fetch(ctx, window)
		if err != nil {
			return err
		}
		if page.Items == nil || page.ServerTime.Before(window.End) || page.ServerTime.After(time.Now()) || seen[page.NextCursor] {
			return ErrHistoryData
		}
		if len(page.Items) > req.MaxRecords-snapshot.RawRecords {
			return ErrStartupEvidenceLimit
		}
		for _, row := range page.Items {
			if err := keep(row); err != nil {
				return err
			}
		}
		snapshot.HistoryPages++
		snapshot.RawRecords += len(page.Items)
		if page.ServerTime.Before(snapshot.OldestServerTime) {
			snapshot.OldestServerTime = page.ServerTime
		}
		if page.NextCursor == "" {
			return nil
		}
		seen[page.NextCursor] = true
		window.Cursor = page.NextCursor
	}
}

// sameExecution проверяет совпадение значимых полей повторного события, сохраняя неторговые события отдельно.
func sameExecution(a, b ExecutionRecord) bool {
	if a.Symbol != b.Symbol || a.OrderID != b.OrderID || a.OrderLinkID != b.OrderLinkID || a.ExecType != b.ExecType ||
		a.IsTrade != b.IsTrade || !a.At.Equal(b.At) {
		return false
	}
	return !a.IsTrade || a.Fill.Side == b.Fill.Side && equalBrokerAmount(a.Fill.Quantity, b.Fill.Quantity) &&
		equalBrokerAmount(a.Fill.ExecutionPrice, b.Fill.ExecutionPrice) && equalBrokerAmount(a.Fill.FeeUSDT, b.Fill.FeeUSDT)
}

// sameTransaction сравнивает денежные поля повторной транзакции в точной арифметике.
func sameTransaction(a, b TransactionRecord) bool {
	return a.TradeAmountsPresent == b.TradeAmountsPresent && a.Type == b.Type && a.Symbol == b.Symbol && a.OrderLinkID == b.OrderLinkID && a.TradeID == b.TradeID &&
		a.At.Equal(b.At) && equalBrokerAmount(a.CashFlow, b.CashFlow) && equalBrokerAmount(a.Funding, b.Funding) &&
		equalBrokerAmount(a.Fee, b.Fee) && equalBrokerAmount(a.Change, b.Change)
}

// equalBrokerAmount сравнивает точные значения независимо от записи нуля или масштаба числа.
func equalBrokerAmount(a, b model.Decimal) bool {
	cmp, err := a.Cmp(b)
	return err == nil && cmp == 0
}
