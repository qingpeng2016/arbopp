# scheduler-UnknownTask 故障报告

## 现象

2026-12-20 13:16:36 至 13:16:46，`less_one` 节点持续上报：

- `taskName=fb_poly_leg_repair`
- `taskName=manual_event_replay`

两项任务在 `bot_schedule_config` 中已启用，但调度器将它们识别为未知任务。

2026-12-20 16:12:46（告警 UTC 时间），东京 ALL 节点再次上报 `fb_poly_leg_repair`。实际检查确认服务器为 `v3@4d1b9e0`，该版本缺少两个任务的注册，同一节点的服务日志随后继续出现补腿任务的未知任务告警。

## 根因

当前源码的 `application/strategy/scheduler.go` 已注册：

- `legrepair.TaskName`，值为 `fb_poly_leg_repair`
- `manualevent.TaskName`，值为 `manual_event_replay`

因此线上继续出现 `scheduler-UnknownTask`，说明运行中的服务二进制没有包含这两个任务的最新调度注册代码，或者线上服务没有加载包含这段代码的最新构建产物。数据库任务配置本身不是唯一问题，单独重复插入配置不能修复运行中的旧二进制。

东京节点应部署包含这两个注册的版本。再次部署 `v3@4d1b9e0` 会复现；核对目标版本时同时检查节点配置及运行库。当前 `v4` 有这两个调度分支和依赖注入，仍需核对实际部署后的进程及调度日志。

## 修复

1. 保留调度器中的两个任务注册分支。
2. 检查依赖注入，确保 `legrepair.Sync` 和 `manualevent.Runner` 已提供给 `NewScheduler`。
3. 构建包含最新调度器代码的服务二进制。
4. 重启服务后检查日志中的 `scheduler-JobCreated`，确认两个任务已经创建。
5. 核对两项 `bot_schedule_config` 的节点范围和启用状态。

## 验证标准

- 日志不再出现 `scheduler-UnknownTask`。
- 日志出现 `scheduler-JobCreated`，任务名分别为 `less_one-fb_poly_leg_repair` 和 `less_one-manual_event_replay`。
- 两个任务按配置周期执行，不影响策略入口和订单流程。

