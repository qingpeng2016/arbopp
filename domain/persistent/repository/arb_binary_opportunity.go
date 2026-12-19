package repository

import (
	"context"

	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"gorm.io/gorm"
)

type ArbBinaryOpportunityRepo interface {
	List(ctx context.Context, tx *gorm.DB, where map[string]interface{}, orderBy, groupBy string) (total int64, list []entity.ArbBinaryOpportunity, err error)
	BatchCreate(ctx context.Context, tx *gorm.DB, list []*entity.ArbBinaryOpportunity) error
	// Save 按主键覆盖机会快照（Fire 预留行 → 异步 SaveGrabHit 回填）。
	Save(ctx context.Context, tx *gorm.DB, row *entity.ArbBinaryOpportunity) error
	// FindIDByFireArbID 按 ext_data.arb_id + map_key 查发起方机会（RELAY 复用，避免对端再插一行）。
	FindIDByFireArbID(ctx context.Context, mapKey, arbID string) (uint, error)
	// FindIDByArbOppNo 按 arb_opp_no 查机会行（异步占位回填前 RELAY 落单写 arb_opp_no）。
	FindIDByArbOppNo(ctx context.Context, arbOppNo string) (uint, error)
	// UpdateRepairAudit 原子追加补救审计记录到原机会 ext_data，保留开仓信息。
	UpdateRepairAudit(ctx context.Context, mapKey, arbOppNo, auditJSON string) error
	// UpdateArbProfitAmount 写入实盘成交回补利润。
	UpdateArbProfitAmount(ctx context.Context, id uint, amount float64) error
}
