// Package derivatives implements a linear USDT-margined perpetual futures
// engine: a price-time-priority matching engine whose fills open/reduce/flip
// netted positions, with isolated margin sourced from the user's locked USDT
// balance, realized/unrealized PnL settled against an insurance fund, periodic
// funding, and mark-price liquidation. Each market runs a single goroutine, so
// the order book and in-memory positions need no locks.
package derivatives

import (
	"errors"
	"fmt"
	"log"
	"strconv"
	"time"

	"cryptoex/internal/market"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
	"cryptoex/internal/ws"

	"github.com/google/uuid"
)

const depthLevels = 50

var (
	ErrMarketHalted  = errors.New("market is not trading")
	ErrBadOrder      = errors.New("invalid order")
	ErrOrderNotFound = errors.New("order not found or not active")
	ErrNotOwner      = errors.New("not order owner")
	ErrReduceOnly    = errors.New("reduce-only order would open or increase a position")
	ErrNoLiquidity   = errors.New("no liquidity to estimate margin for market order")
)

const settle = "USDT"

// Engine matches and settles one perpetual market.
type Engine struct {
	mkt       models.PerpMarket
	book      *book
	positions map[int64]*models.Position // userID -> open position (size>0)
	st        *store.Store
	md        *market.Service
	hub       *ws.Hub
	cmds      chan func()
}

func newEngine(mkt models.PerpMarket, st *store.Store, md *market.Service, hub *ws.Hub) *Engine {
	return &Engine{
		mkt:       mkt,
		book:      newBook(),
		positions: map[int64]*models.Position{},
		st:        st,
		md:        md,
		hub:       hub,
		cmds:      make(chan func(), 256),
	}
}

func (e *Engine) start() {
	go func() {
		for f := range e.cmds {
			f()
		}
	}()
}

// Place submits a perp order and blocks until matched/rested.
func (e *Engine) Place(o *models.PerpOrder) (*models.PerpOrder, error) {
	type res struct {
		o   *models.PerpOrder
		err error
	}
	ch := make(chan res, 1)
	e.cmds <- func() { out, err := e.place(o); ch <- res{out, err} }
	r := <-ch
	return r.o, r.err
}

func (e *Engine) Cancel(orderID string, userID int64) error {
	ch := make(chan error, 1)
	e.cmds <- func() { ch <- e.cancel(orderID, userID) }
	return <-ch
}

// ApplyFunding transfers funding between longs and shorts (via the insurance
// fund) at the given rate, using mark for notional.
func (e *Engine) ApplyFunding(rate, mark num.Dec) {
	done := make(chan struct{})
	e.cmds <- func() { e.applyFunding(rate, mark); close(done) }
	<-done
}

// CheckLiquidations force-closes positions whose margin is exhausted at mark.
func (e *Engine) CheckLiquidations(mark num.Dec) {
	done := make(chan struct{})
	e.cmds <- func() { e.checkLiquidations(mark); close(done) }
	<-done
}

// Depth returns a book snapshot for the REST endpoint.
func (e *Engine) Depth(limit int) DepthSnapshot {
	ch := make(chan DepthSnapshot, 1)
	e.cmds <- func() { ch <- e.book.snapshot(e.mkt.Symbol, limit) }
	return <-ch
}

// ---------- placement ----------

