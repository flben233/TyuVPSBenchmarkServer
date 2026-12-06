package store

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/pkg/perfmon"
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
)

var db *gorm.DB
var hosts gorm.Interface[model.InspectHost]

func init() {
	common.RegisterDBInitializer(InitializeHostStore)
}

func InitializeHostStore(dbPath string) error {
	db = common.GetDB()
	if err := db.AutoMigrate(&model.InspectHost{}); err != nil {
		return fmt.Errorf("failed to migrate host store: %w", err)
	}
	hosts = gorm.G[model.InspectHost](db)
	return nil
}

func CreateHost(host *model.InspectHost) error {
	return hosts.Create(context.Background(), host)
}

func CountUserHosts(userID int64) (int64, error) {
	count, err := hosts.Where("user_id = ?", userID).Count(context.Background(), "*")
	return count, err
}

func GetHostByID(id int64) (*model.InspectHost, error) {
	host, err := hosts.Where("id = ?", id).First(context.Background())
	if err != nil {
		return nil, err
	}
	return &host, nil
}

func UpdateHost(host *model.InspectHost) {
	db.Save(host)
}

func UpdateHostStatus(id int64, status perfmon.ServerStatus, observedAt time.Time) error {
	result := db.Model(&model.InspectHost{}).Where("id = ?", id).Updates(map[string]any{
		"uptime_seconds":       status.UptimeSeconds,
		"cpu_usage_percent":    status.CpuUsagePercent,
		"memory_total_bytes":   status.MemoryTotalBytes,
		"memory_used_bytes":    status.MemoryUsedBytes,
		"memory_usage_percent": status.MemoryUsagePercent,
		"upload_mbps":          status.UploadMbps,
		"download_mbps":        status.DownloadMbps,
		"system":               status.System,
		"last_update":          observedAt,
	})
	if result.Error == nil && result.RowsAffected == 0 {
		return gorm.ErrRecordNotFound
	}
	return result.Error
}

func DeleteHost(id int64) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("host_id = ?", id).Delete(&model.InspectRouteRecord{}).Error; err != nil {
			return err
		}
		return tx.Delete(&model.InspectHost{}, id).Error
	})
}

func ListHostsByUser(userID int64) ([]model.InspectHost, error) {
	return hosts.Where("user_id = ?", userID).Find(context.Background())
}

func ListAllHost() ([]model.InspectHost, error) {
	return hosts.Find(context.Background())
}

func GetHostIDByUser(userID int64) []int64 {
	var ids []int64
	db.Model(&model.InspectHost{}).Where("user_id = ?", userID).Pluck("id", &ids)
	return ids
}
