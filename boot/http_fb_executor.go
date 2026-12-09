package boot

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	appcommon "github.com/gph-tech/fgmm-strategy-bitfinex/application/common"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/notification"
	httprepo "github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/repository"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/http/crypto/prediction/fb"
	"go.uber.org/zap"
)

// NewFBExecutorFromPlatform wires the fb_browser_executor HTTP client (env + platform.extra_config).
func NewFBExecutorFromPlatform(catalog *PlatformCatalog) httprepo.FBExecutorRepo {
	baseURL := strings.TrimSpace(os.Getenv("FB_EXECUTOR_URL"))
	secret := strings.TrimSpace(os.Getenv("FB_EXECUTOR_SECRET"))
	if p, ok := catalog.Get(appcommon.PlatformFB); ok {
		var cfg struct {
			ExecutorBaseURL string `json:"executor_base_url"`
			ExecutorSecret  string `json:"executor_secret"`
		}
		if raw := derefStr(p.ExtraConfig); raw != "" {
			_ = json.Unmarshal([]byte(raw), &cfg)
		}
		if v := strings.TrimSpace(cfg.ExecutorBaseURL); v != "" {
			baseURL = v
		}
		if v := strings.TrimSpace(cfg.ExecutorSecret); v != "" {
			secret = v
		}
	}
	if baseURL == "" {
		baseURL = "http://127.0.0.1:18080"
	}
	return newFBExecutorClient(catalog, baseURL, secret, 45*time.Second)
}

// NewFBExecutorLongFromPlatform 批量 favorite-matches 等长耗时调用。
func NewFBExecutorLongFromPlatform(catalog *PlatformCatalog) httprepo.FBExecutorRepo {
	baseURL := strings.TrimSpace(os.Getenv("FB_EXECUTOR_URL"))
	secret := strings.TrimSpace(os.Getenv("FB_EXECUTOR_SECRET"))
	if p, ok := catalog.Get(appcommon.PlatformFB); ok {
		var cfg struct {
			ExecutorBaseURL string `json:"executor_base_url"`
			ExecutorSecret  string `json:"executor_secret"`
		}
		if raw := derefStr(p.ExtraConfig); raw != "" {
			_ = json.Unmarshal([]byte(raw), &cfg)
		}
		if v := strings.TrimSpace(cfg.ExecutorBaseURL); v != "" {
			baseURL = v
		}
		if v := strings.TrimSpace(cfg.ExecutorSecret); v != "" {
			secret = v
		}
	}
	if baseURL == "" {
		baseURL = "http://127.0.0.1:18080"
	}
	return newFBExecutorClient(catalog, baseURL, secret, 320*time.Second)
}

func newFBExecutorClient(catalog *PlatformCatalog, baseURL, secret string, timeout time.Duration) httprepo.FBExecutorRepo {
	_ = catalog
	client, err := fb.NewExecutorClient(baseURL, secret, &http.Client{Timeout: timeout})
	if err != nil {
		notification.SendErrorLog(context.Background(), "platform-fb-executor-invalid-config", zap.Error(err))
		return nil
	}
	return client
}