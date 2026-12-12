package trader

import (
	"errors"
	"fmt"
	"math"
	"nofx/kernel"
	"nofx/logger"
	"nofx/market"
	"nofx/store"
	"strings"
	"time"
)

var openingCandles = market.GetWithTimeframesFor
var openingQuote = market.GetReferenceQuote
var openingCandleRetryWait = time.Sleep

var openingCandleRetryDelays = []time.Duration{
	time.Second,
	2 * time.Second,
	3 * time.Second,
	3 * time.Second,
}

func fetchOpeningCandles(symbol, exchange string, timeframes []string, primaryTimeframe string, count int) (*market.Data, error) {
	for attempt := 0; ; attempt++ {
		data, err := openingCandles(symbol, exchange, timeframes, primaryTimeframe, count)
		if !errors.Is(err, market.ErrPrimaryTimeframeCandlesEmpty) || attempt >= len(openingCandleRetryDelays) {
			return data, err
		}

		delay := openingCandleRetryDelays[attempt]
		logger.Infof("⚠️ Primary %s candles are empty for %s, retrying in %s (%d/%d)",
			primaryTimeframe, symbol, delay, attempt+1, len(openingCandleRetryDelays))
		openingCandleRetryWait(delay)
	}
}

// entrySlipAllowance is the adverse entry move the quote-time reward/risk check
// must survive. The quote is not a fill: a plan that only clears the configured
// ratio AT the quote fails the post-fill re-check after ordinary slippage, and
// the position is opened and then emergency-closed for nothing. Observed on the
// server: ZEC short, quote 772.40 -> ratio 2.051 passed, fill 771.83 -> 1.995
// failed and was closed (decision 2925); UNI long did the same at 2.036.
//
// 0.1% of entry is several times the paper venue's 0.02% market slippage and
// still below every opening that actually succeeded there (lowest 2.080), so it
// separates the openings that could not hold from the ones that did. It is a
// headroom requirement on the PLAN, not a change to the configured ratio: the
// post-fill check stays exactly as strict.
const entrySlipAllowance = 0.001

// worstEntryRatio is the net reward/risk the plan would have if it filled
// entrySlipAllowance worse than the quote: a long fills higher, a short lower.
// The quote-time check requires THIS to reach the configured ratio, which is
// exactly the condition the post-fill re-check applies, evaluated at the worst
// entry the allowance covers. (An earlier draft scaled the configured ratio
// instead; that is only an approximation and let some plans that sat on the
// bar fall just short at the worst entry.)
func worstEntryRatio(price, stop, take, cost float64, short bool) float64 {
	worst := price * (1 + entrySlipAllowance)
	if short {
		worst = price * (1 - entrySlipAllowance)
	}
	risk := math.Abs(worst-stop)/worst + cost
	if risk <= 0 {
		return 0
	}
	return (math.Abs(take-worst)/worst - cost) / risk
}

func positiveBudget(v, fallback float64) float64 {
	if v == 0 {
		return fallback
	}
	return v
}

