package store

import (
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/util"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"gorm.io/gorm"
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
	return migrateRoutes(db)
}

// SaveRouteRecords 同一批上报在一个事务内完成比较和写入。
func SaveRouteRecords(hostID int64, routes []request.RouteReportItem) error {
	now := time.Now()
	return db.Transaction(func(tx *gorm.DB) error {
		for _, route := range routes {
			raw, err := json.Marshal(route.Hops)
			if err != nil {
				return err
			}
			record := model.InspectRouteRecord{
				HostID: hostID, ISP: route.ISP, Target: route.Target, Hops: string(raw),
				FirstTime: now, LastTime: now,
			}
			if err := saveRoute(tx, record, route.Hops); err != nil {
				return err
			}
		}
		return nil
	})
}

func saveRoute(tx *gorm.DB, record model.InspectRouteRecord, hops []model.RouteHop) error {
	record.TargetTTL = util.RouteTargetTTL(record.Target, hops)
	record.RouteHash = util.RouteHash(hops)
	if record.Target != "" {
		record.RouteHash = fmt.Sprintf("%x", sha256.Sum256([]byte(record.Target+"|"+record.RouteHash)))
	}
	scope := tx.Where("host_id = ? AND isp = ? AND target = ? AND target_ttl = ?",
		record.HostID, record.ISP, record.Target, record.TargetTTL).Session(&gorm.Session{})
	if record.ID == 0 {
		// 精确命中时无需解码历史跳点。
		result := scope.Model(&model.InspectRouteRecord{}).Where("route_hash = ?", record.RouteHash).
			Update("last_time", record.LastTime)
		if result.Error != nil || result.RowsAffected > 0 {
			return result.Error
		}
	}
	var candidates []model.InspectRouteRecord
	if record.TargetTTL > 0 {
		if err := scope.Find(&candidates).Error; err != nil {
			return err
		}
	}
	var match *model.InspectRouteRecord
	var previous []model.RouteHop
	for i := range candidates {
		var other []model.RouteHop
		if json.Unmarshal([]byte(candidates[i].Hops), &other) != nil || !util.SameRoute(record.Target, hops, other) {
			continue
		}
		if match != nil {
			// 超时遮住了两条已知路径的差异，不能借此把它们连在一起。
			match = nil
			break
		}
		match, previous = &candidates[i], other
	}
	if match == nil {
		return tx.Save(&record).Error
	}
	if record.FirstTime.Before(match.FirstTime) {
		match.FirstTime = record.FirstTime
	}
	if record.LastTime.After(match.LastTime) {
		match.LastTime = record.LastTime
	}
	// 只用更完整的整次观测替换样本，不拼接来自不同时间的跳点。
	if respondingHops(hops) > respondingHops(previous) {
		match.Hops, match.RouteHash = record.Hops, record.RouteHash
	}
	if record.ID != 0 {
		if err := tx.Delete(&record).Error; err != nil {
			return err
		}
	}
	return tx.Save(match).Error
}

func respondingHops(hops []model.RouteHop) int {
	n := 0
	for _, hop := range hops {
		if hop.IP != "" {
			n++
		}
	}
	return n
}

// migrateRoutes 首次升级时按原始记录顺序回放。事务失败可重试，已处理的行不再参与迁移。
func migrateRoutes(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		var rows []model.InspectRouteRecord
		result := tx.Where("target_ttl IS NULL").FindInBatches(&rows, 100, func(_ *gorm.DB, _ int) error {
			for _, row := range rows {
				var hops []model.RouteHop
				if err := json.Unmarshal([]byte(row.Hops), &hops); err != nil {
					// 损坏的原始数据保持原样，不参与容错归并。
					if err := tx.Model(&row).Update("target_ttl", 0).Error; err != nil {
						return err
					}
					continue
				}
				if err := saveRoute(tx, row, hops); err != nil {
					return err
				}
			}
			return nil
		})
		return result.Error
	})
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
