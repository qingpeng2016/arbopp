#!/usr/bin/env python3
"""Check whether min_amount=max_amount=1.20 buys fewer shares than venue minimums.

Strategy 1 sizes both legs as shares = amount / cheaper ask.
This script does not place orders. It reads public Polymarket sports books,
the SX Bet public trade tape, and prints how often 1.20 would fall under the floor.
"""

import json
import statistics
import urllib.parse
import urllib.request
from collections import Counter
from datetime import datetime, timedelta, timezone

AMOUNT = 1.20
UA = {"User-Agent": "arbopp-analysis", "Accept": "application/json"}
NOW = datetime.now(timezone.utc)
CUTOFF = NOW - timedelta(days=5)


def get_json(url, timeout=25):
    last = None
    for _ in range(4):
        try:
            req = urllib.request.Request(url, headers=UA)
            with urllib.request.urlopen(req, timeout=timeout) as resp:
                return json.loads(resp.read().decode())
        except Exception as exc:
            last = exc
    raise last


def pct(n, d):
    return 0.0 if d == 0 else 100.0 * n / d


def bucket_price(p):
    if p <= 0.24:
        return "<=0.24 (1.20 buys >=5 sh)"
    if p <= 0.40:
        return "0.24-0.40 (3-5 sh)"
    if p <= 0.60:
        return "0.40-0.60 (2-3 sh)"
    return ">0.60 (<2 sh)"


def summarize_prices(name, prices, floor_shares):
    prices = [p for p in prices if 0 < p < 1]
    print(f"\n== {name}: n={len(prices)} ==")
    if not prices:
        print("no prices")
        return
    prices.sort()
    def q(x):
        return prices[min(len(prices) - 1, int(x * (len(prices) - 1)))]
    shares = [AMOUNT / p for p in prices]
    under = sum(1 for s in shares if s + 1e-9 < floor_shares)
    print(
        f"price p10={q(0.1):.3f} p50={q(0.5):.3f} p90={q(0.9):.3f} "
        f"implied shares at $1.20: p10={AMOUNT/q(0.9):.2f} p50={AMOUNT/q(0.5):.2f} p90={AMOUNT/q(0.1):.2f}"
    )
    print(f"below {floor_shares:g} shares: {under}/{len(prices)} ({pct(under, len(prices)):.1f}%)")
    counts = Counter(bucket_price(p) for p in prices)
    for k, v in counts.most_common():
        print(f"  {k}: {v} ({pct(v, len(prices)):.1f}%)")


def poly_sports():
    sports = get_json("https://gamma-api.polymarket.com/sports")
    want = {"epl", "nba", "ucl", "lal", "bun", "sea", "mls", "fl1"}
    tag_ids = []
    for s in sports:
        if str(s.get("sport", "")).lower() in want:
            for part in str(s.get("tags", "")).split(","):
                part = part.strip()
                if part.isdigit() and part not in ("1", "100639"):
                    tag_ids.append(int(part))
    tag_ids = sorted(set(tag_ids))[:12]
    markets = []
    seen = set()
    for tag in tag_ids:
        url = (
            "https://gamma-api.polymarket.com/events?active=true&closed=false&limit=40&tag_id="
            + str(tag)
        )
        try:
            events = get_json(url)
        except Exception as exc:
            print("poly events", tag, type(exc).__name__)
            continue
        if not isinstance(events, list):
            continue
        for ev in events:
            title = ev.get("title") or ""
            for m in ev.get("markets") or []:
                cid = m.get("conditionId") or m.get("id")
                if not cid or cid in seen:
                    continue
                if not m.get("enableOrderBook", True):
                    continue
                seen.add(cid)
                try:
                    prices = json.loads(m.get("outcomePrices") or "[]")
                    prices = [float(x) for x in prices]
                except (TypeError, ValueError, json.JSONDecodeError):
                    prices = []
                markets.append(
                    {
                        "title": title,
                        "question": m.get("question") or "",
                        "min": float(m.get("orderMinSize") or 0),
                        "prices": [p for p in prices if 0 < p < 1],
                        "vol": float(m.get("volume24hr") or 0),
                    }
                )
    print(f"\n== POLY sports books: markets={len(markets)} tags={tag_ids} ==")
    mins = Counter(round(m["min"], 4) for m in markets)
    print("orderMinSize:", dict(mins.most_common(8)))
    # Each outcome price is a price we might have to pay on that leg.
    leg_prices = []
    blocked = 0
    checked = 0
    for m in markets:
        floor = m["min"] if m["min"] > 0 else 5.0
        for p in m["prices"]:
            leg_prices.append(p)
            checked += 1
            if AMOUNT / p + 1e-9 < floor:
                blocked += 1
    print(
        f"legs where $1.20 buys fewer shares than that market's orderMinSize: "
        f"{blocked}/{checked} ({pct(blocked, checked):.1f}%)"
    )
    traded = [m for m in markets if m["vol"] > 0]
    print(f"markets with volume24hr>0: {len(traded)}/{len(markets)}")
    summarize_prices("POLY current sports outcome prices", leg_prices, 5)
    # Cheap-leg view: the strategy uses the cheaper of the two asks.
    cheap = []
    cheap_blocked = 0
    for m in markets:
        if len(m["prices"]) < 2:
            continue
        p = min(m["prices"])
        cheap.append(p)
        floor = m["min"] if m["min"] > 0 else 5.0
        if AMOUNT / p + 1e-9 < floor:
            cheap_blocked += 1
    print(
        f"cheaper outcome of the same poly book, $1.20 under orderMinSize: "
        f"{cheap_blocked}/{len(cheap)} ({pct(cheap_blocked, len(cheap)):.1f}%)"
    )


