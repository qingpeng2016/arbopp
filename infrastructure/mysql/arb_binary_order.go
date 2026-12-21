package mysql

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type ArbBinaryOrderImpl struct {
	db *gorm.DB
}

func NewArbBinaryOrderImpl(db *gorm.DB) repository.ArbBinaryOrderRepo {
	return &ArbBinaryOrderImpl{db: db}
}

func (r *ArbBinaryOrderImpl) ClaimRepair(ctx context.Context, source string, filledID, emptyID uint, repair *entity.ArbBinaryOrder) (bool, error) {
	claimed := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var legs []entity.ArbBinaryOrder
		lock := clause.Locking{Strength: "UPDATE"}
		if err := tx.Clauses(lock).Where("arb_opp_no = ?", source).Order("id").Find(&legs).Error; err != nil {
			return err
		}
		if len(legs) != 2 {
			return nil
		}
		for _, leg := range legs {
			if leg.IsSim != 0 || leg.MapKey != repair.MapKey || leg.OrderTrigger != entity.OrderTriggerLocal ||
				leg.StrategyMode != entity.StrategyModeWSTaker || leg.StrategyType != "BINARY_YES_NO" {
				return nil
			}
			// 交易所可先于定时同步给出终态，但不能与已写回的结果冲突。
			switch leg.ID {
			case filledID:
				if leg.Status != "PENDING" && !leg.TradeQty.IsPositive() {
					return nil
				}
			case emptyID:
				if !leg.TradeQty.IsZero() || (leg.Status != "PENDING" && leg.Status != "ERROR" && leg.Status != "NO_FILL") {
					return nil
				}
				if leg.Status == "PENDING" && strings.TrimSpace(leg.PlatformOrderID) != "" {
					return nil
				}
			default:
				return nil
			}
		}
		// 按原始订单串行化。当前读可见上一个事务的占位，即使它尚未收到平台单号。
		var existing []entity.ArbBinaryOrder
		if err := tx.Clauses(lock).Where("arb_opp_no = ?", repair.ArbOppNo).Limit(1).Find(&existing).Error; err != nil {
			return err
		}
		var retries []entity.ArbBinaryOrder
		if err := tx.Clauses(lock).Where("arb_opp_no LIKE ?", repair.ArbOppNo+"-retry-%").Limit(1).Find(&retries).Error; err != nil {
			return err
		}
		// A source may have at most one retry. This keeps a persistent exchange
		// rejection from becoming a one-second database/order spam loop.
		if len(retries) != 0 {
			return nil
		}
		if len(existing) != 0 {
			previous := existing[0]
			// A repair rejected solely because its price was not aligned to the
			// market tick can be retried after the caller recalculates the price.
			// Keep the failed row for audit and give the retry a distinct id.
			if strings.EqualFold(strings.TrimSpace(previous.Status), "ERROR") && previous.TradeQty.IsZero() &&
				strings.TrimSpace(previous.PlatformOrderID) == "" && strings.Contains(strings.ToLower(previous.ErrMsg), "minimum tick size rule") {
				retryID := time.Now().UnixNano()
				repair.ArbOppNo = fmt.Sprintf("%s-retry-%d", repair.ArbOppNo, retryID)
				repair.ClientOrderID = fmt.Sprintf("%s-retry-%d", repair.ClientOrderID, retryID)
			} else {
				return nil
			}
		}
		if err := tx.Create(repair).Error; err != nil {
			return err
		}
		claimed = true
		return nil
	})
	return claimed && err == nil, err
}

func (r *ArbBinaryOrderImpl) BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ArbBinaryOrder) error {
	if tx == nil {
		tx = r.db
	}
	if len(list) == 0 {
		return nil
	}
	return tx.WithContext(ctx).CreateInBatches(list, 100).Error
}

