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

func (r *MakerArbProfitImpl) BackfillFromOrders(ctx context.Context) (int64, error) {
	if r == nil || r.db == nil {
		return 0, nil
	}
	res := r.db.WithContext(ctx).Exec(`
INSERT IGNORE INTO maker_arb_profit (
  arb_opp_no, strategy_type, map_key, is_sim, node, hedge_status,
  sx_shares, poly_shares, matched_shares, sx_price, poly_price,
  cost_usdc, fee_usdc, payout_usdc, profit_usdc,
  min_quote_shares, max_quote_shares, quote_shares,
  theo_max_shares, theo_max_profit_usdc, limit_reason, snapshot_json, err_msg, filled_at
)
SELECT
  o.arb_opp_no,
  'maker_arb',
  MAX(o.map_key),
  MAX(o.is_sim),
  IFNULL(MAX(o.node), ''),
  CASE
    WHEN IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0) <= 0 THEN 'FAILED'
    WHEN ABS(
      IFNULL(MAX(CASE WHEN o.platform='SXBET' THEN o.trade_qty END), 0)
      - IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.trade_qty END), 0)
    ) > 0.05 THEN 'PARTIAL'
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
  IFNULL(MAX(CASE WHEN o.platform='POLYMARKET' THEN o.err_msg END), ''),
  MIN(o.created_at)
FROM orders o
WHERE o.strategy_type='maker_arb' AND o.arb_opp_no<>''
GROUP BY o.arb_opp_no`)
	return res.RowsAffected, res.Error
}
