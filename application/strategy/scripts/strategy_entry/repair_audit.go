package strategyentry

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/persistent/entity"
	"go.uber.org/zap"
)

// repairAudit 保留补救状态及阶段耗时。生产日志实时记录，最终状态追加至原机会 ext_data。
// 数据库写入安排在补救结束后，避免争抢 25 秒补救时间窗口。
type repairAudit struct {
	entry         *Entry
	mapKey, arbNo string
	fbID, polyID  uint
	start         time.Time
	steps         []map[string]any
}

func (e *Entry) newRepairAudit(fb, poly *entity.ArbBinaryOrder) *repairAudit {
	return &repairAudit{
		entry: e, mapKey: fb.MapKey, arbNo: fb.ArbOppNo,
		fbID: fb.ID, polyID: poly.ID, start: time.Now(),
	}
}

func (a *repairAudit) step(stage string, data map[string]any) {
	record := map[string]any{
		"stage": stage, "at_ms": time.Now().UnixMilli(), "elapsed_ms": time.Since(a.start).Milliseconds(),
	}
	if data != nil {
		record["data"] = data
	}
	a.steps = append(a.steps, record)
	if log := logger.GetLogger(); log != nil {
		log.Info("strategy_entry-fb-poly-repair",
			zap.String("map_key", a.mapKey), zap.String("arb_opp_no", a.arbNo),
			zap.Uint("fb_order_id", a.fbID), zap.Uint("poly_order_id", a.polyID), zap.Any("state", record))
	}
}

func (a *repairAudit) finish() {
	if a.entry.oppRepo == nil || len(a.steps) == 0 {
		return
	}
	data, err := json.Marshal(map[string]any{
		"fb_order_id": a.fbID, "poly_order_id": a.polyID, "steps": a.steps,
		"last_stage": a.steps[len(a.steps)-1]["stage"],
	})
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = a.entry.oppRepo.UpdateRepairAudit(ctx, a.mapKey, a.arbNo, string(data))
	}
	if err != nil {
		if log := logger.GetLogger(); log != nil {
			log.Error("strategy_entry-fb-poly-repair-audit-save-failed", zap.String("arb_opp_no", a.arbNo), zap.Error(err))
		}
	}
}