// sizeOpening computes a notional ceiling from actual stop distance including
// costs. Available balance and configured book margin are independent ceilings.
func sizeOpening(d *kernel.Decision, r store.RiskControlConfig, equity, available, usedMargin, bookRisk, price float64, signalManaged bool) error {
	for _, v := range []float64{equity, available, usedMargin, bookRisk, price, d.PositionSizeUSD, d.StopLoss, d.TakeProfit, r.MaxMarginUsage, r.MaxTradeRiskPct, r.MaxPortfolioRiskPct, r.TradingCostPct, r.MinRiskRewardRatio, r.MinPositionSize, r.MaxDailyLossPct, r.MaxAccountDrawdownPct, r.MinStopATR, r.MaxStopATR} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return fmt.Errorf("invalid opening risk input")
		}
	}
	if equity <= 0 || price <= 0 || d.PositionSizeUSD <= 0 || d.Leverage <= 0 {
		return fmt.Errorf("opening requires positive equity, quote, size and leverage")
	}
	if err := validateProtectionPrices(d.Action, price, d.StopLoss, d.TakeProfit, signalManaged); err != nil {
		return err
	}
	cost := positiveBudget(r.TradingCostPct, 0.15) / 100
	distance := math.Abs(price-d.StopLoss) / price
	riskPerDollar := distance + cost
	if !signalManaged {
		reward := math.Abs(d.TakeProfit-price)/price - cost
		if reward <= 0 || reward/riskPerDollar < r.MinRiskRewardRatio {
			return markTradeActionBlocked(fmt.Errorf("net reward/risk %.3f below configured %.3f after costs", reward/riskPerDollar, r.MinRiskRewardRatio))
		}
		// The quote is not a fill. Require the plan to keep the configured
		// ratio even at an adverse entry, so a plan that would fail the
		// post-fill re-check is refused BEFORE any order is placed rather than
		// opened and emergency-closed.
		if worst := worstEntryRatio(price, d.StopLoss, d.TakeProfit, cost, d.Action == "open_short"); worst < r.MinRiskRewardRatio {
			return markTradeActionBlocked(fmt.Errorf("net reward/risk %.3f at quote falls to %.3f after %.2f%% entry slippage, below configured %.3f; widen the target or tighten the stop",
				reward/riskPerDollar, worst, entrySlipAllowance*100, r.MinRiskRewardRatio))
		}
	}
	marginCap := r.MaxMarginUsage
	if marginCap <= 0 || marginCap > 1 {
		return fmt.Errorf("max margin usage must be in (0,1]")
	}
	free := math.Min(available, equity*marginCap-usedMargin)
	if free <= 0 {
		return markTradeActionBlocked(fmt.Errorf("book margin limit reached"))
	}
	capSize := free / (marginOverheadFactor/float64(d.Leverage) + takerFeeRate) * positionSizeSafetyFactor
	if !signalManaged {
		perTrade := equity * positiveBudget(r.MaxTradeRiskPct, 1) / 100
		remaining := equity*positiveBudget(r.MaxPortfolioRiskPct, 4)/100 - bookRisk
		if remaining <= 0 {
			return markTradeActionBlocked(fmt.Errorf("portfolio stop-risk budget exhausted"))
		}
		capSize = math.Min(capSize, math.Min(perTrade, remaining)/riskPerDollar)
	}
	d.PositionSizeUSD = math.Min(d.PositionSizeUSD, capSize)
	d.RiskUSD = d.PositionSizeUSD * riskPerDollar
	minimum := math.Max(12, r.MinPositionSize)
	if d.Symbol == "BTCUSDT" || d.Symbol == "ETHUSDT" {
		minimum = math.Max(minimum, 60)
	}
	if d.PositionSizeUSD < minimum {
		return markTradeActionBlocked(fmt.Errorf("risk-limited size %.2f below minimum order", d.PositionSizeUSD))
	}
	return nil
}

