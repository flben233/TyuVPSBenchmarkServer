package store

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"context"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var routeRecords gorm.Interface[model.InspectRouteRecord]

func init() {
	common.RegisterDBInitializer(InitializeRouteStore)
	common.RegisterCronJob(CleanupScanInterval, purgeExpiredRouteRecords)
}

func InitializeRouteStore(dbPath string) error {
	db = common.GetDB()
	if err := db.AutoMigrate(&model.InspectRouteRecord{}); err != nil {
		return fmt.Errorf("failed to migrate route record store: %w", err)
	}
	routeRecords = gorm.G[model.InspectRouteRecord](db)
	return nil
}

// SaveRouteRecords preserves distinct paths; a repeated path refreshes its observation time.
func SaveRouteRecords(records []model.InspectRouteRecord) error {
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "host_id"}, {Name: "isp"}, {Name: "route_hash"}},
		DoUpdates: clause.AssignmentColumns([]string{"last_time"}),
	}).Create(&records).Error
}

// ListRouteRecordsByHost 按ISP与最后可见时间倒序列出主机的回程路由记录
func ListRouteRecordsByHost(hostID int64) ([]model.InspectRouteRecord, error) {
	return routeRecords.Where("host_id = ?", hostID).Order("isp ASC, last_time DESC").Find(context.Background())
}

// purgeExpiredRouteRecords 定期清理超过保留期未再出现的路由记录
func purgeExpiredRouteRecords() {
	cutoff := time.Now().AddDate(0, 0, -RetentionDays)
	result := db.Where("last_time < ?", cutoff).Delete(&model.InspectRouteRecord{})
	if result.Error != nil {
		log.Printf("Failed to purge expired route records: %v", result.Error)
	} else if result.RowsAffected > 0 {
		log.Printf("Purged %d route records not seen since %s", result.RowsAffected, cutoff.Format("2006-01-02"))
	}
}