func (e *Engine) place(o *models.PerpOrder) (*models.PerpOrder, error) {
	if e.mkt.Status != "trading" {
		return nil, ErrMarketHalted
	}
	now := time.Now().Unix()
	o.ID = uuid.NewString()
	o.Market = e.mkt.Symbol
	o.CreatedAt, o.UpdatedAt = now, now
	o.Filled, o.AvgPrice = num.Zero, num.Zero
	o.Status = models.StatusOpen
	o.Leverage = e.clampLeverage(o.Leverage)

	if err := validateOrderShape(o, e.mkt); err != nil {
		return nil, err
	}

	// reduce-only must oppose an existing position.
	pos := e.getPos(o.UserID)
	if o.ReduceOnly && reduceOnlyBlocked(o.Side, pos) {
		return nil, ErrReduceOnly
	}

	// Estimate fill price for margin sizing and min-notional checks.
	estPrice, err := e.estimateFillPrice(o)
	if err != nil {
		return nil, err
	}
	notional, ok := estPrice.MulChecked(o.Quantity)
	if !ok {
		return nil, fmt.Errorf("%w: order value too large", ErrBadOrder)
	}
	if notional.Lt(e.mkt.MinNotional) {
		return nil, fmt.Errorf("%w: notional below minimum %s", ErrBadOrder, e.mkt.MinNotional)
	}

	lockMargin, err := e.lockOrderMargin(o, estPrice, now)
	if err != nil {
		return nil, err
	}

	taker := &restingOrder{
		id: o.ID, userID: o.UserID, side: o.Side, typ: o.Type, price: o.Price,
		remaining: o.Quantity, lockedMargin: lockMargin, leverage: o.Leverage,
		reduceOnly: o.ReduceOnly, createdAt: now, mo: o,
	}

	affected := map[int64]bool{o.UserID: true}
	matchErr := e.match(taker, now, affected)
	if matchErr != nil {
		// Unexpected settlement failure: the failed fill was rolled back, fills
		// before it stand. Close the order (never rest a possibly-crossing
		// remainder) and release its leftover margin so nothing is stranded.
		log.Printf("ERROR perp engine %s: order %s closed after settlement failure (filled %s): %v",
			e.mkt.Symbol, o.ID, o.Filled, matchErr)
	}

	rest := matchErr == nil && o.Type == models.TypeLimit && taker.remaining.Sign() > 0 && !e.reduceExhausted(taker)
	if rest {
		o.Status = statusFor(o)
		// Nothing to save: the order was stored on arrival, and each fill updated
		// the row.
		e.book.add(taker)
	} else {
		if o.Filled.Sign() > 0 && matchErr == nil {
			o.Status = models.StatusFilled
		} else {
			o.Status = models.StatusCanceled
		}
		o.UpdatedAt = time.Now().Unix()
		_ = e.closeOrder(taker, o.UpdatedAt)
	}

	e.publishOrder(o)
	e.publishPositions(affected)
	e.publishBalances(affected)
	e.publishDepth()
	if matchErr != nil {
		return nil, matchErr
	}
	return o, nil
}

// validateOrderShape checks that quantity (and, for limit orders, price) are
// positive and aligned to the market's step/tick sizes.
func validateOrderShape(o *models.PerpOrder, mkt models.PerpMarket) error {
	if o.Quantity.Sign() <= 0 || !isMultiple(o.Quantity, mkt.QtyStep) {
		return fmt.Errorf("%w: quantity must be a positive multiple of %s", ErrBadOrder, mkt.QtyStep)
	}
	if o.Type == models.TypeLimit {
		if o.Price.Sign() <= 0 || !isMultiple(o.Price, mkt.PriceTick) {
			return fmt.Errorf("%w: price must be a positive multiple of %s", ErrBadOrder, mkt.PriceTick)
		}
	}
	return nil
}

// reduceOnlyBlocked reports whether a reduce-only order on the given side
// cannot reduce pos: either it is already flat, or the order would open/
// increase the position rather than reduce it.
func reduceOnlyBlocked(side models.Side, pos *models.Position) bool {
	return pos.Side == models.Flat || sameDir(side, pos.Side)
}

// reduceExhausted reports whether a reduce-only order can no longer reduce
// (position already flat in the relevant direction).
func (e *Engine) reduceExhausted(ro *restingOrder) bool {
	if !ro.reduceOnly {
		return false
	}
	return reduceOnlyBlocked(ro.side, e.getPos(ro.userID))
}

// estimateFillPrice returns the price used to size margin and check minimum
// notional: the order's own price for a limit order, or the best opposing
// book price for a market order.
func (e *Engine) estimateFillPrice(o *models.PerpOrder) (num.Dec, error) {
	if o.Type != models.TypeMarket {
		return o.Price, nil
	}
	price := e.book.bestAsk()
	if o.Side == models.Sell {
		price = e.book.bestBid()
	}
	if price.Sign() <= 0 {
		return num.Zero, ErrNoLiquidity
	}
	return price, nil
}

