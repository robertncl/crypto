// Package bot runs a simple two-account market maker that seeds liquidity and
// generates trades so the exchange looks alive in a demo. A "maker" account
// posts a ladder of limit orders around a drifting mid price; a "taker" account
// periodically crosses the spread with market orders, producing trades, candles
// and ticker movement. The two distinct accounts avoid self-trade prevention.
package bot

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"math"
	"math/rand"
	"strconv"
	"time"

	"cryptoex/internal/auth"
	"cryptoex/internal/derivatives"
	"cryptoex/internal/engine"
	"cryptoex/internal/models"
	"cryptoex/internal/num"
	"cryptoex/internal/store"
)

// botLeverage is the leverage the bot uses on perp orders; low enough that its
// near-mid positions are never at liquidation risk.
const botLeverage = 5

// seedPrices gives each market a believable starting mid; unknown markets fall
// back to 100.
var seedPrices = map[string]float64{
	"BTC-USDT": 95000, "ETH-USDT": 3500, "SOL-USDT": 180, "BNB-USDT": 600,
	"BTC-PERP": 95000, "ETH-PERP": 3500, "SOL-PERP": 180,
}

// Bot quotes and crosses every market from its own goroutine. They share this
// struct, so it is read-only after Start, and random numbers come from the
// math/rand top-level functions: those are safe for concurrent use, unlike a
// *rand.Rand, whose state corrupts (and can panic) when shared.
type Bot struct {
	st          *store.Store
	mgr         *engine.Manager
	markets     []models.Market
	perpMgr     *derivatives.Manager
	perpMarkets []models.PerpMarket
	makerID     int64
	takerID     int64
}

func New(st *store.Store, mgr *engine.Manager, markets []models.Market, perpMgr *derivatives.Manager, perpMarkets []models.PerpMarket) *Bot {
	return &Bot{st: st, mgr: mgr, markets: markets, perpMgr: perpMgr, perpMarkets: perpMarkets}
}

// Start provisions the bot accounts and launches a maker + taker loop per market.
func (b *Bot) Start(ctx context.Context) error {
	maker, err := b.ensureUser("liquidity-maker@exchange.local")
	if err != nil {
		return err
	}
	taker, err := b.ensureUser("liquidity-taker@exchange.local")
	if err != nil {
		return err
	}
	b.makerID, b.takerID = maker.ID, taker.ID
	b.fund(maker.ID)
	b.fund(taker.ID)

	for _, m := range b.markets {
		mid := seedPrices[m.Symbol]
		if mid == 0 {
			mid = 100
		}
		go b.runMarket(ctx, m, mid)
	}
	for _, pm := range b.perpMarkets {
		mid := seedPrices[pm.Symbol]
		if mid == 0 {
			mid = 100
		}
		go b.runPerpMarket(ctx, pm, mid)
	}
	return nil
}

// runPerpMarket quotes a two-sided ladder and crosses it on a perpetual market,
// mirroring the spot maker/taker loop but placing leveraged perp orders.
func (b *Bot) runPerpMarket(ctx context.Context, pm models.PerpMarket, mid float64) {
	eng, ok := b.perpMgr.Get(pm.Symbol)
	if !ok {
		return
	}
	vol := 0.0011
	makerTick := time.NewTicker(4 * time.Second)
	takerTick := time.NewTicker(2800 * time.Millisecond)
	defer makerTick.Stop()
	defer takerTick.Stop()

	var prevIDs []string
	refresh := func() {
		mid *= 1 + rand.NormFloat64()*vol
		if mid <= 0 {
			mid = 1
		}
		mid = towardIndex(mid, b.perpMgr.IndexPrice(pm.Symbol).Float64())
		old := prevIDs
		prevIDs = b.quotePerpLadder(eng, pm, mid)
		for _, id := range old {
			_ = eng.Cancel(id, b.makerID)
		}
	}
	refresh()
	for {
		select {
		case <-ctx.Done():
			return
		case <-makerTick.C:
			refresh()
		case <-takerTick.C:
			if rand.Float64() < 0.6 {
				b.crossPerp(eng, pm, mid)
			}
		}
	}
}

