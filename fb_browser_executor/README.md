# `fb_browser_executor` — FB Sports (`fb.vip`) 常驻浏览器下单脚本

基于 **TypeScript + Patchright (反检测 Chromium/CDP)**，单进程常驻浏览器，接收来自 `arbopp` 的 HTTP 下单触发请求。

---

## 1. 启动步骤（首次需在 Chrome 窗口人工登录一次）

```bash
cd fb_browser_executor
npm install
npm run start
```

按 `hours` 查库时会**自动**读上级目录 `conf/test.conf.yaml` 里的 `db`，不用额外 export。

- 启动后会弹出真实 Chrome 窗口并打开 `https://www.fb.vip/pc/index.html#/`。
- **首次手动登录一次即可**，登录态自动持久化在 `fb_browser_executor/profile/default`，下次启动免登。
- 默认监听 `http://127.0.0.1:18080`。

常用环境变量：

| 变量 | 默认值 | 说明 |
| :--- | :--- | :--- |
| `FB_HOST` | `127.0.0.1` | 监听地址 |
| `FB_PORT` | `18080` | 监听端口 |
| `FB_SECRET` | 空 | 若设置，调用方需带 `X-FB-Secret` 请求头 |
| `FB_PROXY` | 空 | 固定住宅/ISP 代理，如 `http://user:pass@ip:port` |
| `FB_HEADLESS` | `false` | 调试建议 `false`（可见窗口），服务器配合 Xvfb 亦建议 `false` |
| `FB_CHROME_CHANNEL` | macOS 默认 `chrome` | 使用系统已安装的 Google Chrome |
| （MySQL） | 自动 | 默认 `../conf/test.conf.yaml`；仅特殊部署时可设 `ARBOPP_MYSQL_DSN` 覆盖 |

`hours` 批量收藏（读 `market` 表 FB 行）：

```bash
curl -sS 'http://127.0.0.1:18080/v1/fb/upcoming-match-ids?hours=6'
curl -sS -X POST 'http://127.0.0.1:18080/v1/fb/favorite-matches' \
  -H 'Content-Type: application/json' -d '{"hours":6,"verify":true}'
```

---

## 1.1 从 Mac 查看东京机上的 Chrome（18.176.194.218）

服务器上 Chrome 跑在 **Xvfb `:99`**，通过 **noVNC** 导出（仅 `127.0.0.1`，需 SSH 隧道）。

**首次在服务器安装 noVNC（一次性）：**

```bash
scp -i ~/aws/arb-aws-key-jd.pem deploy/fb-browser-view/install-on-server.sh ubuntu@18.176.194.218:/tmp/
ssh -i ~/aws/arb-aws-key-jd.pem ubuntu@18.176.194.218 'sudo bash /tmp/install-on-server.sh'
```

**Mac 一键打开浏览器画面：**

```bash
chmod +x scripts/fb-view-jp.sh
./scripts/fb-view-jp.sh
```

会转发 `localhost:16080` → 远端 noVNC、`18080` → 执行器 API。VNC 密码见服务器 `~/.fb-browser-vnc.password`（仅首次生成脚本时创建）。

---

## 2. 快速标定 `fb.vip` 真实接口与选择器（首次必看）

1. 在弹出的 Chrome 窗口里，手动随便点进一场足球赛事，点一下主胜/平/客胜赔率。
2. 在另一个终端看自动抓到的真实接口：

```bash
curl -s http://127.0.0.1:18080/v1/fb/sniff | jq .
```

3. 如果发现 `fb.vip` 赛事详情页 Hash 路由或按钮 class 与 `config/selectors.json` 有差异，改完 `config/selectors.json` 后**无需重启 Chrome**，直接热加载：

```bash
curl -X POST http://127.0.0.1:18080/v1/fb/reload-selectors
```

---

## 3. 用 `arbopp` Go 命令直接触发测试

先确认健康状态：

```bash
go run ./cmd/fb_browser_bet --health
```

按 `market_outcome.id` 试跑 **Dry-Run（填完金额自动停住+截屏，不点确认提交）**：

```bash
go run ./cmd/fb_browser_bet --run_conf=local --outcome_id=10245 --stake=10 --dry_run=true
```

确认定位、CDP 实时赔率校验和截图 100% 准确后，才可小额实盘：

```bash
go run ./cmd/fb_browser_bet --run_conf=local --outcome_id=10245 --stake=10 --dry_run=false
```