// lockOrderMargin records the order and, in the same transaction, pre-locks the
// isolated margin it may need to open or increase a position, sized at
// estPrice/leverage. Reduce-only orders free margin instead of locking it, so
// they lock nothing.
func (e *Engine) lockOrderMargin(o *models.PerpOrder, estPrice num.Dec, now int64) (num.Dec, error) {
	lockMargin := num.Zero
	if !o.ReduceOnly {
		lockMargin = estPrice.Mul(o.Quantity).Div(num.FromInt(int64(o.Leverage)))
	}
	err := e.st.PlacePerpOrder("perplock:"+o.ID, now, []store.Posting{{
		UserID: o.UserID, Asset: settle, DeltaAvailable: lockMargin.Neg(), DeltaLocked: lockMargin,
		Reason: "perp_order_lock", Ref: o.ID,
	}}, o)
	if err != nil {
		if errors.Is(err, store.ErrInsufficientFunds) {
			return num.Zero, store.ErrInsufficientFunds
		}
		return num.Zero, err
	}
	return lockMargin, nil
}

func (e *Engine) match(taker *restingOrder, now int64, affected map[int64]bool) error {
	opp := e.book.asks
	if taker.side == models.Sell {
		opp = e.book.bids
	}
	for {
		if taker.remaining.Sign() <= 0 {
			return nil
		}
		// Cap reduce-only fills at the current position size so they cannot flip.
		reduceCap := num.Zero
		if taker.reduceOnly {
			pos := e.getPos(taker.userID)
			if reduceOnlyBlocked(taker.side, pos) {
				return nil
			}
			reduceCap = pos.Size
			if reduceCap.Sign() <= 0 {
				return nil
			}
		}
		lvl := opp.best()
		if lvl == nil {
			return nil
		}
		if !taker.isMarket() {
			if taker.side == models.Buy && lvl.price.Gt(taker.price) {
				return nil
			}
			if taker.side == models.Sell && lvl.price.Lt(taker.price) {
				return nil
			}
		}
		front := lvl.orders.Front()
		if front == nil {
			return nil
		}
		maker := front.Value.(*restingOrder)
		if maker.userID == taker.userID {
			e.cancelResting(maker, now) // self-trade prevention
			affected[maker.userID] = true
			continue
		}
		// place() checks reduce-only when an order arrives, but the position can
		// shrink, close or flip while the order rests. Drop a maker that has
		// nothing left to reduce, and cap one that has less than its size.
		makerPos := e.getPos(maker.userID)
		if maker.reduceOnly && reduceOnlyBlocked(maker.side, makerPos) {
			e.cancelResting(maker, now)
			e.publishOrder(maker.mo)
			affected[maker.userID] = true
			continue
		}
		matchQty := num.Min(maker.remaining, taker.remaining)
		if maker.reduceOnly {
			matchQty = num.Min(matchQty, makerPos.Size)
		}
		if taker.reduceOnly {
			matchQty = num.Min(matchQty, reduceCap)
		}
		matchQty = e.floorStep(matchQty)
		if matchQty.Sign() <= 0 {
			return nil
		}
		if err := e.executeFill(taker, maker, matchQty, lvl.price, now, affected); err != nil {
			// A resting order reserves its margin but not its fee (or a margin
			// top-up), so its owner may be unable to settle. That is the maker's
			// problem: drop their order and keep matching. Failing the taker
			// would let one unfunded order at the top of the book block it.
			var short *store.InsufficientFundsError
			if errors.As(err, &short) && short.UserID == maker.userID {
				e.cancelResting(maker, now)
				e.publishOrder(maker.mo)
				affected[maker.userID] = true
				continue
			}
			return err
		}
		if maker.remaining.Sign() <= 0 {
			e.book.remove(maker)
		}
	}
}

