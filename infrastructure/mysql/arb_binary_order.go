package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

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

func (r *ArbBinaryOrderImpl) ListRepairSources(ctx context.Context) ([]*entity.ArbBinaryOrder, error) {
	var rows []*entity.ArbBinaryOrder
	// Read complete groups only. A previous reservation, including a pending
	// ack, owns the entire group. A definitive tick rejection gets one retry.
	groups := r.db.WithContext(ctx).Table("orders o").Select("o.arb_opp_no").
		Where("o.strategy_mode=? AND o.is_sim=0 AND o.order_trigger=? AND o.time_list LIKE ? AND o.repair_blocked=0", entity.StrategyModeWSTaker, entity.OrderTriggerLocal, `%"repair_version":2%`).
		Where("o.arb_opp_no <> ''").
		Group("o.arb_opp_no").Having("MAX(o.trade_qty) > MIN(o.trade_qty) AND COUNT(*) IN (2,3) AND SUM(o.status NOT IN ?) = 0", orderTerminalStatuses)
	err := r.db.WithContext(ctx).Where("arb_opp_no IN (?)", groups).Order("id ASC").Find(&rows).Error
	return rows, err
}

func (r *ArbBinaryOrderImpl) MarkRepairBlockedByArbOppNo(ctx context.Context, arbOppNo, reason string) error {
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return nil
	}
	updates := map[string]interface{}{"repair_blocked": 1}
	if reason = strings.TrimSpace(reason); reason != "" {
		if len(reason) > 1000 {
			reason = reason[:1000]
		}
		updates["err_msg"] = gorm.Expr("CASE WHEN err_msg = '' THEN ? ELSE err_msg END", "repair blocked: "+reason)
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).Where("arb_opp_no = ?", arbOppNo).Updates(updates).Error
}

func (r *ArbBinaryOrderImpl) ListRepairs(ctx context.Context, source string) ([]*entity.ArbBinaryOrder, error) {
	var rows []*entity.ArbBinaryOrder
	err := r.db.WithContext(ctx).Where("strategy_type=? AND is_sim=0 AND JSON_UNQUOTE(JSON_EXTRACT(IF(JSON_VALID(time_list),time_list,'{}'),'$.source_arb_opp_no')) = ?", entity.StrategyTypeLegRepair, source).Find(&rows).Error
	return rows, err
}

func sameRepairSource(legs []*entity.ArbBinaryOrder, locked []entity.ArbBinaryOrder, repairs []*entity.ArbBinaryOrder) bool {
	if len(legs) < 2 || len(locked) != len(legs) || len(repairs) == 0 || len(repairs) >= len(legs) || legs[0] == nil || entity.StrategyLegCount(legs[0].StrategyType) != len(legs) {
		return false
	}
	bySide := map[uint8]*entity.ArbBinaryOrder{}
	for _, o := range legs {
		if !o.RepairSource() || o.ArbOppNo != legs[0].ArbOppNo || o.MapKey != legs[0].MapKey || o.StrategyType != legs[0].StrategyType || bySide[o.SideNo] != nil || o.SideNo == 0 || int(o.SideNo) > len(legs) {
			return false
		}
		bySide[o.SideNo] = o
	}
	for i := range locked {
		now := &locked[i]
		prev := bySide[now.SideNo]
		if prev == nil || !now.RepairSource() || now.ID != prev.ID || now.ArbOppNo != prev.ArbOppNo || now.MapKey != prev.MapKey || now.StrategyType != prev.StrategyType || now.Status != prev.Status ||
			now.Platform != prev.Platform || now.PlatformOrderID != prev.PlatformOrderID || now.TokenID != prev.TokenID || now.PlatformMarketOutcomeID != prev.PlatformMarketOutcomeID || now.Side != prev.Side ||
			!now.Qty.Equal(prev.Qty) || !now.Price.Equal(prev.Price) || !now.TradePrice.Equal(prev.TradePrice) || !now.TradeQty.Equal(prev.TradeQty) || !now.TradeAmount.Equal(prev.TradeAmount) || !now.Fee.Equal(prev.Fee) {
			return false
		}
		switch now.Status {
		case "NO_FILL", "FILLED", "PARTIAL", "ERROR":
		default:
			return false
		}
		if now.Platform == "FB" && (now.Status != "FILLED" || !now.TradeQty.IsPositive()) {
			return false
		}
	}
	for _, rep := range repairs {
		if rep == nil {
			return false
		}
		o := bySide[rep.SideNo]
		if o == nil || rep.IsSim != 0 || rep.StrategyType != entity.StrategyTypeLegRepair || rep.Status != "PENDING" || rep.Action != "BUY" ||
			rep.ArbOppNo != o.ArbOppNo || entity.RepairSourceOrderID(rep.TimeList) != o.ID || rep.MapKey != o.MapKey || rep.Platform != o.Platform || rep.Platform == "FB" || rep.Side != o.Side || rep.TokenID != o.TokenID || rep.PlatformMarketOutcomeID != o.PlatformMarketOutcomeID ||
			!rep.Price.IsPositive() || rep.Price.GreaterThanOrEqual(decimal.NewFromInt(1)) || !rep.Qty.IsPositive() {
			return false
		}
		delete(bySide, rep.SideNo)
	}
	return true
}