def sx_trades():
    trades = []
    key = ""
    pages = 0
    while pages < 40:
        q = {"pageSize": "100"}
        if key:
            q["paginationKey"] = key
        url = "https://api.sx.bet/trades-v3/public?" + urllib.parse.urlencode(q)
        data = get_json(url)
        blob = data.get("data") or {}
        batch = blob.get("trades") or []
        pages += 1
        if not batch:
            break
        oldest = None
        for t in batch:
            if t.get("isParlay"):
                continue
            try:
                stake = int(t["totalStake"]) / 1e6
                ret = int(t["totalReturn"]) / 1e6
            except (KeyError, TypeError, ValueError):
                continue
            if stake <= 0 or ret <= 0:
                continue
            price = stake / ret
            if not (0 < price < 1):
                continue
            bt = t.get("betTime") or ""
            try:
                when = datetime.fromisoformat(bt.replace("Z", "+00:00"))
            except ValueError:
                when = None
            if when and when < CUTOFF:
                oldest = when
                continue
            trades.append(
                {
                    "stake": stake,
                    "shares": ret,
                    "price": price,
                    "sport": t.get("sportId"),
                    "league": t.get("leagueLabel") or "",
                }
            )
            if when and (oldest is None or when < oldest):
                oldest = when
        key = blob.get("nextKey") or ""
        if not key or (oldest and oldest < CUTOFF):
            break
    print(f"\n== SX public tape ~5d: trades={len(trades)} pages={pages} ==")
    if not trades:
        return
    stakes = sorted(t["stake"] for t in trades)
    under1 = sum(1 for s in stakes if s + 1e-9 < 1)
    print(
        f"stake USDC p10={stakes[len(stakes)//10]:.2f} p50={statistics.median(stakes):.2f} "
        f"p90={stakes[int(len(stakes)*0.9)]:.2f} below $1 min: {under1}/{len(stakes)}"
    )
    shares = sorted(t["shares"] for t in trades)
    under5 = sum(1 for s in shares if s + 1e-9 < 5)
    print(
        f"payout shares p10={shares[len(shares)//10]:.2f} p50={statistics.median(shares):.2f} "
        f"p90={shares[int(len(shares)*0.9)]:.2f} below 5 shares: {under5}/{len(shares)} ({pct(under5, len(shares)):.1f}%)"
    )
    summarize_prices("SX fill prices (stake/payout)", [t["price"] for t in trades], 5)
    # If we had copied the fill price with a $1.20 budget, SX stake is $1.20 when this leg is the cheap one.
    print("SX orderSizeMinimum is $1 stake. A $1.20 budget is above that floor on the cheap leg.")


def main():
    print(f"amount={AMOUNT} now={NOW.isoformat()} cutoff={CUTOFF.isoformat()}")
    print("shares = amount / cheaper_ask. Poly floor is per-market orderMinSize. SX floor is $1 stake.")
    try:
        poly_sports()
    except Exception as exc:
        print("POLY failed", type(exc).__name__, exc)
    try:
        sx_trades()
    except Exception as exc:
        print("SX failed", type(exc).__name__, exc)


if __name__ == "__main__":
    main()
