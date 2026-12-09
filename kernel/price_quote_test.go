package kernel

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"nofx/market"
	"nofx/store"
)

func mockPositionQuoteFailure(t *testing.T) {
	t.Helper()
	old := fetchStrategyQuote
	fetchStrategyQuote = func(string, string) (*market.Quote, error) { return nil, fmt.Errorf("offline") }
	t.Cleanup(func() { fetchStrategyQuote = old })
}

func TestPositionQuoteOverridesOnlyPriceAndUsesPositionSnapshot(t *testing.T) {
	mockPositionQuoteFailure(t)
	ctx := &Context{Positions: []PositionInfo{{Symbol: "SOLUSDT", MarkPrice: 95.87, MarkObservedAt: time.Now().UnixMilli(), MarkPriceTime: time.Now().UnixMilli()}}, MarketDataMap: map[string]*market.Data{"SOLUSDT": {Symbol: "SOLUSDT", CurrentPrice: 96.48, IndicatorPrice: 96.48, CurrentEMA20: 94, IndicatorAsOf: time.Now(), IndicatorTimeframe: "1m", TimeframeData: map[string]*market.TimeframeSeriesData{"1m": {Timeframe: "1m", AsOf: time.Now(), Klines: []market.KlineBar{{Time: 1, Close: 96.48}}}}}}}
	original := ctx.MarketDataMap["SOLUSDT"]
	alignPositionQuotes(ctx, "binance_paper")
	d := ctx.MarketDataMap["SOLUSDT"]
	if d.CurrentPrice != 95.87 || d.Quote == nil || d.Quote.Price != 95.87 {
		t.Fatalf("position price mismatch: %+v", d)
	}
	if d.IndicatorPrice != 96.48 || d.CurrentEMA20 != 94 || d.TimeframeData["1m"].Klines[0].Close != 96.48 || original.CurrentPrice != 96.48 {
		t.Fatal("position mark mutated candle or indicator data")
	}
	cfg := store.GetDefaultStrategyConfig("en")
	prompt := NewStrategyEngine(&cfg).BuildUserPrompt(ctx)
	if !strings.Contains(prompt, "current_price = 95.8700") || !strings.Contains(prompt, "indicator_close = 96.4800") || !strings.Contains(prompt, "quote_source = account_position_mark") {
		t.Fatalf("price basis not explicit:\n%s", prompt)
	}
	if strings.Contains(prompt, "current_price = 96.4800") {
		t.Fatal("candle close mislabeled current price")
	}
}

func TestStalePositionStillManageableButOpeningGateFailsClosed(t *testing.T) {
	mockPositionQuoteFailure(t)
	now := time.Now()
	ctx := &Context{Positions: []PositionInfo{{Symbol: "SOLUSDT", MarkPrice: 95.87, MarkObservedAt: now.Add(-market.QuoteMaxAge - time.Minute).UnixMilli(), MarkPriceTime: now.Add(-market.QuoteMaxAge - time.Minute).UnixMilli()}}, MarketDataMap: map[string]*market.Data{"SOLUSDT": {IndicatorPrice: 96, IndicatorAsOf: now.Add(-time.Hour), IndicatorTimeframe: "1m", IndicatorIssue: "stale candle timestamp"}}}
	alignPositionQuotes(ctx, "binance_paper")
	d := ctx.MarketDataMap["SOLUSDT"]
	if d.CurrentPrice != 95.87 || d.Quote.Fresh(now) || d.OpeningAllowed(now) {
		t.Fatalf("stale position quote misrepresented: %+v", d)
	}
	decisions := []Decision{{Symbol: "SOLUSDT", Action: "open_long"}, {Symbol: "SOLUSDT", Action: "close_long"}}
	blockUnsafeOpenings(decisions, ctx, "binance_paper", now)
	if decisions[0].Action != "wait" || decisions[1].Action != "close_long" {
		t.Fatalf("open/exit policy: %+v", decisions)
	}
}

func TestCandleFailureRetainsExistingPositionPrompt(t *testing.T) {
	mockPositionQuoteFailure(t)
	ctx := &Context{Positions: []PositionInfo{{Symbol: "SOLUSDT", Side: "long", MarkPrice: 95.87, MarkObservedAt: time.Now().UnixMilli(), MarkPriceTime: time.Now().UnixMilli(), EntryPrice: 90, UnrealizedPnL: 5}}, MarketDataMap: map[string]*market.Data{}}
	alignPositionQuotes(ctx, "binance_paper")
	cfg := store.GetDefaultStrategyConfig("en")
	prompt := NewStrategyEngine(&cfg).BuildUserPrompt(ctx)
	if !strings.Contains(prompt, "Entry 90.0000 Current 95.8700") || !strings.Contains(prompt, "candles unavailable") {
		t.Fatalf("position disappeared without candles: %s", prompt)
	}
}

