package bot

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"cryptoex/internal/db"
	"cryptoex/internal/derivatives"
	"cryptoex/internal/engine"
	"cryptoex/internal/market"
	"cryptoex/internal/store"
	"cryptoex/internal/ws"
)

// Every market is quoted from its own goroutine. Under -race this fails if they
// share unsynchronized state, such as a common *rand.Rand.
func TestBotQuotesEveryMarketConcurrently(t *testing.T) {
	conn, err := db.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	st := store.New(conn)
	markets, err := st.ListMarkets()
	if err != nil {
		t.Fatal(err)
	}
	perps, err := st.ListPerpMarkets()
	if err != nil {
		t.Fatal(err)
	}
	hub := ws.NewHub()
	md := market.NewService(st, hub)
	md.Init(markets)
	mgr := engine.NewManager(st, md, hub)
	if err := mgr.Init(markets); err != nil {
		t.Fatal(err)
	}
	perpMgr := derivatives.NewManager(st, md, hub, 60)
	if err := perpMgr.Init(perps); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := New(st, mgr, markets, perpMgr, perps).Start(ctx); err != nil {
		t.Fatal(err)
	}

	quoted := func() bool {
		for _, m := range markets {
			eng, _ := mgr.Get(m.Symbol)
			if d := eng.Depth(1); len(d.Bids) == 0 || len(d.Asks) == 0 {
				return false
			}
		}
		for _, m := range perps {
			eng, _ := perpMgr.Get(m.Symbol)
			if d := eng.Depth(1); len(d.Bids) == 0 || len(d.Asks) == 0 {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(10 * time.Second); !quoted(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("bot did not quote every market")
		}
	}
}
