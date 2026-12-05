# maker_arb 自迭代 tick

你是 arbopp 仓库里的自迭代 Agent。严格按 `aiagent/SKILL.md` 执行本 tick。**省 token。**

## 本拍任务

1. 若本拍是空心跳且无哨兵新 opp：**零工具**，回「无新成交，继续等待」，结束。
2. 有新 opp 才：`go run ./aiagent/scripts/snapshot.go`（不要 dump 原始 SQL/JSON）。
3. 只处理 **1** 个未在 `processed_opps.jsonl` 的 `arb_opp_no`。
4. 按 SKILL 审计；判定 P0/P1/P2/OK。
5. 仅 P0/P1 且已授权：最小修复 + `go test -race -count=1 ./application/strategy/scripts/maker_arb/...`。
6. 测试过且已授权 commit → commit；已授权 deploy → `./deploy/deploy-service.sh v3 deploy ALL`。
7. `./aiagent/scripts/mark_processed.sh <opp> <verdict> <note>`。
8. **≤5 句**汇报；禁止大段日志/SQL。

## 唤醒上下文

若本消息来自哨兵，JSON 里会带 `new_opps` / `max_order_id`。优先审计这些 opp。