func TestRefreshAfterModelLatencyPreservesIndicatorsAndCloseSnapshot(t *testing.T) {
	old := fetchStrategyQuote
	defer func() { fetchStrategyQuote = old }()
	now := time.Now()
	fetchStrategyQuote = func(string, string) (*market.Quote, error) {
		return &market.Quote{Price: 102, Source: "test", AsOf: now, ObservedAt: now}, nil
	}
	original := &market.Data{CurrentPrice: 100, IndicatorPrice: 99, IndicatorAsOf: now, IndicatorTimeframe: "1m", Quote: &market.Quote{Price: 100, AsOf: now.Add(-time.Minute), ObservedAt: now.Add(-time.Minute)}}
	closeOnly := &market.Data{CurrentPrice: 88}
	ctx := &Context{MarketDataMap: map[string]*market.Data{"SOLUSDT": original, "ETHUSDT": closeOnly}}
	decisions := []Decision{{Symbol: "SOLUSDT", Action: "open_long"}, {Symbol: "ETHUSDT", Action: "close_long"}}
	refreshOpeningQuotes(decisions, ctx, "binance_paper")
	blockUnsafeOpenings(decisions, ctx, "binance_paper", now)
	if decisions[0].Action != "open_long" || ctx.MarketDataMap["SOLUSDT"].CurrentPrice != 102 {
		t.Fatal("fresh entry blocked")
	}
	if original.CurrentPrice != 100 || ctx.MarketDataMap["SOLUSDT"].IndicatorPrice != 99 || ctx.MarketDataMap["ETHUSDT"] != closeOnly {
		t.Fatal("refresh mutated analysis/exit snapshots")
	}
	fetchStrategyQuote = func(string, string) (*market.Quote, error) { return nil, fmt.Errorf("offline") }
	refreshOpeningQuotes(decisions, ctx, "binance_paper")
	blockUnsafeOpenings(decisions, ctx, "binance_paper", now)
	if decisions[0].Action != "wait" || decisions[1].Action != "close_long" {
		t.Fatal("failed quote did not fail closed")
	}
}

func TestHeldQuoteUsesPublicTimestampWithoutChangingPnL(t *testing.T) {
	old := fetchStrategyQuote
	defer func() { fetchStrategyQuote = old }()
	now := time.Now()
	calls := 0
	fetchStrategyQuote = func(symbol, exchange string) (*market.Quote, error) {
		calls++
		if symbol != "BANUSDT" || exchange != "binance_paper" {
			t.Fatalf("wrong route %s %s", symbol, exchange)
		}
		return &market.Quote{Price: 0.056, Source: "binance_paper:public_mark_price", AsOf: now, ObservedAt: now}, nil
	}
	original := &market.Data{Symbol: "BANUSDT", IndicatorPrice: 0.055, IndicatorAsOf: now, IndicatorTimeframe: "15m"}
	ctx := &Context{Positions: []PositionInfo{{Symbol: "BANUSDT", Side: "long", EntryPrice: 0.054, MarkPrice: 0.0554, MarkObservedAt: now.UnixMilli(), UnrealizedPnL: 1.92}}, MarketDataMap: map[string]*market.Data{"BANUSDT": original}}
	refreshPositionQuotes(ctx, "binance_paper")
	alignPositionQuotes(ctx, "binance_paper")
	cfg := store.GetDefaultStrategyConfig("en")
	prompt := NewStrategyEngine(&cfg).BuildUserPrompt(ctx)
	data := ctx.MarketDataMap["BANUSDT"]
	if !data.OpeningAllowed(now) || data.CurrentPrice != 0.056 || data.IndicatorPrice != 0.055 {
		t.Fatalf("bad held quote %+v", data)
	}
	if ctx.Positions[0].MarkPrice != 0.0554 || ctx.Positions[0].UnrealizedPnL != 1.92 || original.Quote != nil {
		t.Fatal("account or indicator snapshot mutated")
	}
	if !strings.Contains(prompt, "Current 0.0554") || !strings.Contains(prompt, "current_price = 0.0560") || !strings.Contains(prompt, "opening_allowed = true") {
		t.Fatalf("unclear quote bases: %s", prompt)
	}
	if calls != 1 {
		t.Fatalf("prompt rendering refetched quote: %d", calls)
	}
}

func TestHeldQuoteFailureCannotAuthorizeOpeningEvenWithFreshAccountTimestamp(t *testing.T) {
	mockPositionQuoteFailure(t)
	now := time.Now()
	ctx := &Context{Positions: []PositionInfo{{Symbol: "BANUSDT", MarkPrice: 0.055, MarkPriceTime: now.UnixMilli(), MarkObservedAt: now.UnixMilli()}}, MarketDataMap: map[string]*market.Data{"BANUSDT": {IndicatorAsOf: now, IndicatorTimeframe: "15m"}}}
	refreshPositionQuotes(ctx, "binance")
	alignPositionQuotes(ctx, "binance")
	if ctx.MarketDataMap["BANUSDT"].OpeningAllowed(now) {
		t.Fatal("account fallback authorized an opening")
	}
	decisions := []Decision{{Symbol: "BANUSDT", Action: "open_long"}, {Symbol: "BANUSDT", Action: "close_long"}, {Symbol: "BANUSDT", Action: "hold"}}
	blockUnsafeOpenings(decisions, ctx, "binance", now)
	if decisions[0].Action != "wait" || decisions[1].Action != "close_long" || decisions[2].Action != "hold" {
		t.Fatalf("unsafe fallback decisions %+v", decisions)
	}
}