func (at *AutoTrader) prepareOpening(d *kernel.Decision, positions []map[string]interface{}) (*market.Data, error) {
	cfg := at.GetStrategyConfig()
	if cfg == nil {
		return nil, fmt.Errorf("opening requires strategy configuration")
	}
	r := cfg.RiskControl
	if cfg.CoinSource.SourceType == "coin_pool" {
		coins, err := at.strategyEngine.GetCandidateCoins()
		if err != nil {
			return nil, fmt.Errorf("refresh coin pool: %w", err)
		}
		if reason := at.strategyEngine.OpenBlockReason(*d, &kernel.Context{CandidateCoins: coins}); reason != "" {
			if reason == "symbol no longer in live coin pool" {
				reason = fmt.Sprintf("%s: %s removed or expired while AI was analysing; entry skipped, retry with next cycle's pool", reason, d.Symbol)
			}
			return nil, markTradeActionBlocked(fmt.Errorf("%s", reason))
		}
	}

	if d.Confidence < 0 || d.Confidence > 100 {
		return nil, fmt.Errorf("confidence %d is outside the valid range", d.Confidence)
	}
	if at.programStableConfig() == nil && d.Confidence < r.MinConfidence {
		return nil, markTradeActionBlocked(fmt.Errorf("confidence %d below configured %d", d.Confidence, r.MinConfidence))
	}
	maxLev := r.AltcoinMaxLeverage
	if isMajorAsset(d.Symbol) {
		maxLev = r.BTCETHMaxLeverage
	}
	if d.Leverage <= 0 || maxLev <= 0 {
		return nil, fmt.Errorf("invalid leverage")
	}
	if d.Leverage > maxLev {
		d.Leverage = maxLev
	}
	tf := cfg.Indicators.Klines.PrimaryTimeframe
	if tf == "" {
		tf = "1h"
	}
	md, err := fetchOpeningCandles(d.Symbol, at.exchange, []string{tf}, tf, 60)
	if err != nil {
		return nil, fmt.Errorf("primary-timeframe candles: %w", err)
	}
	quote, err := openingQuote(d.Symbol, at.exchange)
	if err != nil {
		return nil, fmt.Errorf("execution quote: %w", err)
	}
	md.SetQuote(quote)
	if !md.OpeningAllowed(time.Now()) {
		return nil, markTradeActionBlocked(fmt.Errorf("execution quote or primary candles stale"))
	}
	if err := validateProtectionPrices(d.Action, md.CurrentPrice, d.StopLoss, d.TakeProfit, at.usesSignalManagedExit()); err != nil {
		return nil, markTradeActionBlocked(err)
	}
	atr := 0.0
	if series := md.TimeframeData[tf]; series != nil {
		atr = series.ATR14
	}
	if (r.MinStopATR > 0 || r.MaxStopATR > 0) && atr <= 0 {
		return nil, fmt.Errorf("primary timeframe ATR unavailable")
	}
	d.StopLoss = clampStopToATR(d.Action == "open_long", md.CurrentPrice, atr, d.StopLoss, r.MinStopATR, r.MaxStopATR)
	balance, err := at.trader.GetBalance()
	if err != nil {
		return nil, err
	}
	equity := extractInitialBalance(balance)
	available, _ := balance["availableBalance"].(float64)
	used, bookRisk := 0.0, 0.0
	for _, p := range positions {
		symbol, _ := p["symbol"].(string)
		side, _ := p["side"].(string)
		if symbol == d.Symbol {
			return nil, markTradeActionBlocked(fmt.Errorf("symbol already held"))
		}
		qty, _ := p["positionAmt"].(float64)
		qty = math.Abs(qty)
		mark, _ := p["markPrice"].(float64)
		lev, _ := p["leverage"].(float64)
		if !finitePositive(mark) || !finitePositive(lev) || !finitePositive(qty) || (side != "long" && side != "short") {
			return nil, fmt.Errorf("existing position valuation unavailable")
		}
		used += qty * mark / lev
		if !at.usesSignalManagedExit() {
			orders, e := at.trader.GetOpenOrders(symbol)
			if e != nil {
				return nil, fmt.Errorf("cannot verify portfolio stops: %w", e)
			}
			stop := 0.0
			for _, o := range orders {
				kind, orderSide := strings.ToUpper(o.Type), strings.ToUpper(o.Side)
				positionSide := strings.ToUpper(o.PositionSide)
				validSide := positionSide == "" || positionSide == "BOTH" || positionSide == strings.ToUpper(side)
				if finitePositive(o.StopPrice) && o.Quantity+1e-9 >= qty && validSide && (kind == "STOP_MARKET" || kind == "STOP" || kind == "STOP_LOSS") && ((side == "long" && orderSide == "SELL") || (side == "short" && orderSide == "BUY")) {
					// Choose the worst fully covering stop, never underestimate risk.
					if stop == 0 || (side == "long" && o.StopPrice < stop) || (side == "short" && o.StopPrice > stop) {
						stop = o.StopPrice
					}
				}
			}
			if stop <= 0 {
				return nil, fmt.Errorf("existing %s has no verifiable protective stop", symbol)
			}
			loss := mark - stop
			if side == "short" {
				loss = stop - mark
			}
			bookRisk += qty * (math.Max(0, loss) + mark*positiveBudget(r.TradingCostPct, 0.15)/100)
		}
	}
	if !at.usesSignalManagedExit() {
		state, e := at.observeAccountRisk(equity)
		if e != nil {
			return nil, e
		}
		if reason := accountRiskReason(state, equity, r); reason != "" {
			return nil, markTradeActionBlocked(fmt.Errorf("%s", reason))
		}
	}
	at.applyAutopilotFullSizeOpen(d, equity)
	d.PositionSizeUSD, _ = at.enforcePositionValueRatio(d.PositionSizeUSD, equity, d.Symbol)
	if err := sizeOpening(d, r, equity, available, used, bookRisk, md.CurrentPrice, at.usesSignalManagedExit()); err != nil {
		return nil, err
	}
	if !md.OpeningAllowed(time.Now()) {
		return nil, markTradeActionBlocked(fmt.Errorf("execution data expired during account checks"))
	}
	return md, nil
}