func (r *ArbBinaryOrderImpl) DeleteWhere(ctx context.Context, tx *gorm.DB, where map[string]interface{}) error {
	if tx == nil {
		tx = r.db
	}
	if len(where) == 0 {
		return nil
	}
	db := tx.WithContext(ctx).Model(&entity.ArbBinaryOrder{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	return db.Delete(&entity.ArbBinaryOrder{}).Error
}

func (r *ArbBinaryOrderImpl) ListForFillSync(ctx context.Context, limit int, onlyMissing bool) ([]*entity.ArbBinaryOrder, error) {
	q := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("is_sim = 0").
		// 有平台单号，或 ERROR 的 err_msg 里藏了 orderID（Poly FAK 400）
		Where("(platform_order_id <> '' OR (platform_order_id = '' AND err_msg LIKE ?))", "%orderID%").
		Order("CASE WHEN status = 'PENDING' THEN 0 ELSE 1 END, id asc")
	if onlyMissing {
		// FB 无手续费，不因 fee=0 反复查询已确认/已拒绝的注单。
		q = q.Where("(platform <> 'FB' OR status = 'PENDING' OR (status = 'ERROR' AND err_msg LIKE ?))", "fb order pending confirm:%")
		// 未成交/部分/错误/挂起需回查；FILLED 且 trade_qty>0 仅在 fee 仍为 0 时补手续费。
		q = q.Where(`(
			trade_qty = 0
			OR fee = 0
			OR UPPER(TRIM(status)) IN ?
		)`, []string{"NO_FILL", "PARTIAL", "ERROR", "PENDING", "OPEN", "LIVE", ""})
	}
	if limit > 0 {
		q = q.Limit(limit)
	}
	var list []*entity.ArbBinaryOrder
	if err := q.Find(&list).Error; err != nil {
		return nil, err
	}
	return list, nil
}

func (r *ArbBinaryOrderImpl) FindByClientOrderID(ctx context.Context, clientOrderID string) (*entity.ArbBinaryOrder, error) {
	clientOrderID = strings.TrimSpace(clientOrderID)
	if clientOrderID == "" {
		return nil, nil
	}
	var row entity.ArbBinaryOrder
	err := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("client_order_id = ?", clientOrderID).
		Order("id desc").
		First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (r *ArbBinaryOrderImpl) FindLatestRoutedPeer(ctx context.Context, mapKey, platform string) (*entity.ArbBinaryOrder, error) {
	mapKey = strings.TrimSpace(mapKey)
	platform = strings.ToUpper(strings.TrimSpace(platform))
	if mapKey == "" || platform == "" {
		return nil, nil
	}
	var row entity.ArbBinaryOrder
	err := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("map_key = ? AND UPPER(TRIM(platform)) = ? AND UPPER(TRIM(status)) = ?", mapKey, platform, "ROUTED_PEER").
		Order("id desc").
		First(&row).Error
	if err != nil {
		if err == gorm.ErrRecordNotFound {
			return nil, nil
		}
		return nil, err
	}
	return &row, nil
}

func (r *ArbBinaryOrderImpl) UpdateFromHedgeAck(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg, platformOrderID, clientOrderID string) error {
	return r.updateOrderFill(ctx, id, tradeQty, fee, tradePrice, status, errMsg, platformOrderID, clientOrderID)
}

func (r *ArbBinaryOrderImpl) UpdateFill(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg string) error {
	return r.updateOrderFill(ctx, id, tradeQty, fee, tradePrice, status, errMsg, "", "")
}

func (r *ArbBinaryOrderImpl) updateOrderFill(ctx context.Context, id uint, tradeQty, fee, tradePrice float64, status, errMsg, platformOrderID, clientOrderID string) error {
	tq := decimal.NewFromFloat(tradeQty).Round(8)
	tp := decimal.NewFromFloat(tradePrice).Round(8)
	var ta decimal.Decimal
	if tradeQty > 0 && tradePrice > 0 {
		ta = decimal.NewFromFloat(tradePrice * tradeQty).Round(8)
	}
	up := map[string]interface{}{
		"trade_qty":    tq,
		"trade_price":  tp,
		"trade_amount": ta,
		"fee":          decimal.NewFromFloat(fee).Round(8),
		"status":       strings.TrimSpace(status),
	}
	if msg := strings.TrimSpace(errMsg); msg != "" || status == "FILLED" || status == "PARTIAL" || status == "NO_FILL" {
		if len(msg) > 1000 {
			msg = msg[:1000]
		}
		up["err_msg"] = msg
	}
	if po := strings.TrimSpace(platformOrderID); po != "" {
		up["platform_order_id"] = po
	}
	if co := strings.TrimSpace(clientOrderID); co != "" {
		up["client_order_id"] = co
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).Where("id = ?", id).Updates(up).Error
}

func (r *ArbBinaryOrderImpl) ListByArbOppNo(ctx context.Context, arbOppNo string) ([]*entity.ArbBinaryOrder, error) {
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return nil, nil
	}
	var list []*entity.ArbBinaryOrder
	err := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("arb_opp_no = ?", arbOppNo).
		Order("side_no asc, id asc").
		Find(&list).Error
	return list, err
}

// 终态：FAK/IOC 路径下成交完成或明确失败；其余（含空串）视为未终态。
var orderTerminalStatuses = []string{"FILLED", "PARTIAL", "NO_FILL", "ERROR"}

// 暂停范围为该场 map_key，重启后仍生效。按同一轮的两条实盘腿判定，
// 待确认先由非终态条件拦截；补齐成交后自动解除，不按时间猜测风险消失。
func (r *ArbBinaryOrderImpl) blockedOrders(ctx context.Context) *gorm.DB {
	oneSided := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Select("map_key").
		Where("is_sim = 0 AND strategy_type = 'BINARY_YES_NO' AND strategy_mode = ? AND arb_opp_no <> ''", entity.StrategyModeWSTaker).
		Group("map_key, arb_opp_no").
		Having("COUNT(*) = 2 AND COUNT(DISTINCT side_no) = 2 AND MIN(trade_qty) = 0 AND MAX(trade_qty) > 0 AND SUM(CASE WHEN status IN ? THEN 1 ELSE 0 END) = 2", orderTerminalStatuses)
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("(UPPER(TRIM(status)) NOT IN ? OR map_key IN (?))", orderTerminalStatuses, oneSided)
}

func (r *ArbBinaryOrderImpl) HasNonTerminalByMapKey(ctx context.Context, mapKey string) (bool, error) {
	mapKey = strings.TrimSpace(mapKey)
	if mapKey == "" {
		return false, nil
	}
	var n int64
	err := r.blockedOrders(ctx).
		Where("map_key = ?", mapKey).
		Limit(1).
		Count(&n).Error
	if err != nil {
		return false, err
	}
	return n > 0, nil
}

// HasNonTerminalByStrategyKey applies the risk lock to one strategy within a
// match. A one-sided terminal result remains protected for that same strategy.
func (r *ArbBinaryOrderImpl) HasNonTerminalByStrategyKey(ctx context.Context, mapKey, strategyType string) (bool, error) {
	mapKey = strings.TrimSpace(mapKey)
	strategyType = entity.NormalizeMakerArbStrategyType(strategyType)
	if mapKey == "" || strategyType == "" {
		return false, nil
	}
	var n int64
	err := r.blockedOrdersForStrategy(ctx, strategyType).
		Where("map_key = ?", mapKey).
		Limit(1).Count(&n).Error
	return n > 0, err
}

func (r *ArbBinaryOrderImpl) BackfillTradeAmount(ctx context.Context, limit int) (int64, error) {
	if limit <= 0 {
		limit = 200
	}
	res := r.db.WithContext(ctx).Exec(`
UPDATE orders
SET trade_price = price,
    trade_amount = ROUND(price * trade_qty, 8)
WHERE trade_qty > 0
  AND price > 0
  AND (trade_amount = 0 OR trade_price = 0)`)
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}

func (r *ArbBinaryOrderImpl) ListArbOppNosPendingNotify(ctx context.Context, limit int) ([]string, error) {
	q := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Select("DISTINCT arb_opp_no").
		Where("notify_sent = 0").
		Where("arb_opp_no <> ''").
		Where(`NOT EXISTS (
			SELECT 1 FROM orders o2
			WHERE o2.arb_opp_no = orders.arb_opp_no
			  AND UPPER(TRIM(o2.status)) NOT IN ?
		)`, orderTerminalStatuses).
		Order("arb_opp_no asc")
	if limit > 0 {
		q = q.Limit(limit)
	}
	var nos []string
	if err := q.Pluck("arb_opp_no", &nos).Error; err != nil {
		return nil, err
	}
	return nos, nil
}

func (r *ArbBinaryOrderImpl) MarkNotifySentByArbOppNo(ctx context.Context, arbOppNo string) error {
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return nil
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("arb_opp_no = ?", arbOppNo).
		Update("notify_sent", 1).Error
}

func (r *ArbBinaryOrderImpl) SumTradeQtyByPlatformOrder(ctx context.Context, strategyModeOrType, platform, platformOrderID string) (float64, error) {
	platformOrderID = strings.TrimSpace(platformOrderID)
	if r == nil || r.db == nil || platformOrderID == "" {
		return 0, nil
	}
	var sum float64
	q := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Select("COALESCE(SUM(trade_qty),0)").
		Where("platform = ? AND platform_order_id = ?", platform, platformOrderID)
	if strings.EqualFold(strings.TrimSpace(strategyModeOrType), entity.StrategyModeMakerArb) ||
		strings.EqualFold(strings.TrimSpace(strategyModeOrType), entity.LegacyStrategyTypeMakerArb) {
		q = q.Where("(strategy_mode = ? OR strategy_type = ?)", entity.StrategyModeMakerArb, entity.LegacyStrategyTypeMakerArb)
	} else {
		q = q.Where("(strategy_mode = ? OR strategy_type = ?)", strategyModeOrType, strategyModeOrType)
	}
	err := q.Scan(&sum).Error
	if err != nil {
		return 0, err
	}
	return sum, nil
}

func (r *ArbBinaryOrderImpl) ListByStrategyType(ctx context.Context, strategyType string) ([]*entity.ArbBinaryOrder, error) {
	if r == nil || r.db == nil || strings.TrimSpace(strategyType) == "" {
		return nil, nil
	}
	var list []*entity.ArbBinaryOrder
	err := r.db.WithContext(ctx).Where("strategy_type = ?", strategyType).Find(&list).Error
	return list, err
}

func (r *ArbBinaryOrderImpl) ListByStrategyMode(ctx context.Context, strategyMode string) ([]*entity.ArbBinaryOrder, error) {
	strategyMode = strings.TrimSpace(strategyMode)
	if r == nil || r.db == nil || strategyMode == "" {
		return nil, nil
	}
	var list []*entity.ArbBinaryOrder
	q := r.db.WithContext(ctx)
	if strings.EqualFold(strategyMode, entity.StrategyModeMakerArb) {
		q = q.Where("(strategy_mode = ? OR strategy_type = ?)", entity.StrategyModeMakerArb, entity.LegacyStrategyTypeMakerArb)
	} else {
		q = q.Where("strategy_mode = ?", strategyMode)
	}
	err := q.Find(&list).Error
	return list, err
}

func (r *ArbBinaryOrderImpl) ListNonTerminalMapKeys(ctx context.Context) ([]string, error) {
	var keys []string
	err := r.blockedOrders(ctx).
		Select("DISTINCT map_key").
		Where("map_key <> ''").
		Pluck("map_key", &keys).Error
	if err != nil {
		return nil, err
	}
	return keys, nil
}

// ListNonTerminalStrategyKeys returns match-plus-strategy keys for the
// in-memory risk reconciliation. The legacy ListNonTerminalMapKeys method is
// retained for callers that still need match-wide protection.
func (r *ArbBinaryOrderImpl) ListNonTerminalStrategyKeys(ctx context.Context) ([]string, error) {
	strategyTypes := []string{
		entity.StrategyTypeBinaryYesNo,
		entity.StrategyTypeOneX2YesTriple,
		entity.StrategyTypeOneX2NoTriple,
		entity.StrategyTypeOneX2VsHalfSpread2Leg,
		entity.StrategyTypeOneX2VsHalfSpread3Leg,
		entity.StrategyTypeOneX2NoVsHalfSpread3Leg,
		entity.StrategyTypeHandicapHalfYesNo,
		entity.StrategyTypeTotalHalfYesNo,
	}
	keys := make([]string, 0)
	seen := make(map[string]struct{})
	for _, strategyType := range strategyTypes {
		var maps []string
		if err := r.blockedOrdersForStrategy(ctx, strategyType).
			Select("DISTINCT map_key").Where("map_key <> ''").Pluck("map_key", &maps).Error; err != nil {
			return nil, err
		}
		for _, mapKey := range maps {
			mapKey = strings.TrimSpace(mapKey)
			if mapKey == "" {
				continue
			}
			key := mapKey + "\x1f" + strategyType
			if _, ok := seen[key]; !ok {
				seen[key] = struct{}{}
				keys = append(keys, key)
			}
		}
	}
	return keys, nil
}

func (r *ArbBinaryOrderImpl) blockedOrdersForStrategy(ctx context.Context, strategyType string) *gorm.DB {
	strategyType = entity.NormalizeMakerArbStrategyType(strategyType)
	oneSided := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Select("map_key").
		Where("is_sim = 0 AND strategy_mode = ? AND arb_opp_no <> ''", entity.StrategyModeWSTaker).
		Where("(strategy_type = ? OR (? = ? AND strategy_type = ?))", strategyType, strategyType, entity.StrategyTypeBinaryYesNo, entity.LegacyStrategyTypeMakerArb).
		Group("map_key, arb_opp_no").
		Having("COUNT(*) >= 2 AND MIN(trade_qty) = 0 AND MAX(trade_qty) > 0 AND SUM(CASE WHEN status IN ? THEN 1 ELSE 0 END) = COUNT(*)", orderTerminalStatuses)
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("is_sim = 0 AND strategy_mode = ?", entity.StrategyModeWSTaker).
		Where("(strategy_type = ? OR (? = ? AND strategy_type = ?))", strategyType, strategyType, entity.StrategyTypeBinaryYesNo, entity.LegacyStrategyTypeMakerArb).
		Where("(UPPER(TRIM(status)) NOT IN ? OR map_key IN (?))", orderTerminalStatuses, oneSided)
}
