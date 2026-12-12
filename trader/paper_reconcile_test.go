package trader

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"nofx/store"
	"nofx/trader/binance"
)

// paperBook is a fake paper venue: GetPositions returns exactly what it holds,
// in the same shape PaperTrader uses (shorts carry a negative positionAmt).
type paperBook struct {
	Trader
	positions []map[string]interface{}
	err       error
}

func TestPaperReconcileRecordsQueuedCloseBeforeClosingPositionRows(t *testing.T) {
	baseDir := t.TempDir()
	dbPath := filepath.Join(baseDir, "data.db")
	t.Setenv("DB_PATH", dbPath)
	st, err := store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })

	const accountID = "reconcile-pending-close-test"
	entryTime := time.Now().Add(-time.Minute).UnixMilli()
	position := &store.TraderPosition{
		TraderID: "trader-1", ExchangeID: accountID, ExchangeType: binance.PaperExchangeType,
		Symbol: "BTCUSDT", Side: "LONG", Quantity: 2, EntryPrice: 100,
		EntryOrderID: "open-1", EntryTime: entryTime, Fee: 0.2,
	}
	if err := st.Position().Create(position); err != nil {
		t.Fatal(err)
	}

	stateDir := filepath.Join(baseDir, "paper")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	closeTime := time.Now().UTC().Add(time.Second).Format(time.RFC3339Nano)
	state := fmt.Sprintf(`{"initial_balance":1000,"wallet_balance":999.6,"positions":{},"leverage":{},"orders":[],"closed":[],"pending_closes":[{"order_id":"2001","symbol":"BTCUSDT","side":"long","quantity":2,"entry_price":100,"exit_price":99.5,"fee":0.1,"leverage":5,"reason":"stop_loss","time":%q}],"next_order_id":2002}`, closeTime)
	statePath := filepath.Join(stateDir, accountID+".json")
	if err := os.WriteFile(statePath, []byte(state), 0o600); err != nil {
		t.Fatal(err)
	}

	pt, err := binance.GetPaperTrader(accountID)
	if err != nil {
		t.Fatal(err)
	}
	pendingEvents := pt.PendingCloseEvents()
	if len(pendingEvents) != 1 {
		t.Fatalf("expected one persisted close event, got %+v", pendingEvents)
	}
	pendingClose := pendingEvents[0]
	at := &AutoTrader{
		id: "trader-1", exchangeID: accountID, exchange: binance.PaperExchangeType,
		store: st, trader: pt,
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := at.recordPaperCloses(pt); err == nil || len(pt.PendingCloseEvents()) != 1 {
		t.Fatalf("failed database write should retain the queued close for retry: err=%v pending=%+v", err, pt.PendingCloseEvents())
	}
	st, err = store.New(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	at.store = st
	if err := at.reconcilePaperPositions(); err != nil {
		t.Fatal(err)
	}
	if pending := pt.PendingCloseEvents(); len(pending) != 0 {
		t.Fatalf("successfully recorded close should be acknowledged: %+v", pending)
	}
	if err := at.persistPaperClose(pt, pendingClose); err != nil {
		t.Fatalf("replaying an already committed close should be idempotent: %v", err)
	}

	orders, err := st.Order().GetTraderOrders("trader-1", 10)
	if err != nil || len(orders) != 1 || orders[0].OrderAction != "close_long" || orders[0].Status != "FILLED" {
		t.Fatalf("queued close order was not persisted before reconcile: orders=%+v err=%v", orders, err)
	}
	fills, err := st.Order().GetOrderFills("trader-1", orders[0].ID)
	if err != nil || len(fills) != 1 || fills[0].Price != 99.5 || fills[0].RealizedPnL != -1 {
		t.Fatalf("queued close fill was not persisted: fills=%+v err=%v", fills, err)
	}
	closed, err := st.Position().GetClosedPositions("trader-1", 10)
	if err != nil || len(closed) != 1 || closed[0].ExitPrice != 99.5 || closed[0].RealizedPnL != -1 || closed[0].CloseReason != "sync" {
		t.Fatalf("reconciler replaced the real close data: positions=%+v err=%v", closed, err)
	}
}

func (p *paperBook) GetPositions() ([]map[string]interface{}, error) {
	return p.positions, p.err
}

func heldPos(symbol, side string, qty float64) map[string]interface{} {
	amt := qty
	if side == "short" {
		amt = -qty // Binance hedge-mode convention, as PaperTrader reports it
	}
	return map[string]interface{}{"symbol": symbol, "side": side, "positionAmt": amt}
}

func openRow(t *testing.T, st *store.Store, exchangeID, symbol, side string, qty float64, at int64) int64 {
	t.Helper()
	row := &store.TraderPosition{TraderID: "ai", ExchangeID: exchangeID, Symbol: symbol, Side: side,
		Quantity: qty, EntryQuantity: qty, EntryPrice: 100, EntryTime: at, Status: "OPEN"}
	if err := st.Position().Create(row); err != nil {
		t.Fatal(err)
	}
	return row.ID
}

func rowStatus(t *testing.T, st *store.Store, exchangeID string) map[int64]string {
	t.Helper()
	open, err := st.Position().GetOpenPositionsByExchange(exchangeID)
	if err != nil {
		t.Fatal(err)
	}
	out := map[int64]string{}
	for _, r := range open {
		out[r.ID] = "OPEN"
	}
	return out
}

func paperFixture(t *testing.T) (*store.Store, *AutoTrader, *paperBook) {
	t.Helper()
	st, err := store.New(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	book := &paperBook{}
	at := &AutoTrader{id: "ai", exchange: "binance_paper", exchangeID: "acct", store: st, trader: book}
	return st, at, book
}

// The server case: the paper account holds only the ETH short, but the
// database still shows two UNI longs and a ZEC short that were
// emergency-closed. Reconciling must close those three and keep the ETH short.
func TestPaperReconcileClosesEmergencyClosedRowsAndKeepsTheLiveShort(t *testing.T) {
	st, at, book := paperFixture(t)
	now := time.Now().UnixMilli()
	uni1 := openRow(t, st, "acct", "UNIUSDT", "LONG", 43, now-3*3600e3)
	uni2 := openRow(t, st, "acct", "UNIUSDT", "LONG", 44, now-2*3600e3)
	zec := openRow(t, st, "acct", "ZECUSDT", "SHORT", 0.218, now-3600e3)
	eth := openRow(t, st, "acct", "ETHUSDT", "SHORT", 0.177, now-1800e3)
	book.positions = []map[string]interface{}{heldPos("ETHUSDT", "short", 0.177)}

	if err := at.reconcilePaperPositions(); err != nil {
		t.Fatal(err)
	}
	open := rowStatus(t, st, "acct")
	for _, id := range []int64{uni1, uni2, zec} {
		if open[id] == "OPEN" {
			t.Fatalf("row %d is not held by the paper account and must be closed; open=%v", id, open)
		}
	}
	if open[eth] != "OPEN" {
		t.Fatalf("the live ETH short must stay OPEN (a negative positionAmt is still a holding); open=%v", open)
	}
}

// A short is reported with a negative amount. Treating "qty <= 0" as "not held"
// (the long-only reading) would close every live short; guard it explicitly.
func TestLiveQtyTreatsNegativeShortAmountAsHeld(t *testing.T) {
	live, err := liveQtyFromPositions([]map[string]interface{}{
		heldPos("ETHUSDT", "short", 0.177),
		heldPos("BTCUSDT", "long", 0.01),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := live[store.LivePositionKey("ETHUSDT", "SHORT")]; got != 0.177 {
		t.Fatalf("short quantity = %v, want 0.177", got)
	}
	if got := live[store.LivePositionKey("BTCUSDT", "LONG")]; got != 0.01 {
		t.Fatalf("long quantity = %v, want 0.01", got)
	}
}

// If the venue cannot be read, nothing is reconciled: treating a failed read as
// "holds nothing" would close every open row.
func TestPaperReconcileDoesNothingWhenTheVenueCannotBeRead(t *testing.T) {
	st, at, book := paperFixture(t)
	id := openRow(t, st, "acct", "ETHUSDT", "SHORT", 0.177, time.Now().UnixMilli())
	book.err = errors.New("fixture outage")

	if err := at.reconcilePaperPositions(); err == nil {
		t.Fatal("a failed read must be reported, not silently treated as an empty account")
	}
	if rowStatus(t, st, "acct")[id] != "OPEN" {
		t.Fatal("a failed read must leave every row as it was")
	}
}

func TestPaperReconcileRefusesAnUnreadablePosition(t *testing.T) {
	st, at, book := paperFixture(t)
	id := openRow(t, st, "acct", "ETHUSDT", "SHORT", 0.177, time.Now().UnixMilli())
	book.positions = []map[string]interface{}{{"symbol": "ETHUSDT", "side": "short"}} // no positionAmt

	if err := at.reconcilePaperPositions(); err == nil {
		t.Fatal("a position without a readable quantity must stop the reconcile")
	}
	if rowStatus(t, st, "acct")[id] != "OPEN" {
		t.Fatal("an unreadable venue state must leave rows untouched")
	}
}

// Reconciliation is scoped to this paper account; another account's rows are
// never closed because this account does not hold them.
func TestPaperReconcileOnlyTouchesItsOwnAccount(t *testing.T) {
	st, at, book := paperFixture(t)
	other := openRow(t, st, "other-acct", "SOLUSDT", "LONG", 3, time.Now().UnixMilli())
	book.positions = nil // this account holds nothing

	if err := at.reconcilePaperPositions(); err != nil {
		t.Fatal(err)
	}
	if rowStatus(t, st, "other-acct")[other] != "OPEN" {
		t.Fatal("rows on a different exchange account must not be reconciled against this one")
	}
}