func (e *Engine) executeFill(taker, maker *restingOrder, qty, price num.Dec, now int64, affected map[int64]bool) error {
	quote := price.Mul(qty)
	takerPos := e.copyPos(taker.userID)
	makerPos := e.copyPos(maker.userID)
	// settle() updates the orders and their locked margin ahead of the commit;
	// snapshot them so a failed commit leaves the book matching the database.
	takerSnap, makerSnap := taker.snapshot(), maker.snapshot()

	var postings []store.Posting
	postings = append(postings, e.settle(taker, takerPos, price, qty, e.mkt.TakerFee, now)...)
	postings = append(postings, e.settle(maker, makerPos, price, qty, e.mkt.MakerFee, now)...)

	// Trade tape (buyer/seller by order side).
	buyOrder, sellOrder := taker.mo, maker.mo
	if taker.side == models.Sell {
		buyOrder, sellOrder = maker.mo, taker.mo
	}
	trade := &models.Trade{
		Market: e.mkt.Symbol, Price: price, Quantity: qty, QuoteQty: quote,
		TakerSide: taker.side, BuyOrderID: buyOrder.ID, SellOrderID: sellOrder.ID,
		BuyUserID: buyOrder.UserID, SellUserID: sellOrder.UserID, CreatedAt: now,
	}

	txnID := "perpfill:" + uuid.NewString()
	if err := e.st.CommitPerp(txnID, now, postings, trade, []*models.Position{takerPos, makerPos}, []*models.PerpOrder{taker.mo, maker.mo}); err != nil {
		taker.restore(takerSnap)
		maker.restore(makerSnap)
		return fmt.Errorf("commit perp fill: %w", err)
	}

	e.storePos(takerPos)
	e.storePos(makerPos)
	maker.remaining = maker.remaining.Sub(qty)
	taker.remaining = taker.remaining.Sub(qty)

	affected[taker.userID] = true
	affected[maker.userID] = true
	e.md.OnTrade(*trade)
	e.publishOrder(maker.mo)
	e.publishPosition(makerPos)
	return nil
}

// settle applies one fill to one side's position, returning the balance postings
// (margin lock/release, PnL vs insurance, fee) and mutating pos and the order.
func (e *Engine) settle(ro *restingOrder, pos *models.Position, price, qty, feeRate num.Dec, now int64) []store.Posting {
	notional := price.Mul(qty)
	fee := notional.Mul(feeRate)
	ref := ro.id

	// A limit order keeps margin reserved for the part that stays unfilled; only
	// the rest of its lock is available to this fill.
	hold := ro.reserveAfter(qty)
	ro.lockedMargin = ro.lockedMargin.Sub(hold)

	var ps []store.Posting
	if pos.Side == models.Flat || sameDir(ro.side, pos.Side) {
		ps = append(ps, e.openOrIncrease(ro, pos, price, qty, notional)...)
	} else {
		ps = append(ps, e.closeOrFlip(ro, pos, price, qty)...)
	}

	// Whatever this fill did not need (it closed a position, or the position runs
	// at a higher leverage than the order) goes back to the user now. A filled
	// maker leaves the book, so nothing would release it later. Market orders
	// keep theirs for the next level; place() releases what is left.
	if !ro.isMarket() {
		if ro.lockedMargin.Sign() > 0 {
			ps = append(ps, store.Posting{UserID: ro.userID, Asset: settle, DeltaAvailable: ro.lockedMargin, DeltaLocked: ro.lockedMargin.Neg(), Reason: "perp_order_unlock", Ref: ref})
		}
		ro.lockedMargin = hold
	}
	// Postings are checked in order, so the fee comes last: it may be paid from
	// the margin this fill just freed.
	ps = append(ps,
		store.Posting{UserID: ro.userID, Asset: settle, DeltaAvailable: fee.Neg(), Reason: "perp_fee", Ref: ref},
		store.Posting{UserID: store.ExchangeUserID, Asset: settle, DeltaAvailable: fee, Reason: "perp_fee", Ref: ref},
	)

	// Update the order's running fill + average price.
	newFilled := ro.mo.Filled.Add(qty)
	ro.mo.AvgPrice = ro.mo.Filled.Mul(ro.mo.AvgPrice).Add(qty.Mul(price)).Div(newFilled)
	ro.mo.Filled = newFilled
	ro.mo.Status = statusFor(ro.mo)
	ro.mo.UpdatedAt = now
	pos.UpdatedAt = now
	return ps
}

