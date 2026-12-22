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
	reports "VPSBenchmarkBackend/internal/report/store"
)

// scheduled 由数据库初始化器装配，定时任务与 HTTP 管理接口共享同一份配置和互斥锁。
var scheduled *Pipeline

/*
init
@Description 注册数据库初始化、采集上新、生命周期复查、任务对账和异常监控。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Modify description 注册短周期任务对账与执行器健康告警。
*/
func init() {
	common.RegisterDBInitializer(InitializeDeals)
	// 分钟级入口负责挑选到期工作；来源轮询、上新截止时间和活动复查各有自己的持久化时钟。
	common.RegisterCronJob(5*time.Minute, recheckDeals)
	common.RegisterCronJob(5*time.Minute, publishDeals)
	// 对账独立于上新周期，短任务不用等到下次采集才发布。监控只告警，不替执行器判定终态。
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
	// 空值 Settings{} 表示恢复数据库清单。完成迁移和索引构建后再向其他入口公开实例。
	pipeline, err := Open(common.GetDB(), Settings{}, modelURL, os.Getenv("DEALS_INTERNAL_TOKEN"), nil)
	if err == nil {
		err = reports.SyncMerchants(common.GetDB(), "", "")
	}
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
	// 这里的时限只覆盖生命周期更新和复查入队，远端执行有独立的超时。
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	if err := scheduled.Recheck(ctx, time.Now().UTC()); err != nil {
		log.Printf("deals recheck: %v", err)
	}
}

/*
publishDeals
@Description 先轮询来源，再异步准备上新批次，避免补取图片和组批阻塞下一轮采集。
@Create ShirakawaTyu 2026-12-09 23:51:40
@Modify description 允许空库启动后通过管理员导入来源。
*/
func publishDeals() {
	if scheduled == nil || !scheduled.enabled {
		return
	}
	// 先让本轮各来源提交候选，再取上新截止时间，避免新条目错过当前批次。
	collect, cancelCollect := context.WithTimeout(context.Background(), 4*time.Minute)
	scheduled.Collect(collect, time.Now())
	cancelCollect()
	// 图片补取和组批可能跨过下一个轮询点。Publish 自身互斥，只负责入队，实际投递由 SyncTasks 完成。
	go func(p *Pipeline) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := p.Publish(ctx, time.Now()); err != nil && !errors.Is(err, context.DeadlineExceeded) {
			log.Printf("deals update: %v", err)
		}
	}(scheduled)
}
