package service

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/config"
)

var scheduled *Pipeline

/*
init
@Description 注册模块初始化器和两个独立的分钟级定时入口。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Modify description 注册短周期任务对账与执行器健康告警。
*/
func init() {
	common.RegisterDBInitializer(InitializeDeals)
	common.RegisterCronJob(time.Minute, recheckDeals)
	common.RegisterCronJob(time.Minute, publishDeals)
	common.RegisterCronJob(3*time.Second, syncDeals)
	common.RegisterCronJob(time.Minute, monitorTasks)
}

/*
InitializeDeals
@Description 用公共 SQLite 恢复来源和开关，在关闭调度时保留管理能力。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Param _ string 公共初始化器提供的数据库路径，当前复用公共连接
@Return err error 失败原因，成功为 nil
@Modify description 从 SQLite 加载配置，启停开关仅控制调度。
*/
func InitializeDeals(_ string) error {
	enabled, _ := strconv.ParseBool(os.Getenv("DEALS_ENABLED"))
	// 总开关只控制定时任务，关闭采集后管理员仍可管理 SQLite 中的来源。
	var modelURL string
	if enabled {
		modelURL = firstText(strings.TrimSpace(os.Getenv("DEALS_LLM_URL")), config.Get().LLMBackendURL)
	}
	pipeline, err := Open(common.GetDB(), Settings{}, modelURL, os.Getenv("DEALS_INTERNAL_TOKEN"), nil)
	if err == nil {
		pipeline.enabled = enabled
		scheduled = pipeline
	}
	return err
}

/*
recheckDeals
@Description 在独立超时内复查到期的活动及库存。
@Create ShirakawaTyu 2026-12-12 15:44:19
@Modify description 按全局调度开关决定是否运行。
*/
func recheckDeals() {
	if scheduled == nil || !scheduled.enabled {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := scheduled.Recheck(ctx, time.Now().UTC()); err != nil {
		log.Printf("deals recheck: %v", err)
	}
}

/*
publishDeals
@Description 先轮询来源，再异步处理上新批次，避免模型耗时阻塞下一轮采集。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Modify description 允许空库启动后通过管理员导入来源。
*/
func publishDeals() {
	if scheduled == nil || !scheduled.enabled {
		return
	}
	collect, cancelCollect := context.WithTimeout(context.Background(), 4*time.Minute)
	scheduled.Collect(collect, time.Now())
	cancelCollect()
	// Keep slow model rounds off the source polling ticker. Publish's TryLock
	// ensures only one worker is active, even if the next tick arrives early.
	go func(p *Pipeline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := p.Publish(ctx, time.Now()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("deals update: %v", err)
		}
	}(scheduled)
}