// towardIndex pulls the perp mid a quarter of the way back to the spot index, the
// job arbitrageurs do on a real exchange. Without it the two random walks drift
// apart, and since the mark follows spot, positions opened at perp prices would
// start out at a loss or be liquidated.
func towardIndex(mid, index float64) float64 {
	if index <= 0 {
		return mid
	}
	return mid + (index-mid)*0.25
}

func (b *Bot) quotePerpLadder(eng *derivatives.Engine, pm models.PerpMarket, mid float64) []string {
	const levels = 4
	var ids []string
	for i := 1; i <= levels; i++ {
		spread := 0.0007 * float64(i)
		notional := 1500 + rand.Float64()*4000
		bidPrice := roundTo(mid*(1-spread), pm.PriceTick)
		askPrice := roundTo(mid*(1+spread), pm.PriceTick)
		if id := b.placePerpLimit(eng, pm, models.Buy, bidPrice, roundTo(notional/bidPrice, pm.QtyStep)); id != "" {
			ids = append(ids, id)
		}
		if id := b.placePerpLimit(eng, pm, models.Sell, askPrice, roundTo(notional/askPrice, pm.QtyStep)); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (b *Bot) placePerpLimit(eng *derivatives.Engine, pm models.PerpMarket, side models.Side, price, qty float64) string {
	p := num.MustParse(ftoa(price))
	q := num.MustParse(ftoa(qty))
	if q.Sign() <= 0 || p.Sign() <= 0 || p.Mul(q).Lt(pm.MinNotional) {
		return ""
	}
	out, err := eng.Place(&models.PerpOrder{
		UserID: b.makerID, Side: side, Type: models.TypeLimit, Price: p, Quantity: q, Leverage: botLeverage,
	})
	if err != nil {
		return ""
	}
	return out.ID
}

func (b *Bot) crossPerp(eng *derivatives.Engine, pm models.PerpMarket, mid float64) {
	notional := 200 + rand.Float64()*1500
	qty := num.MustParse(ftoa(roundTo(notional/mid, pm.QtyStep)))
	if qty.Sign() <= 0 {
		return
	}
	side := models.Buy
	if rand.Float64() < 0.5 {
		side = models.Sell
	}
	_, _ = eng.Place(&models.PerpOrder{
		UserID: b.takerID, Side: side, Type: models.TypeMarket, Quantity: qty, Leverage: botLeverage,
	})
}

// ensureUser returns the bot account for email, creating it if needed. Bot
// accounts are funded and KYC-verified, so their password must never be
// guessable: each boot sets a fresh random one that is never disclosed (this
// also rotates the predictable "bot-<email>" password older versions used).
// The API additionally refuses interactive login for the bot role.
func (b *Bot) ensureUser(email string) (*models.User, error) {
	hash, err := randomPasswordHash()
	if err != nil {
		return nil, err
	}
	if u, err := b.st.GetUserByEmail(email); err == nil {
		if err := b.st.SetPasswordHash(u.ID, hash); err != nil {
			return nil, err
		}
		return u, nil
	}
	u, err := b.st.CreateUser(email, hash, models.RoleBot, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	_ = b.st.SetKYCStatus(u.ID, "verified")
	return u, nil
}

func randomPasswordHash() (string, error) {
	secret := make([]byte, 32)
	if _, err := crand.Read(secret); err != nil {
		return "", err
	}
	return auth.HashPassword(hex.EncodeToString(secret))
}

// fund credits a bot account with a large balance of every asset so it never
// runs out while seeding the market.
func (b *Bot) fund(userID int64) {
	assets, _ := b.st.ListAssets()
	now := time.Now().Unix()
	for _, a := range assets {
		amount := num.MustParse("100000000") // generous
		_ = b.st.ApplyPostings("botseed:"+a.Symbol+":"+strconv.FormatInt(userID, 10), now, []store.Posting{{
			UserID: userID, Asset: a.Symbol, DeltaAvailable: amount, Reason: "bot_seed", Ref: "bot",
		}})
	}
}

func (b *Bot) runMarket(ctx context.Context, m models.Market, mid float64) {
	eng, ok := b.mgr.Get(m.Symbol)
	if !ok {
		return
	}
	vol := 0.0009 // per-tick volatility of the random walk
	makerTick := time.NewTicker(4 * time.Second)
	takerTick := time.NewTicker(2500 * time.Millisecond)
	defer makerTick.Stop()
	defer takerTick.Stop()

	var prevIDs []string
	refresh := func() {
		// Drift the mid price.
		mid *= 1 + rand.NormFloat64()*vol
		if mid <= 0 {
			mid = 1
		}
		// Capture previous orders to cancel after re-quoting (keeps liquidity continuous).
		old := prevIDs
		prevIDs = b.quoteLadder(eng, m, mid)
		for _, id := range old {
			_ = eng.Cancel(id, b.makerID)
		}
	}
	refresh() // initial quotes

	for {
		select {
		case <-ctx.Done():
			return
		case <-makerTick.C:
			refresh()
		case <-takerTick.C:
			if rand.Float64() < 0.65 {
				b.cross(eng, m, mid)
			}
		}
	}
}

// quoteLadder posts a symmetric ladder of bids and asks around mid and returns
// the resulting order ids.
func (b *Bot) quoteLadder(eng *engine.Engine, m models.Market, mid float64) []string {
	const levels = 4
	var ids []string
	for i := 1; i <= levels; i++ {
		spread := 0.0006 * float64(i) // widening steps
		// Target each level around a random quote notional for realistic sizes.
		notional := 800 + rand.Float64()*2500

		bidPrice := roundTo(mid*(1-spread), m.PriceTick)
		askPrice := roundTo(mid*(1+spread), m.PriceTick)
		bidQty := roundTo(notional/bidPrice, m.QtyStep)
		askQty := roundTo(notional/askPrice, m.QtyStep)

		if id := b.placeLimit(eng, m, models.Buy, bidPrice, bidQty); id != "" {
			ids = append(ids, id)
		}
		if id := b.placeLimit(eng, m, models.Sell, askPrice, askQty); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func (b *Bot) placeLimit(eng *engine.Engine, m models.Market, side models.Side, price, qty float64) string {
	p := num.MustParse(ftoa(price))
	q := num.MustParse(ftoa(qty))
	if q.Sign() <= 0 || p.Sign() <= 0 || p.Mul(q).Lt(m.MinNotional) {
		return ""
	}
	o := &models.Order{UserID: b.makerID, Side: side, Type: models.TypeLimit, Price: p, Quantity: q}
	out, err := eng.Place(o)
	if err != nil {
		return ""
	}
	return out.ID
}

// cross sends a small market order from the taker account to hit the book.
func (b *Bot) cross(eng *engine.Engine, m models.Market, mid float64) {
	notional := 60 + rand.Float64()*700
	if rand.Float64() < 0.5 {
		// market buy with a quote budget
		budget := roundTo(notional, m.QtyStep)
		q := num.MustParse(ftoa(budget))
		if q.Lt(m.MinNotional) {
			q = m.MinNotional
		}
		_, _ = eng.Place(&models.Order{UserID: b.takerID, Side: models.Buy, Type: models.TypeMarket, Quantity: q})
	} else {
		qty := roundTo(notional/mid, m.QtyStep)
		q := num.MustParse(ftoa(qty))
		if q.Sign() <= 0 {
			return
		}
		_, _ = eng.Place(&models.Order{UserID: b.takerID, Side: models.Sell, Type: models.TypeMarket, Quantity: q})
	}
}

// ---------- numeric helpers ----------

// roundTo rounds value to the nearest multiple of step (both as floats).
func roundTo(value float64, step num.Dec) float64 {
	s := step.Float64()
	if s <= 0 {
		return value
	}
	return math.Round(value/s) * s
}

// ftoa formats a float with 8 decimals (matching num.Decimals) for parsing into
// num.Dec.
func ftoa(f float64) string {
	return strconv.FormatFloat(f, 'f', num.Decimals, 64)
}
