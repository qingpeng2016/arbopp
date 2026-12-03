package strategyentry

import (
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/noderelay"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/book"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/strategy_entry/distributed"
)

func (w *watch) bindDistributedExecution() {
	runtime := w.entry.distributed
	execution := &distributed.WatchExecution{
		Runtime: runtime, MapKey: w.MapKey, Outcomes: w.Outcomes,
		Opportunities: distributed.OpportunityStore{Repo: w.entry.oppRepo},
		CanTradeLocal: w.entry.canTradeLocalCreds,
		SendLocal:     w.sendLocalLeg,
		BeginTimeline: w.beginFireTimeline, EndTimeline: w.endFireTimeline,
		RecordPreAPI: w.recordPreAPI, RecordRelayTerminal: w.recordRelayOutTerminal,
	}
	execution.Bind(&w.Ops)
	w.mayInitiate = runtime.MayInitiate
	w.publishBook = w.maybeRelayBook
}

func (w *watch) recordRelayOutTerminal(platform string) {
	known := time.Now().UnixMilli()
	w.fireTimelineMu.Lock()
	defer w.fireTimelineMu.Unlock()
	if w.fireTimeline == nil {
		return
	}
	w.fireTimeline.SetTerminal(platform, nil, known)
}

func (w *watch) ingestMirrorBook(p noderelay.BookPayload) {
	if w == nil {
		return
	}
	if mk := strings.TrimSpace(p.MapKey); mk != "" && mk != w.MapKey {
		return
	}
	e := event{
		Mirror:   true,
		Platform: strings.ToUpper(strings.TrimSpace(p.Platform)),
		Kind:     strings.TrimSpace(p.Kind),
		ID:       strings.TrimSpace(p.ID),
		Bids:     relayToBookLevels(p.Bids),
		Asks:     relayToBookLevels(p.Asks),
		NotAsks:  relayToBookLevels(p.NotAsks),
		NoBids:   relayToBookLevels(p.NoBids),
		Tick:     p.Tick,
		MinSize:  p.MinSize,
		RecvAt:   time.Now(),
	}
	if p.TSUnixMs > 0 {
		e.TS = time.UnixMilli(p.TSUnixMs)
	}
	w.write(e)
}

// relayBookTopLevels TCP 镜像仅推各边最优价量（套利 yes/no 按卖一发单）。
const relayBookTopLevels = 1

// maybeRelayBook 本机官方 WS 更新后，向 peer 推送受影响 book 的 BBO（非整本 L2）。
func (w *watch) maybeRelayBook(e event) {
	if w == nil || w.entry == nil || e.Mirror {
		return
	}
	hub := w.entry.Relay()
	prof := w.entry.NodeProfile()
	if hub == nil || prof == nil || !prof.IsLocalPlatform(e.Platform) {
		return
	}
	for _, p := range w.buildRelayPayloadsFromMemory(e) {
		hub.PublishBook(p)
	}
}

func relayKindForPlatform(platform string) string {
	switch strings.ToUpper(strings.TrimSpace(platform)) {
	case appcommon.PlatformPolymarket:
		return "poly_all_book"
	case appcommon.PlatformPredict:
		return "predict_all_book"
	case appcommon.PlatformSxbet:
		return "sxbet_all_book"
	case appcommon.PlatformKalshi:
		return "kalshi_all_book"
	default:
		return ""
	}
}

// relayBookIDs 本条 WS 影响到的 book id（token / hash / ticker 等）。
func (w *watch) relayBookIDs(e event) []string {
	var ids []string
	seen := map[string]struct{}{}
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	switch e.Kind {
	case "poly_price_change":
		for _, ch := range e.Changes {
			add(ch.ID)
			if no := w.polyNoTokenForYes(ch.ID); no != "" {
				add(no)
			}
		}
	case "poly_all_book":
		add(e.ID)
		if no := w.polyNoTokenForYes(e.ID); no != "" {
			add(no)
		}
	case "sxbet_all_book":
		add(e.ID)
	case "kalshi_all_book", "kalshi_price_change":
		add(e.ID)
	case "predict_all_book":
		add(e.ID)
	default:
		add(e.ID)
	}
	return ids
}

// relayPushAllMemoryBooks 定时主动扇出本机官方平台当前内存全量簿。
func (w *watch) relayPushAllMemoryBooks(localPlatform string) {
	if w == nil || w.entry == nil || w.httpFeed || !w.feedActive() {
		return
	}
	hub := w.entry.Relay()
	prof := w.entry.NodeProfile()
	if hub == nil || prof == nil || !prof.IsLocalPlatform(localPlatform) {
		return
	}
	for _, p := range w.buildRelayPayloadsAllMemory(localPlatform) {
		hub.PublishBook(p)
	}
}

