package boot

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/http/crypto/prediction/fb"
	"go.uber.org/zap"
)

func NewFBRepoFromPlatform(catalog *PlatformCatalog) httprepo.FBRepo {
	p, ok := catalog.Get(appcommon.PlatformFB)
	if !ok {
		return nil
	}
	var cfg struct {
		TokenURL    string   `json:"token_url"`
		AppAPIBase  string   `json:"app_api_base_url"`
		AppAPIBases []string `json:"app_api_base_urls"`
		CurrencyID  int      `json:"currency_id"`
	}
	if raw := derefStr(p.ExtraConfig); raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			notification.SendErrorLog(context.Background(), "platform-fb-invalid-config",
				zap.String("reason", "extra_config must be a JSON object"))
			return nil
		}
	}
	tokenURL, appBase := strings.TrimSpace(cfg.TokenURL), strings.TrimSpace(cfg.AppAPIBase)
	if tokenURL == "" {
		// Existing installations put the full GET token URL in market_api_base_url.
		tokenURL = derefStr(p.MarketAPIBaseURL)
	} else if appBase == "" && len(cfg.AppAPIBases) == 0 {
		appBase = derefStr(p.MarketAPIBaseURL)
	}
	client, err := fb.New(tokenURL, appBase, &http.Client{Timeout: platformTimeout(&p)}, cfg.AppAPIBases...)
	if err != nil {
		notification.SendErrorLog(context.Background(), "platform-fb-invalid-config", zap.Error(err))
		return nil
	}
	client.SetQuoteCurrencyID(cfg.CurrencyID)
	return client
}
