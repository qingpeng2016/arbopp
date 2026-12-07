package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	makerarb "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/mysql"
	mysqldriver "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// FootballPipelineAuditView aiagent 报告中的 §5.1/§5.3 就绪度（与 maker_arb 同源）。
type FootballPipelineAuditView struct {
	EnableCrossMarket    bool     `json:"enable_cross_market"`
	FootballWatchMapKeys int      `json:"football_watch_map_keys"`
	Poly1X2CompleteKeys  int      `json:"poly_1x2_complete_keys"`
	SXHalf05LineKeys     int      `json:"sx_half_05_line_keys"`
	Ready51Keys          int      `json:"ready_51_keys"`
	Ready53Keys          int      `json:"ready_53_keys"`
	MakerFootballPairs   int      `json:"maker_football_pairs"`
	MakerSlotsTotal      int      `json:"maker_football_slots_total"`
	SlotsWith51Routes    int      `json:"slots_with_51_routes"`
	SlotsWith53Routes    int      `json:"slots_with_53_routes"`
	PrimaryStrategy53    int      `json:"primary_strategy_53_pairs"`
	SampleIncompleteKeys []string `json:"sample_incomplete_1x2_keys,omitempty"`
	SummaryLine          string   `json:"summary_line"`
}

// gormMySQLDSN ensures parseTime=True for gorm (aiagent .env often sets parseTime=false for database/sql).
func gormMySQLDSN(dsn string) string {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return dsn
	}
	if strings.Contains(dsn, "parseTime=false") {
		dsn = strings.ReplaceAll(dsn, "parseTime=false", "parseTime=true")
	} else if !strings.Contains(dsn, "parseTime=") {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		dsn += sep + "parseTime=true"
	}
	if !strings.Contains(dsn, "loc=") {
		dsn += "&loc=UTC"
	}
	return dsn
}

func inspectFootballPipeline(dsn string, now time.Time) *FootballPipelineAuditView {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil
	}
	gormDSN := gormMySQLDSN(dsn)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	var audit makerarb.FootballPipelineAudit
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
		db, err := gorm.Open(mysqldriver.Open(gormDSN), &gorm.Config{})
		if err != nil {
			lastErr = err
			continue
		}
		sqlDB, err := db.DB()
		if err != nil {
			lastErr = err
			continue
		}
		marketRepo := mysql.NewMarketImpl(db)
		outcomeRepo := mysql.NewMarketOutcomeImpl(db)
		platformRepo := mysql.NewPlatformImpl(db)
		configRepo := mysql.NewConfigStrategyMarkerImpl(db)

		audit, err = makerarb.AuditFootballPipeline(ctx, marketRepo, outcomeRepo, platformRepo, configRepo, now)
		_ = sqlDB.Close()
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				break
			}
			continue
		}
		lastErr = nil
		break
	}
	if lastErr != nil {
		return &FootballPipelineAuditView{SummaryLine: "审计失败: " + sanitizeText(lastErr.Error())}
	}
	v := &FootballPipelineAuditView{
		EnableCrossMarket:    audit.EnableCrossMarket,
		FootballWatchMapKeys: audit.FootballWatchMapKeys,
		Poly1X2CompleteKeys:  audit.Poly1X2CompleteKeys,
		SXHalf05LineKeys:     audit.SXHalf05LineKeys,
		Ready51Keys:          audit.Ready51Keys,
		Ready53Keys:          audit.Ready53Keys,
		MakerFootballPairs:   audit.MakerFootballPairs,
		MakerSlotsTotal:      audit.MakerSlotsTotal,
		SlotsWith51Routes:    audit.SlotsWith51Routes,
		SlotsWith53Routes:    audit.SlotsWith53Routes,
		PrimaryStrategy53:    audit.PrimaryStrategy53,
		SampleIncompleteKeys: audit.SampleIncompleteKeys,
	}
	v.SummaryLine = fmt.Sprintf(
		"足球监控场次=%d | Poly三路齐=%d | SX±0.5=%d | §5.3就绪=%d | maker足球对=%d | 槽位含§5.3路由=%d",
		v.FootballWatchMapKeys, v.Poly1X2CompleteKeys, v.SXHalf05LineKeys, v.Ready53Keys,
		v.MakerFootballPairs, v.SlotsWith53Routes,
	)
	return v
}