package mysql

import (
	"context"
	"strings"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/repository"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type ArbBinaryOpportunityImpl struct {
	db *gorm.DB
}

func NewArbBinaryOpportunityImpl(db *gorm.DB) repository.ArbBinaryOpportunityRepo {
	return &ArbBinaryOpportunityImpl{db: db}
}

func (r *ArbBinaryOpportunityImpl) List(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy, groupBy string) (total int64, list []entity.ArbBinaryOpportunity, err error) {
	if tx == nil {
		tx = r.db
	}
	db := tx.WithContext(ctx).Model(entity.ArbBinaryOpportunity{})
	for condition, value := range where {
		db = db.Where(condition, value)
	}
	if orderBy != "" {
		db = db.Order(orderBy)
	}
	if groupBy != "" {
		db = db.Group(groupBy)
	}
	err = db.Count(&total).Find(&list).Error
	return total, list, err
}

func (r *ArbBinaryOpportunityImpl) BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ArbBinaryOpportunity) error {
	if tx == nil {
		tx = r.db
	}
	if len(list) == 0 {
		return nil
	}
	for _, row := range list {
		if blockedOpportunity(row) {
			// A risk block must retain both the source opportunity and audit snapshot.
			return tx.WithContext(ctx).Transaction(func(t *gorm.DB) error {
				if err := t.CreateInBatches(list, 100).Error; err != nil {
					return err
				}
				return persistBlockedOpportunities(t, list)
			})
		}
	}
	return tx.WithContext(ctx).CreateInBatches(list, 100).Error
}

func (r *ArbBinaryOpportunityImpl) Save(ctx context.Context, tx *gorm.DB, row *entity.ArbBinaryOpportunity) error {
	if row == nil {
		return nil
	}
	if tx == nil {
		tx = r.db
	}
	if row.ID == 0 {
		return r.BatchCreate(ctx, tx, []*entity.ArbBinaryOpportunity{row})
	}
	if blockedOpportunity(row) {
		return tx.WithContext(ctx).Transaction(func(t *gorm.DB) error {
			if err := t.Save(row).Error; err != nil {
				return err
			}
			return persistBlockedOpportunities(t, []*entity.ArbBinaryOpportunity{row})
		})
	}
	return tx.WithContext(ctx).Save(row).Error
}

func (r *ArbBinaryOpportunityImpl) FindIDByFireArbID(ctx context.Context, mapKey, arbID string) (uint, error) {
	mapKey = strings.TrimSpace(mapKey)
	arbID = strings.TrimSpace(arbID)
	if mapKey == "" || arbID == "" {
		return 0, nil
	}
	like := `%"arb_id":"` + arbID + `"%`
	var id uint
	err := r.db.WithContext(ctx).Model(&entity.ArbBinaryOpportunity{}).
		Select("id").
		Where("map_key = ?", mapKey).
		Where("ext_data LIKE ?", like).
		Order("id ASC").
		Limit(1).
		Pluck("id", &id).Error
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (r *ArbBinaryOpportunityImpl) FindIDByArbOppNo(ctx context.Context, arbOppNo string) (uint, error) {
	arbOppNo = strings.TrimSpace(arbOppNo)
	if arbOppNo == "" {
		return 0, nil
	}
	var id uint
	err := r.db.WithContext(ctx).Model(&entity.ArbBinaryOpportunity{}).
		Select("id").
		Where("arb_opp_no = ?", arbOppNo).
		Order("id ASC").
		Limit(1).
		Pluck("id", &id).Error
	if err != nil {
		return 0, err
	}
	return id, nil
}

func (r *ArbBinaryOpportunityImpl) UpdateArbProfitAmount(ctx context.Context, id uint, amount float64) error {
	if id == 0 {
		return nil
	}
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOpportunity{}).
		Where("id = ?", id).
		Update("arb_profit_amount", decimal.NewFromFloat(amount).Round(8)).Error
}

// UpdateRepairAudit 使用 JSON_ARRAY_APPEND 原子追加每次补救审计，避免覆盖其它开仓信息。
func (r *ArbBinaryOpportunityImpl) UpdateRepairAudit(ctx context.Context, mapKey, arbOppNo, auditJSON string) error {
	return r.db.WithContext(ctx).Model(&entity.ArbBinaryOpportunity{}).
		Where("map_key = ? AND arb_opp_no = ?", mapKey, arbOppNo).
		Update("ext_data", gorm.Expr("JSON_ARRAY_APPEND(JSON_INSERT(COALESCE(ext_data, '{}'), '$.fb_poly_repair_attempts', JSON_ARRAY()), '$.fb_poly_repair_attempts', JSON_EXTRACT(?, '$'))", auditJSON)).Error
}
