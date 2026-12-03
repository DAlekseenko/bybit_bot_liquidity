package bybit

import (
	"context"
	"errors"
	"net/url"
	"time"

	"bybit_bot_liquidity/internal/momentum/model"
)

// ErrSymbolFacts означает, что источник не подтвердил полный набор фактов символа Testnet.
var ErrSymbolFacts = errors.New("testnet symbol facts unavailable")

// MomentumSymbolFacts объединяет отдельные наблюдения биржи по одному perpetual.
type MomentumSymbolFacts struct {
	Symbol, Status                             string
	QtyStep, MinQty, MaxMarketQty, MinNotional model.Decimal
	MarkPrice                                  model.Decimal
	RulesTime, MarkTime                        time.Time
	Position                                   model.AccountPosition
}

// GetMomentumSymbolFacts читает публичные правила и mark, затем подписанную позицию по symbol.
func (c *Client) GetMomentumSymbolFacts(ctx context.Context, symbol string) (MomentumSymbolFacts, error) {
	if ctx == nil || c == nil || !markPriceSymbolPattern.MatchString(symbol) {
		return MomentumSymbolFacts{}, ErrInvalidArgument
	}
	reader, err := c.momentumPrivateReader()
	if err != nil {
		return MomentumSymbolFacts{}, err
	}
	if err := ctx.Err(); err != nil {
		return MomentumSymbolFacts{}, err
	}
	query := url.Values{"category": {linearCategory}, "symbol": {symbol}}
	var instruments momentumPage[struct {
		Symbol   string        `json:"symbol"`
		Status   string        `json:"status"`
		Contract string        `json:"contractType"`
		Settle   string        `json:"settleCoin"`
		Quote    string        `json:"quoteCoin"`
		Lot      lotSizeFilter `json:"lotSizeFilter"`
	}]
	stamp, err := reader.get(ctx, "/v5/market/instruments-info", query, &instruments)
	if err != nil || stamp <= 0 || instruments.Category != linearCategory || instruments.List == nil || len(*instruments.List) != 1 ||
		instruments.NextPageCursor == nil || *instruments.NextPageCursor != "" {
		return MomentumSymbolFacts{}, errors.Join(ErrSymbolFacts, ctx.Err())
	}
	item := (*instruments.List)[0]
	if item.Symbol != symbol || item.Contract != "LinearPerpetual" || item.Settle != "USDT" || item.Quote != "USDT" || item.Status == "" {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	facts := MomentumSymbolFacts{Symbol: symbol, Status: item.Status, RulesTime: time.UnixMilli(stamp).UTC()}
	if facts.QtyStep, err = model.ParsePrice(item.Lot.QtyStep); err != nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	if facts.MinQty, err = model.ParsePrice(item.Lot.MinOrderQty); err != nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	if facts.MaxMarketQty, err = model.ParsePrice(item.Lot.MaxMarketOrderQty); err != nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	if facts.MinNotional, err = model.ParseQty(item.Lot.MinNotionalValue); err != nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	aligned, err := model.FloorQty(facts.MaxMarketQty, facts.QtyStep)
	if err != nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	if cmp, err := aligned.Cmp(facts.MinQty); err != nil || cmp < 0 {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}

	var tickers tickerResult
	stamp, err = reader.get(ctx, "/v5/market/tickers", query, &tickers)
	if err != nil || stamp <= 0 || tickers.Category != linearCategory || len(tickers.List) != 1 || tickers.List[0].Symbol != symbol {
		return MomentumSymbolFacts{}, errors.Join(ErrSymbolFacts, ctx.Err())
	}
	facts.MarkTime = time.UnixMilli(stamp).UTC()
	if facts.MarkPrice, err = model.ParsePrice(tickers.List[0].MarkPrice); err != nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}

	var positions momentumPage[struct {
		momentumPositionItem
		ExplicitSide *string `json:"side"`
	}]
	server, err := reader.momentumSignedGet(ctx, "/v5/position/list", query, &positions)
	if err != nil || positions.Category != linearCategory || positions.List == nil || len(*positions.List) != 1 || positions.NextPageCursor == nil || *positions.NextPageCursor != "" {
		return MomentumSymbolFacts{}, errors.Join(ErrSymbolFacts, ctx.Err())
	}
	position := (*positions.List)[0]
	if position.Symbol != symbol || position.ExplicitSide == nil {
		return MomentumSymbolFacts{}, ErrSymbolFacts
	}
	position.Side = *position.ExplicitSide
	facts.Position, err = parseMomentumPosition(position.momentumPositionItem, server)
	if err != nil || ctx.Err() != nil {
		return MomentumSymbolFacts{}, errors.Join(ErrSymbolFacts, ctx.Err())
	}
	return facts, nil
}
