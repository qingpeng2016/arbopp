package strategyentry

import (
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
)

func (w *watch) publishHTTPBooks(batch map[string][]event, start time.Time) {
	if !w.feedActive() {
		return
	}
	hub := w.entry.Relay()
	if hub == nil {
		return
	}
	for platform, events := range batch {
		payload := noderelay.BookPayload{
			MapKey: w.MapKey, Platform: platform, Kind: noderelay.BookHTTPRound, TSUnixMs: start.UnixMilli(),
		}
		for _, ev := range events {
			b, ok := w.Books.Get(platform, ev.ID)
			if !ok || !b.Live {
				continue
			}
			p := noderelay.BookPayload{
				ID: ev.ID, Bids: bookToRelayLevels(b.Bids), Asks: bookToRelayLevels(b.Asks),
				NoBids: bookToRelayLevels(b.NoBids), Tick: b.Tick, MinSize: b.MinSize, TSUnixMs: b.ExchangeTS.UnixMilli(),
			}
			if platform == appcommon.PlatformSxbet {
				if no, ok := w.Books.Get(platform, ev.ID+":not"); ok && no.Live {
					p.NotAsks = bookToRelayLevels(no.Asks)
				}
			}
			payload.HTTPBooks = append(payload.HTTPBooks, p)
		}
		hub.PublishBook(payload)
	}
}

func (w *watch) ingestHTTPMirror(p noderelay.BookPayload) {
	platform := strings.ToUpper(strings.TrimSpace(p.Platform))
	kind, ok := httpBookKinds[platform]
	if !ok || !w.httpFeed || !w.feedActive() {
		return
	}
	events := make([]event, 0, len(p.HTTPBooks))
	for _, row := range p.HTTPBooks {
		if _, ok := w.outcomeIDOf(platform, row.ID); !ok || row.TSUnixMs <= 0 {
			continue
		}
		events = append(events, event{
			Platform: platform, Kind: kind, ID: row.ID,
			Bids: relayToBookLevels(row.Bids), Asks: relayToBookLevels(row.Asks), NoBids: relayToBookLevels(row.NoBids),
			NotAsks: relayToBookLevels(row.NotAsks), Tick: row.Tick, MinSize: row.MinSize, TS: time.UnixMilli(row.TSUnixMs),
		})
	}
	// TCP 帧只更新镜像簿，策略由本机 HTTP 取数轮次触发。
	w.applyHTTPBooks(map[string][]event{platform: events})
}