// openOrIncrease grows pos in the direction of ro — a fresh position if pos is
// flat, otherwise a same-direction add — locking the additional margin required
// and updating the size-weighted average entry price.
func (e *Engine) openOrIncrease(ro *restingOrder, pos *models.Position, price, qty, notional num.Dec) []store.Posting {
	dirLong := ro.side == models.Buy
	lev := ro.leverage
	if pos.Side != models.Flat {
		lev = pos.Leverage
	}
	need := notional.Div(num.FromInt(int64(lev)))
	ps := e.reconcileLock(ro, need)
	if pos.Side == models.Flat {
		pos.Side = sideFor(dirLong)
		pos.EntryPrice = price
		pos.Size = qty
		pos.Leverage = lev
	} else {
		newSize := pos.Size.Add(qty)
		pos.EntryPrice = pos.Size.Mul(pos.EntryPrice).Add(qty.Mul(price)).Div(newSize)
		pos.Size = newSize
	}
	pos.Margin = pos.Margin.Add(need)
	return ps
}

// closeOrFlip reduces pos by up to qty, realizing PnL against the insurance
// fund (capped at the isolated margin being released). If qty exceeds the
// position size, the remainder flips pos into a new position on the other side.
func (e *Engine) closeOrFlip(ro *restingOrder, pos *models.Position, price, qty num.Dec) []store.Posting {
	ref := ro.id
	closeQty := num.Min(qty, pos.Size)
	var pnl num.Dec
	if pos.Side == models.Long {
		pnl = price.Sub(pos.EntryPrice).Mul(closeQty)
	} else {
		pnl = pos.EntryPrice.Sub(price).Mul(closeQty)
	}
	freed := pos.Margin.Mul(closeQty).Div(pos.Size)
	pnl = num.Max(pnl, freed.Neg()) // cap loss at the released margin (isolated)
	pos.Margin = pos.Margin.Sub(freed)
	pos.Size = pos.Size.Sub(closeQty)
	pos.RealizedPnL = pos.RealizedPnL.Add(pnl)
	ps := []store.Posting{
		{UserID: ro.userID, Asset: settle, DeltaAvailable: freed, DeltaLocked: freed.Neg(), Reason: "perp_margin_release", Ref: ref},
		{UserID: ro.userID, Asset: settle, DeltaAvailable: pnl, Reason: "perp_pnl", Ref: ref},
		{UserID: store.InsuranceFundID, Asset: settle, DeltaAvailable: pnl.Neg(), Reason: "perp_pnl", Ref: ref},
	}
	if pos.Size.Sign() == 0 {
		if pos.Margin.Sign() > 0 { // free rounding residual
			ps = append(ps, store.Posting{UserID: ro.userID, Asset: settle, DeltaAvailable: pos.Margin, DeltaLocked: pos.Margin.Neg(), Reason: "perp_margin_release", Ref: ref})
			pos.Margin = num.Zero
		}
		pos.Side = models.Flat
		pos.EntryPrice = num.Zero
	}
	if rem := qty.Sub(closeQty); rem.Sign() > 0 { // flip remainder opens the other side
		dirLong := ro.side == models.Buy
		need := price.Mul(rem).Div(num.FromInt(int64(ro.leverage)))
		ps = append(ps, e.reconcileLock(ro, need)...)
		pos.Side = sideFor(dirLong)
		pos.EntryPrice = price
		pos.Size = rem
		pos.Margin = need
		pos.Leverage = ro.leverage
	}
	return ps
}

