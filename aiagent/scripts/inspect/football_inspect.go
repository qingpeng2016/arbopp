package main

import "time"

// FootballPipelineAuditView 保留诊断报告的 JSON 结构。运行时路由已经由 strategy_entry 直接计算。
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

func inspectFootballPipeline(_ string, _ time.Time) *FootballPipelineAuditView {
	return &FootballPipelineAuditView{EnableCrossMarket: true, SummaryLine: "足球 §5.1/§5.3 路由已由 strategy_entry 盘口热路径计算"}
}
