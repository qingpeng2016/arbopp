# 122 打开盘口

122 上的比赛就是库里 FB 同步写进 `market_outcome` 的那场。对应关系在这一行的 `config`：

| 库字段 | 122 页面 |
| :--- | :--- |
| `config.league_id` | 联赛列表 `#/?type=5&leagueId=` |
| `config.match_id` + `market_name`（主队 vs 客队） | 这场比赛那一行 |
| `config.selection_type` | 1 主胜、3 和、2 客胜时点开对应赔率。其他玩法只停在这场比赛上，不猜格子 |
| `platform_market_outcome_id` | `market_id:selection`，FB 同步没有填 `yes_token_id` 时用它当 yes token |
| `--qty` | 要买的份额。这一步只记在结果里，不填进注单，不点确认 |

流程停在注单栏已经弹出这场赔率。没有填金额，也没有提交。

## 启动

```bash
cd s122_browser_executor
npm install
npx patchright install chrome
npm run start
```

窗口会马上弹出来，从 122.com 进到体育页。没登录就停在登录页，你在这个窗口登完，它会自己点「FB体育」的「进入游戏」，停在 FB 首页等指令。这个窗口不要关。登录态在 `profile/default`。

## 打开某一行

```bash
go run ./cmd/s122_open_market --run_conf=local --outcome_id=10245 --qty=8
```

或者用 yes token（FB 行一般是 `平台盘口ID`，形如 `405169745:1`）：

```bash
go run ./cmd/s122_open_market --run_conf=local --yes_token=405169745:1 --qty=8
```

先看执行器在不在：

```bash
go run ./cmd/s122_open_market --health
```