// reconcileLock attributes `need` margin to a position: it consumes the order's
// pre-locked margin, topping up from available if short. settle() refunds any
// surplus.
func (e *Engine) reconcileLock(ro *restingOrder, need num.Dec) []store.Posting {
	if ro.lockedMargin.Gte(need) {
		ro.lockedMargin = ro.lockedMargin.Sub(need)
		return nil // already in locked balance; just re-attributed to the position
	}
	deficit := need.Sub(ro.lockedMargin)
	ro.lockedMargin = num.Zero
	return []store.Posting{{
		UserID: ro.userID, Asset: settle, DeltaAvailable: deficit.Neg(), DeltaLocked: deficit,
		Reason: "perp_margin_lock", Ref: ro.id,
	}}
}

// ---------- cancellation ----------

func (e *Engine) cancel(orderID string, userID int64) error {
	ro := e.book.get(orderID)
	if ro == nil {
		return ErrOrderNotFound
	}
	if ro.userID != userID {
		return ErrNotOwner
	}
	if err := e.cancelResting(ro, time.Now().Unix()); err != nil {
		return err
	}
	e.publishOrder(ro.mo)
	e.publishBalances(map[int64]bool{userID: true})
	e.publishDepth()
	return nil
}

// cancelResting takes an order out of the book, releases its margin and saves it
// as canceled. The order always leaves the book, even if saving fails: matching
// must not run into it again. The database then still holds it as a working order
// with its margin locked, which a restart restores.
func (e *Engine) cancelResting(ro *restingOrder, now int64) error {
	e.book.remove(ro)
	ro.mo.Status = models.StatusCanceled
	ro.mo.UpdatedAt = now
	return e.closeOrder(ro, now)
}

// closeOrder saves ro's final state and releases whatever margin it still has
// locked, in one transaction. A failure is logged here because most callers have
// no one to report it to.
func (e *Engine) closeOrder(ro *restingOrder, now int64) error {
	// A zero amount is skipped by the store, so no empty ledger entry is written.
	err := e.st.ClosePerpOrder("perpunlock:"+ro.id, now, []store.Posting{{
		UserID: ro.userID, Asset: settle, DeltaAvailable: ro.lockedMargin, DeltaLocked: ro.lockedMargin.Neg(),
		Reason: "perp_order_unlock", Ref: ro.id,
	}}, ro.mo)
	if err != nil {
		log.Printf("ERROR perp engine %s: closing order %s (%s margin still locked) not saved: %v", e.mkt.Symbol, ro.id, ro.lockedMargin, err)
		return fmt.Errorf("close perp order: %w", err)
	}
	ro.lockedMargin = num.Zero
	return nil
}

// ---------- funding & liquidation ----------

func (e *Engine) applyFunding(rate, mark num.Dec) {
	if mark.Sign() <= 0 || rate.IsZero() {
		return
	}
	now := time.Now().Unix()
	for _, pos := range e.snapshotPositions() {
		payment := pos.Size.Mul(mark).Mul(rate) // longs pay shorts when rate > 0
		userDelta := payment.Neg()
		if pos.Side == models.Short {
			userDelta = payment
		}
		txnID := "funding:" + e.mkt.Symbol + ":" + strconv.FormatInt(pos.UserID, 10) + ":" + strconv.FormatInt(now, 10)
		p := *pos
		p.FundingPaid = p.FundingPaid.Add(userDelta.Neg())
		p.UpdatedAt = now
		err := e.st.CommitPerp(txnID, now,
			[]store.Posting{
				{UserID: pos.UserID, Asset: settle, DeltaAvailable: userDelta, Reason: "funding", Ref: e.mkt.Symbol},
				{UserID: store.InsuranceFundID, Asset: settle, DeltaAvailable: userDelta.Neg(), Reason: "funding", Ref: e.mkt.Symbol},
			}, nil, []*models.Position{&p}, nil)
		if err != nil && userDelta.Sign() < 0 && errors.Is(err, store.ErrInsufficientFunds) {
			// The payer has no free balance to cover it. Skipping the payment
			// would let a trader dodge funding indefinitely by keeping their
			// available balance empty (e.g. parked in a resting order) while
			// still receiving it when the rate flips. Settle it from the
			// position's isolated margin instead; if that exhausts the margin,
			// the liquidation check closes the position.
			owed := userDelta.Neg()
			fromMargin := num.Min(owed, pos.Margin)
			p = *pos
			p.Margin = p.Margin.Sub(fromMargin)
			p.FundingPaid = p.FundingPaid.Add(fromMargin)
			p.UpdatedAt = now
			err = e.st.CommitPerp(txnID, now,
				[]store.Posting{
					{UserID: pos.UserID, Asset: settle, DeltaLocked: fromMargin.Neg(), Reason: "funding_from_margin", Ref: e.mkt.Symbol},
					{UserID: store.InsuranceFundID, Asset: settle, DeltaAvailable: fromMargin, Reason: "funding", Ref: e.mkt.Symbol},
				}, nil, []*models.Position{&p}, nil)
		}
		if err != nil {
			log.Printf("ERROR perp engine %s: funding for user %d not settled: %v", e.mkt.Symbol, pos.UserID, err)
			continue
		}
		e.storePos(&p)
		e.publishPosition(&p)
		e.publishBalances(map[int64]bool{pos.UserID: true})
	}
}