func (w *watch) buildRelayPayloadsAllMemory(platform string) []noderelay.BookPayload {
	platform = strings.ToUpper(strings.TrimSpace(platform))
	kind := relayKindForPlatform(platform)
	if kind == "" {
		return nil
	}
	var out []noderelay.BookPayload
	snap := w.Books.Snapshot()
	snap.EachPlatform(platform, func(id string, b book.Book) {
		if strings.Contains(id, ":not") {
			return
		}
		if !b.Live && len(b.Bids) == 0 && len(b.Asks) == 0 && len(b.NoBids) == 0 {
			return
		}
		tsMs := time.Now().UnixMilli()
		if !b.ExchangeTS.IsZero() {
			tsMs = b.ExchangeTS.UnixMilli()
		}
		p := noderelay.BookPayload{
			MapKey:                  w.MapKey,
			Platform:                platform,
			Kind:                    kind,
			ID:                      id,
			PlatformMarketOutcomeID: w.platformMarketOutcomeIDForBook(platform, id),
			Bids:                    bookToRelayLevels(b.Bids),
			Asks:                    bookToRelayLevels(b.Asks),
			NoBids:                  bookToRelayLevels(b.NoBids),
			Tick:                    b.Tick,
			MinSize:                 b.MinSize,
			TSUnixMs:                tsMs,
		}
		if platform == appcommon.PlatformSxbet {
			if bNo, ok := snap.Get(platform, id+":not"); ok && len(bNo.Asks) > 0 {
				p.NotAsks = bookToRelayLevels(bNo.Asks)
			}
		}
		out = append(out, p)
	})
	return out
}

func (w *watch) buildRelayPayloadsFromMemory(e event) []noderelay.BookPayload {
	platform := strings.ToUpper(strings.TrimSpace(e.Platform))
	kind := relayKindForPlatform(platform)
	if kind == "" {
		return nil
	}
	var out []noderelay.BookPayload
	tsMs := e.TS.UnixMilli()

	for _, id := range w.relayBookIDs(e) {
		b, ok := w.Books.Get(platform, id)
		if !ok {
			continue
		}
		if !b.Live && len(b.Bids) == 0 && len(b.Asks) == 0 && len(b.NoBids) == 0 {
			continue
		}
		if !b.ExchangeTS.IsZero() {
			tsMs = b.ExchangeTS.UnixMilli()
		}
		p := noderelay.BookPayload{
			MapKey:                  w.MapKey,
			Platform:                platform,
			Kind:                    kind,
			ID:                      id,
			PlatformMarketOutcomeID: w.platformMarketOutcomeIDForBook(platform, id),
			Bids:                    bookToRelayLevels(b.Bids),
			Asks:                    bookToRelayLevels(b.Asks),
			NoBids:                  bookToRelayLevels(b.NoBids),
			Tick:                    b.Tick,
			MinSize:                 b.MinSize,
			TSUnixMs:                tsMs,
		}
		if platform == appcommon.PlatformSxbet && !strings.Contains(id, ":not") {
			if bNo, ok2 := w.Books.Get(platform, id+":not"); ok2 && len(bNo.Asks) > 0 {
				p.NotAsks = bookToRelayLevels(bNo.Asks)
			} else if len(e.NotAsks) > 0 && strings.TrimSpace(e.ID) == id {
				p.NotAsks = bookToRelayLevels(e.NotAsks)
			}
		}
		out = append(out, p)
	}
	return out
}

func bookToRelayLevels(in []book.Level) []noderelay.Level {
	if len(in) == 0 {
		return nil
	}
	n := relayBookTopLevels
	if n <= 0 || n >= len(in) {
		n = len(in)
	}
	out := make([]noderelay.Level, n)
	for i := 0; i < n; i++ {
		out[i] = noderelay.Level{Price: in[i].Price, Size: in[i].Size}
	}
	return out
}

func relayToBookLevels(in []noderelay.Level) []book.Level {
	if len(in) == 0 {
		return nil
	}
	out := make([]book.Level, len(in))
	for i := range in {
		out[i] = book.Level{Price: in[i].Price, Size: in[i].Size}
	}
	return out
}

func (w *watch) platformMarketOutcomeIDForBook(platform, bookID string) string {
	if w == nil {
		return ""
	}
	bookID = strings.TrimSpace(bookID)
	if bookID == "" {
		return ""
	}
	platform = strings.ToUpper(strings.TrimSpace(platform))
	for i := range w.Outcomes {
		oc := &w.Outcomes[i]
		if !strings.EqualFold(oc.Platform, platform) {
			continue
		}
		if bookID == strings.TrimSpace(oc.YesTokenID) || bookID == strings.TrimSpace(oc.NoTokenID) {
			return strings.TrimSpace(oc.PlatformMarketOutcomeID)
		}
		if bookID == strings.TrimSpace(oc.PlatformMarketOutcomeID) {
			return bookID
		}
	}
	return ""
}
