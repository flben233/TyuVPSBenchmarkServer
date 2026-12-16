package store

import (
	"net/url"
	"strings"

	"VPSBenchmarkBackend/internal/common"
	deals "VPSBenchmarkBackend/internal/deals/model"
	"VPSBenchmarkBackend/internal/report/model"
	"gorm.io/gorm"
)

// 只使用已登记的主域名和已确认的附加域名，不采信候选域名、标题或链接参数。
func merchantDomains(tx *gorm.DB) (map[string]string, error) {
	var vendors []deals.Vendor
	if err := tx.Select("id", "host", "hosts").Find(&vendors).Error; err != nil {
		return nil, err
	}
	owners := make(map[string]string)
	for _, v := range vendors {
		for _, host := range append(v.Hosts, v.Host) {
			root := deals.SiteRoot(host)
			if id, ok := owners[root]; ok && id != v.ID {
				owners[root] = ""
			} else {
				owners[root] = v.ID
			}
		}
	}
	return owners, nil
}

func matchLink(owners map[string]string, link string) string {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ""
	}
	return owners[deals.SiteRoot(u.Hostname())]
}

func resolveMerchant(tx *gorm.DB, row *benchmarkResult) error {
	if row.MerchantManual {
		var count int64
		if err := tx.Model(&deals.Vendor{}).Where("id = ?", row.MerchantID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return &common.InvalidParamError{Message: "商家不存在"}
		}
		return nil
	}
	owners, err := merchantDomains(tx)
	if err == nil {
		row.MerchantID = matchLink(owners, row.Link)
	}
	return err
}

// SyncMerchants 在注册表变更的同一事务内回填旧报告。合并迁移人工绑定，自动绑定重新确认唯一性。
func SyncMerchants(tx *gorm.DB, from, to string) error {
	if !tx.Migrator().HasTable(&benchmarkResult{}) {
		return nil
	}
	if from != "" {
		if err := tx.Model(&benchmarkResult{}).Where("merchant_id = ?", from).Update("merchant_id", to).Error; err != nil {
			return err
		}
	}
	var rows []benchmarkResult
	if err := tx.Select("id", "link", "merchant_id").Where("merchant_manual = false").Find(&rows).Error; err != nil || len(rows) == 0 {
		return err
	}
	owners, err := merchantDomains(tx)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if id := matchLink(owners, row.Link); id != row.MerchantID {
			if err := tx.Model(&row).Update("merchant_id", id).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// Merchants 按页批量获取公开商家资料和报告数量，不加载报告正文。
func Merchants(tx *gorm.DB, ids []string) (map[string]*model.Merchant, error) {
	result := make(map[string]*model.Merchant)
	if len(ids) == 0 {
		return result, nil
	}
	q := tx.Model(&deals.Vendor{}).Where("id IN ?", ids)
	if tx.Migrator().HasTable(&benchmarkResult{}) {
		q = q.Select("id, name, host, (?) AS report_count", tx.Model(&benchmarkResult{}).Select("count(*)").Where("merchant_id = deals_vendors.id"))
	} else {
		q = q.Select("id, name, host")
	}
	var rows []*model.Merchant
	if err := q.Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.ID] = row
	}
	return result, nil
}

func ReportLinks(tx *gorm.DB, merchantID string) ([]model.ReportLink, error) {
	rows := []model.ReportLink{}
	q := tx.Model(&benchmarkResult{}).Select("report_id, title, time, updated_at, merchant_id")
	if merchantID != "" {
		q = q.Where("merchant_id = ?", merchantID)
	}
	err := q.Order("time DESC, id DESC").Scan(&rows).Error
	return rows, err
}
