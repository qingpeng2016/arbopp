package mysql

import (
	"encoding/json"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

// blockedOpportunity 只收录已经进入实际发单预检的风控拦截。
// 历史行没有 selected_for_order 时，以预检原因确认是否已选中。
func blockedOpportunity(row *entity.ArbBinaryOpportunity) bool {
	if row == nil || row.ExtData == nil {
		return false
	}
	var ext struct {
		Ordered          *bool  `json:"ordered"`
		SelectedForOrder *bool  `json:"selected_for_order"`
		Reason           string `json:"skip_order_reason"`
	}
	if json.Unmarshal([]byte(*row.ExtData), &ext) != nil || ext.Ordered == nil || *ext.Ordered {
		return false
	}
	// New rows mark whether the candidate reached the actual order preflight.
	// Persist every selected-but-blocked reason so risk tuning can be measured
	// from historical data. Legacy rows without that marker keep the old
	// allowlist to avoid turning ordinary candidate scans into audit noise.
	if ext.SelectedForOrder != nil {
		return *ext.SelectedForOrder
	}
	return blockedReason(ext.Reason)
}

func blockedReason(reason string) bool {
	switch reason {
	case "fb_sale_check_failed", "fb_sale_closed", "fb_order_failed_poly_not_sent", "fb_poly_serial_price_limit",
		"size_check_failed", "predict_fee_shares_gt_book", "non_terminal_orders", "map_key_lock_unavailable", "max_order_count_reached":
		return true
	default:
		return false
	}
}

// persistBlockedOpportunities copies the stored discovery snapshot atomically with its source row.
// Keep the projection consistent with migration_arb_binary_opportunity_blocked.sql.
func persistBlockedOpportunities(tx *gorm.DB, rows []*entity.ArbBinaryOpportunity) error {
	ids := make([]uint, 0, len(rows))
	for _, row := range rows {
		if blockedOpportunity(row) {
			ids = append(ids, row.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return tx.Exec(`INSERT INTO arb_binary_opportunity_blocked (
    opportunity_id, opp_kind, map_key, category, sub_category, competition, competition_en,
    skip_order_reason, node, selected_for_order, blocked_at_ms, snapshot_at, snapshot_at_ms,
    leg_1_platform, leg_1_info, leg_1_best_ask, leg_1_order_books, leg_2_platform, leg_2_info,
    leg_2_best_ask, leg_2_order_books, leg_3_platform, leg_3_info, leg_3_best_ask, leg_3_order_books,
    total_cost, profit_space, arb_qty, arb_profit, planned_qty, planned_profit_usd, threshold_key,
    threshold_value, ext_data
)
SELECT
    o.id, o.opp_kind, o.map_key, o.category, o.sub_category, o.competition, o.competition_en,
    JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')),
    LEFT(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.node')), 32),
    CASE JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order')) WHEN 'true' THEN 1 WHEN 'false' THEN 0 ELSE CASE WHEN LEFT(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')), 3) = 'fb_' THEN 1 END END,
    COALESCE(CASE WHEN JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.blocked_at_ms')) IN ('INTEGER','UNSIGNED INTEGER','DOUBLE','DECIMAL') THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.blocked_at_ms')) AS UNSIGNED) END, o.snapshot_at_ms),
    o.snapshot_at, o.snapshot_at_ms, o.leg_1_platform, o.leg_1_info, o.leg_1_best_ask,
    o.leg_1_order_books, o.leg_2_platform, o.leg_2_info, o.leg_2_best_ask, o.leg_2_order_books,
    o.leg_3_platform, o.leg_3_info, o.leg_3_best_ask, o.leg_3_order_books, o.total_cost, o.profit_space,
    o.arb_qty, o.arb_profit,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) IN ('INTEGER','UNSIGNED INTEGER','DOUBLE','DECIMAL') THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) AS DECIMAL(20,8)) END,
    (CASE WHEN JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) IN ('INTEGER','UNSIGNED INTEGER','DOUBLE','DECIMAL') THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.order_qty')) AS DECIMAL(20,8)) END) * (CASE WHEN o.opp_kind='ONE_X2_NO_TRIPLE' THEN 2 ELSE 1 END - o.total_cost),
    o.threshold_key, o.threshold_value, IF(JSON_VALID(o.ext_data), o.ext_data, '{}')
FROM arb_binary_opportunity o
WHERE o.id IN ?
  AND JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.ordered') = CAST('false' AS JSON)
      AND JSON_TYPE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')) = 'STRING'
      AND (
        JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order')) = 'true'
        OR (
          JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.selected_for_order') IS NULL
          AND JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(o.ext_data), o.ext_data, '{}'), '$.skip_order_reason')) IN ('fb_sale_check_failed', 'fb_sale_closed', 'fb_order_failed_poly_not_sent', 'fb_poly_serial_price_limit', 'size_check_failed', 'predict_fee_shares_gt_book', 'non_terminal_orders', 'map_key_lock_unavailable', 'max_order_count_reached')
        )
      )
ON DUPLICATE KEY UPDATE opportunity_id=arb_binary_opportunity_blocked.opportunity_id`, ids).Error
}