func (r *ArbBinaryOrderImpl) ClaimRepairs(ctx context.Context, legs, repairs []*entity.ArbBinaryOrder) (bool, error) {
	if len(legs) == 0 || legs[0] == nil {
		return false, nil
	}
	ids := make([]uint, len(legs))
	for i, o := range legs {
		if o == nil || o.ID == 0 {
			return false, nil
		}
		ids[i] = o.ID
	}
	claimed := false
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		lock := clause.Locking{Strength: "UPDATE"}
		var snapshot []entity.ArbBinaryOrder
		// Lock in primary-key order. Secondary-index range locks here can
		// deadlock with the insertion of a concurrent repair reservation.
		if err := tx.Clauses(lock).Where("id IN ?", ids).Order("id").Find(&snapshot).Error; err != nil {
			return err
		}
		if !sameRepairSource(legs, snapshot, repairs) {
			return nil
		}
		var count int64
		if err := tx.Model(&entity.ArbBinaryOrder{}).Where("arb_opp_no=? AND strategy_type<>?", legs[0].ArbOppNo, entity.StrategyTypeLegRepair).Count(&count).Error; err != nil {
			return err
		}
		if count != int64(len(legs)) {
			return nil
		}
		for _, leg := range legs {
			id := entity.RepairOrderNo(leg.ID)
			var prior []entity.ArbBinaryOrder
			if err := tx.Where("strategy_type=? AND is_sim=0 AND ((JSON_VALID(time_list) AND JSON_UNQUOTE(JSON_EXTRACT(time_list,'$.source_order_id'))=?) OR arb_opp_no=? OR arb_opp_no LIKE ?)", entity.StrategyTypeLegRepair, fmt.Sprint(leg.ID), id, id+"-retry-%").Find(&prior).Error; err != nil {
				return err
			}
			if len(prior) == 0 {
				continue
			}
			if len(repairs) != 1 || len(prior) != 1 || repairs[0].ArbOppNo != legs[0].ArbOppNo || !prior[0].RetryableTickRejection(id) {
				return nil
			}
			retry := id + "-retry-1"
			repairs[0].ClientOrderID = retry
			repairs[0].TimeList = entity.WithRepairAttempt(repairs[0].TimeList, retry)
		}
		if err := tx.Create(&repairs).Error; err != nil {
			return err
		}
		claimed = true
		return nil
	}, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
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
		Where("is_sim = 0 AND strategy_type <> ?", entity.StrategyTypeLegRepair).
		// 有平台单号，或 ERROR 的 err_msg 里藏了 orderID（Poly FAK 400）
		Where("(platform_order_id <> '' OR (platform_order_id = '' AND err_msg LIKE ?))", "%orderID%").
		Order("CASE WHEN status = 'PENDING' THEN 0 ELSE 1 END, id desc")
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
		Where("arb_opp_no = ? AND strategy_type <> ?", arbOppNo, entity.StrategyTypeLegRepair).
		Order("side_no asc, id asc").
		Find(&list).Error
	return list, err
}

// ListAllByArbOppNo 按机会号读取原始腿和 LEG_REPAIR 补腿，供最终套利结果计算使用。
func (r *ArbBinaryOrderImpl) ListAllByArbOppNo(ctx context.Context, arbOppNo string) ([]*entity.ArbBinaryOrder, error) {
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return nil, nil
	}
	var list []*entity.ArbBinaryOrder
	err := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("arb_opp_no = ?", arbOppNo).
		Order("side_no asc, strategy_type asc, id asc").
		Find(&list).Error
	return list, err
}

// 终态：FAK/IOC 路径下成交完成或明确失败；其余（含空串）视为未终态。
var orderTerminalStatuses = []string{"FILLED", "PARTIAL", "NO_FILL", "ERROR"}