func (e *Engine) checkLiquidations(mark num.Dec) {
	if mark.Sign() <= 0 {
		return
	}
	now := time.Now().Unix()
	for _, pos := range e.snapshotPositions() {
		liq := e.liqPrice(pos)
		breached := (pos.Side == models.Long && mark.Lte(liq)) || (pos.Side == models.Short && mark.Gte(liq))
		if !breached {
			continue
		}
		var pnl num.Dec
		if pos.Side == models.Long {
			pnl = mark.Sub(pos.EntryPrice).Mul(pos.Size)
		} else {
			pnl = pos.EntryPrice.Sub(mark).Mul(pos.Size)
		}
		pnl = num.Max(pnl, pos.Margin.Neg()) // user cannot lose more than isolated margin
		p := *pos
		p.RealizedPnL = p.RealizedPnL.Add(pnl)
		p.Side, p.Size, p.EntryPrice = models.Flat, num.Zero, num.Zero
		margin := pos.Margin
		p.Margin = num.Zero
		p.UpdatedAt = now
		err := e.st.CommitPerp("liq:"+pos.Market+":"+strconv.FormatInt(pos.UserID, 10)+":"+strconv.FormatInt(now, 10), now,
			[]store.Posting{
				{UserID: pos.UserID, Asset: settle, DeltaAvailable: margin.Add(pnl), DeltaLocked: margin.Neg(), Reason: "liquidation", Ref: pos.Market},
				{UserID: store.InsuranceFundID, Asset: settle, DeltaAvailable: pnl.Neg(), Reason: "liquidation", Ref: pos.Market},
			}, nil, []*models.Position{&p}, nil)
		if err != nil {
			continue
		}
		e.storePos(&p)
		e.publishPosition(&p)
		e.publishBalances(map[int64]bool{pos.UserID: true})
	}
}

// liqPrice is the mark price at which a position's margin is exhausted down to
// the maintenance requirement.
func (e *Engine) liqPrice(pos *models.Position) num.Dec {
	if pos.Size.Sign() == 0 {
		return num.Zero
	}
	marginPer := pos.Margin.Div(pos.Size)
	maint := pos.EntryPrice.Mul(e.mkt.MMR)
	if pos.Side == models.Long {
		return pos.EntryPrice.Sub(marginPer).Add(maint)
	}
	return pos.EntryPrice.Add(marginPer).Sub(maint)
}

// ---------- position map helpers ----------

func (e *Engine) getPos(userID int64) *models.Position {
	if p, ok := e.positions[userID]; ok {
		return p
	}
	return &models.Position{UserID: userID, Market: e.mkt.Symbol, Side: models.Flat}
}

func (e *Engine) copyPos(userID int64) *models.Position {
	p := *e.getPos(userID)
	return &p
}

func (e *Engine) storePos(p *models.Position) {
	if p.Size.Sign() <= 0 {
		delete(e.positions, p.UserID)
		return
	}
	cp := *p
	e.positions[p.UserID] = &cp
}

func (e *Engine) snapshotPositions() []*models.Position {
	out := make([]*models.Position, 0, len(e.positions))
	for _, p := range e.positions {
		out = append(out, p)
	}
	return out
}

