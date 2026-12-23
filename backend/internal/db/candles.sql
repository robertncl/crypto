-- Pre-aggregated OHLCV bars at two sizes, 1 minute and 1 hour. Every chart
-- interval is a multiple of one of them, so a chart reads a bounded number of
-- bars however many trades it covers.
CREATE TABLE candles (
    market   TEXT NOT NULL,
    interval INTEGER NOT NULL,   -- 60 or 3600 seconds
    time     INTEGER NOT NULL,   -- bucket start, unix seconds
    open     INTEGER NOT NULL,
    high     INTEGER NOT NULL,
    low      INTEGER NOT NULL,
    close    INTEGER NOT NULL,
    volume   INTEGER NOT NULL,
    PRIMARY KEY (market, interval, time)
) WITHOUT ROWID;

-- A trigger keeps the bars in the same transaction as the trade, whichever code
-- path inserts it. The volume saturates: an SQLite sum past 64 bits would turn
-- into a float and make the bar unreadable.
CREATE TRIGGER trades_to_candles AFTER INSERT ON trades BEGIN
    INSERT INTO candles(market,interval,time,open,high,low,close,volume)
    SELECT NEW.market, i.column1, NEW.created_at/i.column1*i.column1,
           NEW.price, NEW.price, NEW.price, NEW.price, NEW.quantity
    FROM (VALUES (60),(3600)) AS i WHERE true
    ON CONFLICT(market,interval,time) DO UPDATE SET
        high=max(high,excluded.high), low=min(low,excluded.low), close=excluded.close,
        volume=CASE WHEN volume > 9223372036854775807-excluded.volume
                    THEN 9223372036854775807 ELSE volume+excluded.volume END;
END;

-- Backfill from existing trades, in the order they happened.
INSERT INTO candles(market,interval,time,open,high,low,close,volume)
SELECT t.market, i.column1, t.created_at/i.column1*i.column1, t.price, t.price, t.price, t.price, t.quantity
FROM trades t CROSS JOIN (VALUES (60),(3600)) AS i WHERE true ORDER BY t.id
ON CONFLICT(market,interval,time) DO UPDATE SET
    high=max(high,excluded.high), low=min(low,excluded.low), close=excluded.close,
    volume=CASE WHEN volume > 9223372036854775807-excluded.volume
                THEN 9223372036854775807 ELSE volume+excluded.volume END;
