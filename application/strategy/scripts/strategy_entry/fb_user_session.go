package strategyentry

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	"go.uber.org/zap"
)

// FBUserSession 是本机登录写入 platform.user_token 的内存副本。
type FBUserSession struct {
	Token   string
	APIBase string
}

func (s FBUserSession) Ready() bool {
	return strings.TrimSpace(s.Token) != "" && strings.HasPrefix(strings.TrimSpace(s.APIBase), "https://")
}

// FBUserSession 热路径只读内存。空表示还没写入登录 token。
func (e *Entry) FBUserSession() FBUserSession {
	if e == nil {
		return FBUserSession{}
	}
	v := e.fbUserBox.Load()
	if v == nil {
		return FBUserSession{}
	}
	sess, _ := v.(FBUserSession)
	return sess
}

// refreshFBUserToken reconcile 每 20 秒读一次 platform.user_token。失败时保留上一份内存。
func (e *Entry) refreshFBUserToken(ctx context.Context) {
	if e == nil || e.platformRepo == nil {
		return
	}
	row, err := e.platformRepo.FindOne(ctx, nil, map[string]interface{}{
		"slug = ?": "FB",
	}, "")
	if err != nil {
		notification.SendErrorLog(ctx, "strategy_entry-fb-user-token-read-failed", zap.Error(err))
		return
	}
	next := parseFBUserToken(derefString(row.UserToken))
	prev := e.FBUserSession()
	e.fbUserBox.Store(next)
	if prev.Token != next.Token || prev.APIBase != next.APIBase {
		logger.InfoZ(ctx, "strategy_entry-fb-user-token-refreshed",
			zap.Int("token_len", len(next.Token)),
			zap.Bool("ready", next.Ready()))
	}
}

func parseFBUserToken(raw string) FBUserSession {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return FBUserSession{}
	}
	var body struct {
		Token   string `json:"token"`
		APIBase string `json:"api_base"`
	}
	if json.Unmarshal([]byte(raw), &body) == nil && strings.TrimSpace(body.Token) != "" {
		return FBUserSession{
			Token:   strings.TrimSpace(body.Token),
			APIBase: strings.TrimRight(strings.TrimSpace(body.APIBase), "/"),
		}
	}
	return FBUserSession{}
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
