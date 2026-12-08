package strategyentry

import (
	"context"
	"encoding/json"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	httpentity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
	persistententity "github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
)

const fbPrewarmCooldown = 8 * time.Second

func (e *Entry) maybePrewarmFBWatch(w *watch) {
	if e == nil || e.fbExecutor == nil || w == nil || len(w.fbSelections) == 0 || w.Ctx.Err() != nil {
		return
	}
	req, ok := fbPrewarmReqFromWatch(w)
	if !ok {
		return
	}
	e.fbPrewarmMu.Lock()
	if e.fbPrewarmAt == nil {
		e.fbPrewarmAt = make(map[int64]time.Time)
	}
	if t, exists := e.fbPrewarmAt[req.MatchID]; exists && time.Since(t) < fbPrewarmCooldown {
		e.fbPrewarmMu.Unlock()
		return
	}
	e.fbPrewarmAt[req.MatchID] = time.Now()
	e.fbPrewarmMu.Unlock()

	parent := w.Ctx
	if parent == nil {
		parent = context.Background()
	}
	go func() {
		ctx, cancel := context.WithTimeout(parent, 90*time.Second)
		defer cancel()
		_ = e.fbExecutor.PrewarmMatch(ctx, req)
	}()
}

func fbPrewarmReqFromWatch(w *watch) (httpentity.FBPrewarmReq, bool) {
	if len(w.fbSelections) == 0 {
		return httpentity.FBPrewarmReq{}, false
	}
	sel := w.fbSelections[0].selection
	var oc *persistententity.MarketOutcome
	for i := range w.Outcomes {
		if w.Outcomes[i].Platform != appcommon.PlatformFB {
			continue
		}
		s, ok := fbSelection(&w.Outcomes[i])
		if !ok || s.MatchID != sel.MatchID {
			continue
		}
		if s.Type == sel.Type || oc == nil {
			copy := w.Outcomes[i]
			oc = &copy
			if s.Type == sel.Type {
				break
			}
		}
	}
	if oc == nil {
		return httpentity.FBPrewarmReq{}, false
	}
	var cfg struct {
		LeagueID int64 `json:"league_id"`
	}
	if oc.Config != nil {
		_ = json.Unmarshal([]byte(*oc.Config), &cfg)
	}
	req := httpentity.FBPrewarmReq{
		MatchID:       sel.MatchID,
		LeagueID:      cfg.LeagueID,
		MatchName:     deref(oc.MarketName),
		OutcomeName:   deref(oc.OutcomeName),
		LeagueName:    deref(oc.Competition),
		MarketID:      sel.MarketID,
		PinSelection:  true,
		SelectionType: pickFBPrewarmSelection(w, sel.MatchID),
	}
	return req, req.MatchID > 0
}

// pickFBPrewarmSelection 预热时点选本场套利腿的 1X2 选项，便于 place-bet 走注单快路径。
func pickFBPrewarmSelection(w *watch, matchID int64) int {
	for _, fs := range w.fbSelections {
		if fs.selection.MatchID == matchID && fs.selection.Type >= 1 && fs.selection.Type <= 3 {
			return fs.selection.Type
		}
	}
	for i := range w.Outcomes {
		if w.Outcomes[i].Platform != appcommon.PlatformFB {
			continue
		}
		s, ok := fbSelection(&w.Outcomes[i])
		if !ok || s.MatchID != matchID {
			continue
		}
		if s.Type >= 1 && s.Type <= 3 {
			return s.Type
		}
	}
	return 1
}