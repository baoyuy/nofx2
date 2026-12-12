package trader

import (
	"fmt"
	"time"

	"nofx/logger"
	"nofx/store"
	"nofx/trader/binance"

	"gorm.io/gorm"
)

// syncPaperCloses records queued paper closes, including simulator triggers and
// emergency closes that must survive a database failure or process restart.
func (at *AutoTrader) syncPaperCloses(pt *binance.PaperTrader, interval time.Duration, stopCh <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if err := at.recordPaperCloses(pt); err != nil {
			logger.Infof("⚠️ [Paper] Failed to sync close events: %v", err)
		}
		select {
		case <-stopCh:
			return
		case <-ticker.C:
		}
	}
}

func (at *AutoTrader) recordPaperCloses(pt *binance.PaperTrader) error {
	if at.store == nil {
		return fmt.Errorf("paper close database is unavailable")
	}
	for _, ev := range pt.PendingCloseEvents() {
		unlock := at.LockPositionLifecycle(ev.Symbol, ev.Side)
		at.positionActionMu.Lock()
		err := at.persistPaperClose(pt, ev)
		at.positionActionMu.Unlock()
		// An older queued close must never erase a replacement position's peak.
		if _, exists := pt.ProfitPosition(ev.Symbol, ev.Side); err == nil && !exists {
			if clearErr := at.ProfitProtectionClosed(ev.Symbol, ev.Side); clearErr != nil {
				logger.Warnf("[Paper] Failed to clear profit lifecycle: %v", clearErr)
			}
		}
		unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// persistPaperClose commits all three records together. The fill ID also
// guards against replay if a crash interrupts acknowledgement after commit.
// The caller holds the position lifecycle and position action locks.
func (at *AutoTrader) persistPaperClose(pt *binance.PaperTrader, ev binance.PaperCloseEvent) error {
	if ev.OrderID == "" || (ev.Side != "long" && ev.Side != "short") || !finitePositive(ev.Quantity) || !finitePositive(ev.ExitPrice) || !finitePositive(ev.EntryPrice) {
		return fmt.Errorf("invalid paper close %q for %s", ev.OrderID, ev.Symbol)
	}
	symbol := at.normSymbol(ev.Symbol)
	action, side := "close_long", "LONG"
	pnl := (ev.ExitPrice - ev.EntryPrice) * ev.Quantity
	if ev.Side == "short" {
		action, side, pnl = "close_short", "SHORT", -pnl
	}
	order := at.createOrderRecord(ev.OrderID, symbol, action, side, ev.Quantity, ev.ExitPrice, ev.Leverage)
	switch ev.Reason {
	case "stop_loss", "profit_protection":
		order.Type = "STOP_MARKET"
	case "take_profit":
		order.Type = "TAKE_PROFIT_MARKET"
	case "liquidation":
		order.Type = "LIQUIDATION"
	}
	if !ev.Time.IsZero() {
		order.CreatedAt = ev.Time.UnixMilli()
	}
	order.FilledAt = order.CreatedAt
	order.Status = "FILLED"
	order.FilledQuantity = ev.Quantity
	order.AvgFillPrice = ev.ExitPrice
	order.Commission = ev.Fee
	tradeID := "paper-close-" + ev.OrderID
	err := at.store.Transaction(func(tx *gorm.DB) error {
		orders := store.NewOrderStore(tx)
		existing, err := orders.GetFillByExchangeTradeID(at.exchangeID, tradeID)
		if err != nil || existing != nil {
			return err
		}
		if err := orders.CreateOrder(order); err != nil {
			return err
		}
		if err := orders.CreateFill(&store.TraderFill{
			TraderID: at.id, ExchangeID: at.exchangeID, ExchangeType: at.exchange,
			OrderID: order.ID, ExchangeOrderID: ev.OrderID, ExchangeTradeID: tradeID,
			Symbol: symbol, Side: order.Side, Price: ev.ExitPrice, Quantity: ev.Quantity,
			QuoteQuantity: ev.Quantity * ev.ExitPrice, Commission: ev.Fee, CommissionAsset: "USDT",
			RealizedPnL: pnl, CreatedAt: order.FilledAt,
		}); err != nil {
			return err
		}
		positions := store.NewPositionStore(tx)
		pos, err := positions.GetOpenPositionBySymbol(at.id, symbol, side)
		if err != nil || pos == nil {
			return err
		}
		// A replacement may already be open by the time a queued event is read.
		// Reconciliation matches the saved fill to the earlier row in that case.
		if pos.ExchangeID != at.exchangeID || pos.EntryTime > order.FilledAt {
			return nil
		}
		return store.NewPositionBuilder(positions).ProcessTrade(at.id, at.exchangeID, at.exchange,
			symbol, side, action, ev.Quantity, ev.ExitPrice, ev.Fee, pnl, order.FilledAt, ev.OrderID)
	})
	if err != nil {
		return fmt.Errorf("record paper close %s: %w", ev.OrderID, err)
	}
	return pt.AcknowledgeCloseEvents([]string{ev.OrderID})
}
