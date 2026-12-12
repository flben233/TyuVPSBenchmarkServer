// Package main 启动 Lolicon VPS 后端服务。
package main

import (
	_ "VPSBenchmarkBackend/docs"
	"VPSBenchmarkBackend/internal/auth"
	_ "VPSBenchmarkBackend/internal/auth"
	"VPSBenchmarkBackend/internal/cache"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/config"
	_ "VPSBenchmarkBackend/internal/deals"
	_ "VPSBenchmarkBackend/internal/inspector"
	_ "VPSBenchmarkBackend/internal/lookingglass"
	_ "VPSBenchmarkBackend/internal/monitor"
	"VPSBenchmarkBackend/internal/mq"
	_ "VPSBenchmarkBackend/internal/mq"
	_ "VPSBenchmarkBackend/internal/report"
	_ "VPSBenchmarkBackend/internal/tool"
	_ "VPSBenchmarkBackend/internal/webssh"
	"VPSBenchmarkBackend/internal/webssh/mcp"
	"fmt"
	"log"

	"github.com/gin-gonic/gin"
	swaggerFiles "github.com/swaggo/files"
	ginSwagger "github.com/swaggo/gin-swagger"
)

// TODO: 优化SQL查询性能

// main 启动服务并注册包括 Deals 在内的 Swagger 文档。
// @Modify description 加载 Swagger 定义并声明管理接口的 Bearer 认证方式。
// @title Lolicon VPS API
// @BasePath /api
// @securityDefinitions.apikey BearerAuth
// @in header
// @name Authorization
// @description 使用 Bearer 加空格和登录令牌。
func main() {
	err := config.Load("config.json")
	if err != nil {
		fmt.Println("Error loading config:", err)
		return
	}

	// Initialize database
	dbPath := "./data/benchmark.db"
	if err := common.InitDB(dbPath); err != nil {
		log.Fatalf("Failed to initialize database: %v", err)
	}
	log.Println("Database initialized successfully at", dbPath)

	cfg := config.Get()
	if cfg.SouinURL == "" {
		log.Println("Warning: SouinURL is not set, cache management will be disabled")
	}

	// Initialize redis
	if err := cache.InitRedis(cfg.RedisHost, cfg.RedisPasswd, 0); err != nil {
		log.Fatalf("Failed to initialize Redis: %v", err)
	}
	log.Println("Redis initialized successfully at", cfg.RedisHost)

	// Initialize mq
	if err := mq.InitMQ(cfg.RabbitMQURL, cfg.RabbitMQPoolSize); err != nil {
		log.Fatalf("Failed to initialize message queue: %v", err)
	}
	log.Println("Message queue initialized successfully")

	// Start background cron jobs
	common.RunCronJobs()
	log.Println("Background cron jobs started")

	go mcp.StartMCP()

	r := gin.Default()
	r.GET("swagger/*any", ginSwagger.WrapHandler(swaggerFiles.Handler))
	r.Use(auth.GetAllowCORSMiddleware())
	common.InitRouter("/api", r)

	r.Run(fmt.Sprintf(":%d", config.Get().Port))
}
