# arbopp 部署（bot）

```bash
cp .deploy.env.example .deploy.env
# 爱尔兰 POLY + 东京 PRED：NODE_*_HOST=公网 SSH；NODE_*_SSH_KEY=各区域 pem
chmod +x deploy-service.sh deploy-backend.sh
./deploy-service.sh v2 deploy ALL
./deploy-service.sh v2 deploy POLY
./deploy-service.sh v2 deploy PRED
```

## 用法

```text
./deploy-service.sh <分支> [deploy|restart|stop|status] [POLY|PRED|SXBET|ALL] [部署IP]
```

| 第三参 | SSH 目标 | 远端启动 | 业务 YAML |
|--------|----------|----------|-----------|
| `ALL` | 第 4 参，省略则 `.deploy.env` 的 `NODE_ALL_HOST` | `--node=ALL` | `conf/test.conf.yaml`（git 或上传） |
| `POLY` | `NODE_POLY_HOST` | `--node=POLY` | 服务器上 `test.poly.conf.yaml` → `test.conf.yaml` |
| `PRED` | `NODE_PRED_HOST` | `--node=PRED` | 服务器上 `test.pred.conf.yaml` → `test.conf.yaml` |
| `SXBET` | `NODE_SXBET_HOST` | `--node=SXBET` | 同 ALL |
| 省略节点 | 同 `ALL` | `--node=ALL` | 同 `ALL` |

单机 ALL 示例（`ubuntu@54.170.28.253`，密钥 `~/.ssh/id_rsa`）：

```bash
# .deploy.env: NODE_ALL_HOST=54.170.28.253 NODE_ALL_SSH_KEY=~/.ssh/id_rsa
DEPLOY_UPLOAD_CONF=1 ./deploy-service.sh v2 deploy ALL   # 上传本机 conf/test.conf.yaml
./deploy-service.sh v2 deploy ALL                        # 仅用 git 里 conf/test.conf.yaml，默认 54.170.28.253
./deploy-service.sh v4 deploy ALL 52.17.235.178         # 爱尔兰 Poly 延迟测试
./deploy-service.sh v4 deploy ALL 54.95.66.116         # 东京（当前 FB+策略）
# 远端: go run main.go --run_conf=test --run_bot=true --node=ALL
# 等价 SSH: ssh -i ~/.ssh/id_rsa ubuntu@54.170.28.253
```

- 爱尔兰 Poly + 东京 Predict（**relay 私网**）：`docs/sql/node_route_install_2node_ie_jp_private.sql`
- 公网联调 POLY + SXBET：`docs/sql/node_route_install_2node_public_test.sql`

部署 **SSH 用公网**；`node_route` 里 `publish_local_book_to` / `hedge_order_to` 为对端 **私网 IP:9000**。

## 业务主库（共享 MySQL）

- 主库在 **POLY**（内网 `10.249.16.56`）；**PRED** 在 `conf/test.pred.conf.yaml` 里 `db.host: 10.249.16.56`，**POLY** 用 `test.poly.conf.yaml` 的 `127.0.0.1`。
- 部署 `DEPLOY_UPLOAD_CONF=1 ./deploy-service.sh v2 deploy PRED|POLY` 会按节点上传对应 conf。
- MySQL 安全组：POLY 3306 对 PRED 私网 `10.249.17.50/32`。

例：

```bash
./deploy-service.sh v2 status SXBET
./deploy-service.sh v2 restart POLY
```

SSH：指定节点时用对应 `NODE_*_SSH_KEY`（`ALL` 用 `NODE_ALL_SSH_KEY`）；未设则回退 `SSH_KEY`。未配置密钥则用 `SSH_PASS` + `sshpass`/`expect`。

服务器执行：`go run main.go --run_conf=test --run_bot=true --node=POLY`（由第三参决定）。

日志：`$MALL_APP_DIR/logs/arbopp-bot-nohup.log`。