// riskKeys includes open maker orders in the original strategy's lock and
// credits only the matching source leg. A completed repair must not leave a
// permanent lock on the original NO_FILL row.
const riskSQL = `
SELECT DISTINCT map_key, strategy_type FROM (
 SELECT o.map_key, o.strategy_type, o.arb_opp_no,
   MAX(IF(o.status NOT IN ('FILLED','PARTIAL','NO_FILL','ERROR')
       OR EXISTS (
         SELECT 1 FROM orders r
         WHERE r.strategy_type='LEG_REPAIR' AND r.is_sim=0 AND r.side_no=o.side_no
           AND ((JSON_VALID(r.time_list) AND JSON_UNQUOTE(JSON_EXTRACT(r.time_list,'$.source_order_id'))=CAST(o.id AS CHAR))
             OR r.arb_opp_no=CONCAT('leg-repair-',o.id)
             OR r.arb_opp_no LIKE CONCAT('leg-repair-',o.id,'-retry-%'))
           AND r.status NOT IN ('FILLED','PARTIAL','NO_FILL','ERROR')
       ),1,0)) AS pending,
   MIN(o.trade_qty + COALESCE((
         SELECT SUM(r.trade_qty) FROM orders r
         WHERE r.strategy_type='LEG_REPAIR' AND r.is_sim=0 AND r.side_no=o.side_no
           AND ((JSON_VALID(r.time_list) AND JSON_UNQUOTE(JSON_EXTRACT(r.time_list,'$.source_order_id'))=CAST(o.id AS CHAR))
             OR r.arb_opp_no=CONCAT('leg-repair-',o.id)
             OR r.arb_opp_no LIKE CONCAT('leg-repair-',o.id,'-retry-%'))
       ),0)) AS low_qty,
   LEAST(MAX(o.trade_qty),MAX(o.qty)) AS target,
   MAX(o.trade_qty) AS high_qty
 FROM orders o
 WHERE o.is_sim=0 AND o.strategy_mode='WS_TAKER' AND o.strategy_type <> 'LEG_REPAIR' AND o.map_key <> ''
   AND (?='' OR o.map_key=?) AND (?='' OR o.strategy_type=?)
 GROUP BY o.map_key,o.strategy_type,o.arb_opp_no
) grouped
WHERE pending=1 OR (arb_opp_no<>'' AND high_qty>0 AND (low_qty=0 OR
 low_qty+0.000001 < target*(1-COALESCE((SELECT config_value FROM config_strategy_threshold
 WHERE config_key='fill_share_mismatch_pct' AND status=1 LIMIT 1),0.01))))`

type riskKey struct{ MapKey, StrategyType string }

func (r *ArbBinaryOrderImpl) riskKeys(ctx context.Context, m, k string) ([]riskKey, error) {
	var keys []riskKey
	err := r.db.WithContext(ctx).Raw(riskSQL, m, m, k, k).Scan(&keys).Error
	return keys, err
}

func (r *ArbBinaryOrderImpl) HasNonTerminalByMapKey(ctx context.Context, m string) (bool, error) {
	if strings.TrimSpace(m) == "" {
		return false, nil
	}
	keys, err := r.riskKeys(ctx, strings.TrimSpace(m), "")
	return len(keys) > 0, err
}
func (r *ArbBinaryOrderImpl) HasNonTerminalByStrategyKey(ctx context.Context, m, k string) (bool, error) {
	if strings.TrimSpace(m) == "" || strings.TrimSpace(k) == "" {
		return false, nil
	}
	keys, err := r.riskKeys(ctx, strings.TrimSpace(m), entity.NormalizeMakerArbStrategyType(k))
	return len(keys) > 0, err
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
		Where("arb_opp_no = ? AND strategy_type <> ?", arbOppNo, entity.StrategyTypeLegRepair).
		Update("notify_sent", 1).Error
}

func (r *ArbBinaryOrderImpl) MarkNotifySentByID(ctx context.Context, id uint) error {
	if id == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("id = ?", id).
		Update("notify_sent", 1).Error
}

// ListArbOppNosPendingSuccessNotify 返回存在成交、且整组尚未发送成功结果的机会号。
func (r *ArbBinaryOrderImpl) ListArbOppNosPendingSuccessNotify(ctx context.Context, limit int) ([]string, error) {
	q := r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Select("DISTINCT arb_opp_no").
		Where("arb_opp_no <> '' AND trade_qty > 0").
		Where(`NOT EXISTS (
			SELECT 1 FROM orders sent
			WHERE sent.arb_opp_no = orders.arb_opp_no
			  AND sent.success_notify_sent = 1
		)`).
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

// MarkSuccessNotifySentByArbOppNo 标记机会号已有双平台成交结果，后续补腿不会重复通知。
func (r *ArbBinaryOrderImpl) MarkSuccessNotifySentByArbOppNo(ctx context.Context, arbOppNo string) error {
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return nil
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("arb_opp_no = ?", arbOppNo).
		Update("success_notify_sent", 1).Error
}

func (r *ArbBinaryOrderImpl) UpdateAppendArbOppNo(ctx context.Context, sourceArbOppNo, appendArbOppNo string) error {
	sourceArbOppNo = strings.TrimSpace(sourceArbOppNo)
	appendArbOppNo = strings.TrimSpace(appendArbOppNo)
	if r == nil || r.db == nil || sourceArbOppNo == "" || appendArbOppNo == "" {
		return nil
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOrder{}).
		Where("arb_opp_no = ?", sourceArbOppNo).
		Update("append_arb_opp_no", appendArbOppNo).Error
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
	rows, err := r.riskKeys(ctx, "", "")
	seen := map[string]bool{}
	var keys []string
	for _, row := range rows {
		if !seen[row.MapKey] {
			keys = append(keys, row.MapKey)
			seen[row.MapKey] = true
		}
	}
	return keys, err
}

func (r *ArbBinaryOrderImpl) ListNonTerminalStrategyKeys(ctx context.Context) ([]string, error) {
	rows, err := r.riskKeys(ctx, "", "")
	var keys []string
	for _, row := range rows {
		keys = append(keys, row.MapKey+"\x1f"+entity.NormalizeMakerArbStrategyType(row.StrategyType))
	}
	return keys, err
}
