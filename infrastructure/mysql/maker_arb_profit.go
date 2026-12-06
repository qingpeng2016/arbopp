package mysql

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type MakerArbProfitImpl struct {
	db *gorm.DB
}

func NewMakerArbProfitImpl(db *gorm.DB) repository.MakerArbProfitRepo {
	return &MakerArbProfitImpl{db: db}
}

func (r *MakerArbProfitImpl) Create(ctx context.Context, tx *gorm.DB, row *entity.MakerArbProfit) error {
	if r == nil || row == nil || row.ArbOppNo == "" {
		return nil
	}
	if tx == nil {
		tx = r.db
	}
	return tx.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(row).Error
}

func (r *MakerArbProfitImpl) FindByArbOppNo(ctx context.Context, arbOppNo string) (*entity.MakerArbProfit, error) {
	if r == nil || r.db == nil || arbOppNo == "" {
		return nil, nil
	}
	var row entity.MakerArbProfit
	err := r.db.WithContext(ctx).Where("arb_opp_no = ?", arbOppNo).First(&row).Error
	if err == gorm.ErrRecordNotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func (r *MakerArbProfitImpl) UpdateSettlement(ctx context.Context, row *entity.MakerArbProfit) error {
	if r == nil || r.db == nil || row == nil || row.ArbOppNo == "" {
		return nil
	}
	values := map[string]any{
		"strategy_mode": row.StrategyMode, "strategy_type": row.StrategyType,
		"hedge_status": row.HedgeStatus, "sx_shares": row.SXShares, "poly_shares": row.PolyShares,
		"matched_shares": row.MatchedShares, "sx_price": row.SXPrice, "poly_price": row.PolyPrice,
		"cost_usdc": row.CostUSDC, "fee_usdc": row.FeeUSDC, "payout_usdc": row.PayoutUSDC, "profit_usdc": row.ProfitUSDC,
		"min_profit_usdc": row.MinProfitUSDC, "max_profit_usdc": row.MaxProfitUSDC, "avg_profit_usdc": row.AvgProfitUSDC,
		"min_annualized_rate": row.MinAnnualized, "max_annualized_rate": row.MaxAnnualized, "avg_annualized_rate": row.AvgAnnualized,
		"settle_at": row.SettleAt, "hold_seconds": row.HoldSeconds, "err_msg": row.ErrMsg,
		"theo_max_shares": row.TheoMaxShares, "theo_max_profit_usdc": row.TheoMaxProfitUSDC,
		"snapshot_json": row.SnapshotJSON, "filled_at": row.FilledAt,
	}
	var n int64
	if err := r.db.WithContext(ctx).Model(&entity.MakerArbProfit{}).Where("arb_opp_no = ?", row.ArbOppNo).Count(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		return r.db.WithContext(ctx).Model(&entity.MakerArbProfit{}).Where("arb_opp_no = ?", row.ArbOppNo).Updates(values).Error
	}
	cp := *row
	cp.ID = 0
	return r.db.WithContext(ctx).Create(&cp).Error
}

func (r *MakerArbProfitImpl) EventEndTimes(ctx context.Context, mapKey string) ([]string, error) {
	if r == nil || r.db == nil || mapKey == "" {
		return nil, nil
	}
	var raws []string
	err := r.db.WithContext(ctx).Raw(
		`SELECT event_end_time FROM market WHERE map_key = ? AND event_end_time IS NOT NULL AND event_end_time <> ''`,
		mapKey,
	).Scan(&raws).Error
	return raws, err
}

func (r *MakerArbProfitImpl) BackfillFromOrders(ctx context.Context) (int64, error) {
	if r == nil || r.db == nil {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Exec(`
INSERT IGNORE INTO maker_arb_profit (
  arb_opp_no, strategy_mode, strategy_type, map_key, is_sim, node, hedge_status,
  sx_shares, poly_shares, matched_shares, sx_price, poly_price,
  cost_usdc, fee_usdc, payout_usdc, profit_usdc,
  min_profit_usdc, max_profit_usdc, avg_profit_usdc,
  min_quote_shares, max_quote_shares, quote_shares,
  theo_max_shares, theo_max_profit_usdc, limit_reason, snapshot_json, err_msg, filled_at
)
SELECT
  o.arb_opp_no,
  'MAKER_ARB',
  CASE
    WHEN MAX(o.strategy_type) IN ('', 'maker_arb') THEN 'BINARY_YES_NO'
    ELSE MAX(o.strategy_type)
  END,
  MAX(o.map_key),
  MAX(o.is_sim),
  IFNULL(MAX(o.node), ''),
  CASE
    WHEN IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0) <= 0
      OR IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0) <= 0 THEN 'FAILED'
    ELSE 'FULL'
  END,
  IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
  IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0),
  LEAST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ),
  IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_price END), 0),
  IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_price END), 0),
  IFNULL(SUM(o.trade_amount), 0) + IFNULL(SUM(o.fee), 0),
  IFNULL(SUM(o.fee), 0),
  LEAST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ),
  LEAST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ) - IFNULL(SUM(o.trade_amount), 0) - IFNULL(SUM(o.fee), 0),
  LEAST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ) - IFNULL(SUM(o.trade_amount), 0) - IFNULL(SUM(o.fee), 0),
  GREATEST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ) - IFNULL(SUM(o.trade_amount), 0) - IFNULL(SUM(o.fee), 0),
  (
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0)
    + IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ) / 2 - IFNULL(SUM(o.trade_amount), 0) - IFNULL(SUM(o.fee), 0),
  0, 0,
  IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
  LEAST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ),
  LEAST(
    IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0),
    IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
  ) - IFNULL(SUM(o.trade_amount), 0) - IFNULL(SUM(o.fee), 0),
  'no_book_snapshot',
  JSON_OBJECT('source','backfill_orders','limit_reason','no_book_snapshot'),
  CASE
    WHEN IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0) > 0
      AND IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0) > 0 THEN ''
    ELSE IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN NULLIF(o.err_msg, '') END), '')
  END,
  MIN(o.created_at)
FROM orders o
WHERE (o.strategy_mode='MAKER_ARB' OR o.strategy_type='maker_arb') AND o.arb_opp_no<>''
GROUP BY o.arb_opp_no`)
	return res.RowsAffected, res.Error
}
