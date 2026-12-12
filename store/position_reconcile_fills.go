package store

import (
	"math"
	"strings"
)

type reconciledCloseFromFills struct {
	exitPrice   float64
	quantity    float64
	realizedPnL float64
	fee         float64
	exitOrderID string
	exitTime    int64
}

// recoverCloseFromFills returns a complete set of closing fills created since
// the position row was last updated. Incomplete or ambiguous fill history is
// left to the existing reconciliation fallback rather than treated as a full
// close.
func (s *PositionStore) recoverCloseFromFills(row *TraderPosition) (*reconciledCloseFromFills, error) {
	positionSide := strings.ToUpper(strings.TrimSpace(row.Side))
	closeAction, closeOrderSide := "close_long", "SELL"
	if positionSide == "SHORT" {
		closeAction, closeOrderSide = "close_short", "BUY"
	} else if positionSide != "LONG" {
		return nil, nil
	}

	since := row.UpdatedAt
	if since <= 0 {
		since = row.EntryTime
	}

	var orders []TraderOrder
	err := s.db.Where(
		"exchange_id = ? AND trader_id = ? AND symbol = ? AND position_side = ? AND order_action = ? AND side = ? AND status = ?",
		row.ExchangeID, row.TraderID, row.Symbol, positionSide, closeAction, closeOrderSide, "FILLED",
	).Order("created_at ASC").Find(&orders).Error
	if err != nil {
		return nil, err
	}

	if row.Quantity <= 0 {
		return nil, nil
	}

	recovered := &reconciledCloseFromFills{}
	for _, order := range orders {
		var fills []TraderFill
		if err := s.db.Where(
			"exchange_id = ? AND trader_id = ? AND order_id = ? AND symbol = ? AND created_at > ?",
			row.ExchangeID, row.TraderID, order.ID, row.Symbol, since,
		).Order("created_at ASC").Find(&fills).Error; err != nil {
			return nil, err
		}
		for _, fill := range fills {
			if fill.Quantity <= 0 || fill.Price <= 0 {
				continue
			}
			recovered.realizedPnL += fill.RealizedPnL
			if fill.RealizedPnL == 0 {
				if positionSide == "LONG" {
					recovered.realizedPnL += (fill.Price - row.EntryPrice) * fill.Quantity
				} else {
					recovered.realizedPnL += (row.EntryPrice - fill.Price) * fill.Quantity
				}
			}
			recovered.exitPrice += fill.Price * fill.Quantity
			recovered.quantity += fill.Quantity
			recovered.fee += fill.Commission
			if fill.CreatedAt >= recovered.exitTime {
				recovered.exitTime = fill.CreatedAt
				recovered.exitOrderID = order.ExchangeOrderID
			}
		}
	}

	if recovered.quantity == 0 {
		return nil, nil
	}
	recovered.exitPrice /= recovered.quantity

	tolerance := math.Max(reconcileQuantityTolerance, row.Quantity*1e-6)
	if math.Abs(recovered.quantity-row.Quantity) > tolerance {
		return nil, nil
	}
	return recovered, nil
}
