package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	makerarb "github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/maker_arb"
	"github.com/gph-tech/fgmm-strategy-bitfinex/application/strategy/scripts/wsbookqueue"
	"github.com/gph-tech/fgmm-strategy-bitfinex/boot"
	"github.com/gph-tech/fgmm-strategy-bitfinex/common/constants"
	log2 "github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/logger"
	redisclient "github.com/gph-tech/fgmm-strategy-bitfinex/common/dederi/redis"
	"github.com/gph-tech/fgmm-strategy-bitfinex/conf"
	apphttp "github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/http"
	"github.com/gph-tech/fgmm-strategy-bitfinex/infrastructure/mysql"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

func main() {
	// conf 包已全局注册 --run_conf 与 --node（默认 ALL），直接解析即可。
	flag.Parse()

	time.Local = constants.UtcLocation
	log2.NewLogger("maker_arb", "./log", zapcore.InfoLevel)

	// 兼容 --run_conf=test|prod|dev|local（项目原约定）以及直接传入 yaml 文件路径两种方式。
	if rc := conf.Get_RUN_CONF(); rc != "" {
		if st, err := os.Stat(rc); err == nil && !st.IsDir() {
			cfg, err := conf.LoadSettingByFilePath(rc)
			if err != nil {
				fmt.Fprintf(os.Stderr, "maker_arb load config file %s failed: %v\n", rc, err)
				os.Exit(1)
			}
			conf.SetGlobalConf(cfg)
		} else {
			_ = conf.NewCfg()
		}
	} else {
		_ = conf.NewCfg()
	}
	db := boot.NewDBClient()

	platformRepo := mysql.NewPlatformImpl(db)
	accountRepo := mysql.NewAccountImpl(db)
	marketRepo := mysql.NewMarketImpl(db)
	outcomeRepo := mysql.NewMarketOutcomeImpl(db)
	orderRepo := mysql.NewArbBinaryOrderImpl(db)
	profitRepo := mysql.NewMakerArbProfitImpl(db)
	markerRepo := mysql.NewConfigStrategyMarkerImpl(db)

	catalog, err := boot.NewPlatformCatalog(platformRepo)
	if err != nil {
		fmt.Fprintf(os.Stderr, "maker_arb load platform catalog failed: %v\n", err)
		os.Exit(1)
	}
	httpClient := apphttp.NewHttpClient()
	polyRepo := boot.NewPolymarketRepoFromPlatform(catalog, httpClient)
	sxRepo := boot.NewSxbetRepoFromPlatform(catalog, accountRepo)

	var wsQueue makerarb.WSBookQueuePusher
	if conf.GlobalConf != nil && conf.GlobalConf.RedisConf != nil && conf.GlobalConf.RedisConf.Host != "" {
		rdb := redisclient.NewRedisClient(conf.GlobalConf.RedisConf)
		wsQueue = wsbookqueue.New(rdb)
	}

	runner := makerarb.NewRunner(makerarb.RunnerDeps{
		MarkerRepo:   markerRepo,
		MarketRepo:   marketRepo,
		OutcomeRepo:  outcomeRepo,
		PlatformRepo: platformRepo,
		AccountRepo:  accountRepo,
		OrderRepo:    orderRepo,
		ProfitRepo:   profitRepo,
		WSBookQueue:  wsQueue,
		SXRepo:       sxRepo,
		PolyRepo:     polyRepo,
	})

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	log2.InfoZ(ctx, "cmd-maker_arb-booted",
		zap.String("run_conf", conf.Get_RUN_CONF()),
		zap.String("node", conf.GetRunNode()))

	if err := runner.Run(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintf(os.Stderr, "maker_arb exited with error: %v\n", err)
		os.Exit(1)
	}
}