// Verify the fill before keeping new exposure. A quote is never a fill guarantee.
func (at *AutoTrader) verifyOpeningFill(d *kernel.Decision) error {
	if inv, ok := at.trader.(interface{ InvalidatePositionCache() }); ok {
		inv.InvalidatePositionCache()
	}
	positions, err := at.trader.GetPositions()
	if err != nil {
		return err
	}
	for _, p := range positions {
		if p["symbol"] != d.Symbol || (d.Action == "open_long" && p["side"] != "long") || (d.Action == "open_short" && p["side"] != "short") {
			continue
		}
		entry, _ := p["entryPrice"].(float64)
		if !finitePositive(entry) {
			return fmt.Errorf("invalid confirmed entry price")
		}
		cfg := at.GetStrategyConfig()
		if cfg == nil {
			return fmt.Errorf("strategy missing after fill")
		}
		if err := validateProtectionPrices(d.Action, entry, d.StopLoss, d.TakeProfit, at.usesSignalManagedExit()); err != nil {
			return err
		}
		cost := positiveBudget(cfg.RiskControl.TradingCostPct, 0.15) / 100
		risk := math.Abs(entry-d.StopLoss)/entry + cost
		if !at.usesSignalManagedExit() && (math.Abs(d.TakeProfit-entry)/entry-cost)/risk < cfg.RiskControl.MinRiskRewardRatio {
			return fmt.Errorf("actual fill violates configured net reward/risk")
		}
		qty, _ := p["positionAmt"].(float64)
		if !finitePositive(math.Abs(qty)) {
			return fmt.Errorf("invalid confirmed quantity")
		}
		// The budget is approved as a notional at the quote; the fill is never
		// the quote. Because the quantity is sized as notional/quote, an adverse
		// entry of allowance A raises the USD risk by A of the notional, so a
		// bare 1.01 margin leaves only 1% of the STOP DISTANCE for slippage
		// (0.02% of price on a 2% stop) — every ordinary fill fails. Add the
		// same entry allowance sizeOpening already requires the plan to survive
		// (worstEntryRatio). Observed on SUI short, decision 3078: fill 0.013%
		// below the quote, $0.29 over a $6.54 budget, opened and immediately
		// emergency-closed each cycle.
		limit := d.RiskUSD*1.01 + entrySlipAllowance*math.Abs(qty)*entry
		if !at.usesSignalManagedExit() && math.Abs(qty)*entry*risk > limit {
			return fmt.Errorf("actual fill exceeds approved stop-risk budget")
		}
		return nil
	}
	return fmt.Errorf("new position not confirmed")
}

// Account entry pauses never disable position protection or ordinary exits.
func accountRiskReason(state *store.AccountRiskState, equity float64, r store.RiskControlConfig) string {
	if state == nil || !finitePositive(equity) || !finitePositive(state.DayStartEquity) || !finitePositive(state.PeakEquity) {
		return "account risk baseline unavailable"
	}
	if loss := (state.DayStartEquity - equity) / state.DayStartEquity * 100; loss >= positiveBudget(r.MaxDailyLossPct, 3) {
		return fmt.Sprintf("daily equity loss limit reached: %.2f%% (UTC day)", loss)
	}
	if dd := (state.PeakEquity - equity) / state.PeakEquity * 100; dd >= positiveBudget(r.MaxAccountDrawdownPct, 10) {
		return fmt.Sprintf("account drawdown limit reached: %.2f%%", dd)
	}
	return ""
}

func (at *AutoTrader) observeAccountRisk(equity float64) (*store.AccountRiskState, error) {
	state, err := at.store.ObserveAccountRisk(at.id, equity, time.Now())
	reason := ""
	cfg := at.GetStrategyConfig()
	if err != nil || cfg == nil {
		reason = "account risk baseline unavailable"
	} else {
		reason = accountRiskReason(state, equity, cfg.RiskControl)
	}
	status := map[string]interface{}{"entry_paused": reason != "", "reason": reason, "checked_at": time.Now().UTC().Format(time.RFC3339)}
	if state != nil && err == nil {
		status["utc_day"] = state.Day
		status["day_start_equity"] = state.DayStartEquity
		status["peak_equity"] = state.PeakEquity
		status["equity"] = equity
		status["daily_loss_pct"] = (state.DayStartEquity - equity) / state.DayStartEquity * 100
		status["drawdown_pct"] = (state.PeakEquity - equity) / state.PeakEquity * 100
	}
	at.runtimeHealthMu.Lock()
	at.accountRiskStatus = status
	at.runtimeHealthMu.Unlock()
	return state, err
}