// ---------- validation helpers ----------

func (e *Engine) clampLeverage(l int) int {
	if l <= 0 {
		l = 10
	}
	if l > e.mkt.MaxLeverage {
		l = e.mkt.MaxLeverage
	}
	if l < 1 {
		l = 1
	}
	return l
}

func (e *Engine) floorStep(v num.Dec) num.Dec {
	step := e.mkt.QtyStep.Raw()
	if step == 0 {
		return v
	}
	return num.FromRaw((v.Raw() / step) * step)
}

func isMultiple(v, step num.Dec) bool {
	if step.Raw() == 0 {
		return true
	}
	return v.Raw()%step.Raw() == 0
}

func sameDir(s models.Side, ps models.PositionSide) bool {
	return (s == models.Buy && ps == models.Long) || (s == models.Sell && ps == models.Short)
}

func sideFor(long bool) models.PositionSide {
	if long {
		return models.Long
	}
	return models.Short
}

func statusFor(o *models.PerpOrder) models.OrderStatus {
	if o.Filled.Gte(o.Quantity) {
		return models.StatusFilled
	}
	if o.Filled.Sign() > 0 {
		return models.StatusPartial
	}
	return models.StatusOpen
}

// ---------- publishing ----------

func (e *Engine) publishOrder(o *models.PerpOrder) {
	e.hub.Publish("perpOrders:"+strconv.FormatInt(o.UserID, 10), o)
}

func (e *Engine) publishPositions(affected map[int64]bool) {
	for uid := range affected {
		if uid < 0 {
			continue
		}
		e.publishPosition(e.copyPos(uid))
	}
}

func (e *Engine) publishPosition(p *models.Position) {
	if p.UserID < 0 {
		return
	}
	mark := e.markPrice()
	e.hub.Publish("positions:"+strconv.FormatInt(p.UserID, 10), e.enrich(*p, mark))
}

func (e *Engine) publishBalances(affected map[int64]bool) {
	for uid := range affected {
		if uid < 0 {
			continue
		}
		topic := "balances:" + strconv.FormatInt(uid, 10)
		if !e.hub.HasSubscribers(topic) {
			continue
		}
		bals, err := e.st.ListBalances(uid)
		if err != nil {
			continue
		}
		e.hub.Publish(topic, bals)
	}
}

func (e *Engine) publishDepth() {
	if topic := "depth:" + e.mkt.Symbol; e.hub.HasSubscribers(topic) {
		e.hub.Publish(topic, e.book.snapshot(e.mkt.Symbol, depthLevels))
	}
	e.md.SetBook(e.mkt.Symbol, e.book.bestBid(), e.book.bestAsk())
}

func (e *Engine) markPrice() num.Dec {
	if t, ok := e.md.GetTicker(e.mkt.Symbol); ok && t.Last.Sign() > 0 {
		return t.Last
	}
	return num.Zero
}

// enrich fills the computed (non-persisted) fields of a position for API/WS use.
func (e *Engine) enrich(p models.Position, mark num.Dec) models.Position {
	if p.Side == models.Flat || p.Size.Sign() == 0 {
		return p
	}
	if mark.Sign() <= 0 {
		mark = p.EntryPrice
	}
	p.MarkPrice = mark
	p.Notional = mark.Mul(p.Size)
	if p.Side == models.Long {
		p.UnrealizedPnL = mark.Sub(p.EntryPrice).Mul(p.Size)
	} else {
		p.UnrealizedPnL = p.EntryPrice.Sub(mark).Mul(p.Size)
	}
	p.LiqPrice = e.liqPrice(&p)
	equity := p.Margin.Add(p.UnrealizedPnL)
	if p.Notional.Sign() > 0 {
		p.MarginRatio = equity.Div(p.Notional)
	}
	return p
}

// Enrich exposes position enrichment for the API layer (mark-priced view).
func (e *Engine) Enrich(p models.Position, mark num.Dec) models.Position { return e.enrich(p, mark) }

// Market returns the engine's market definition.
func (e *Engine) Market() models.PerpMarket { return e.mkt }
