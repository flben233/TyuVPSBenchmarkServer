package service

import (
	authUtil "VPSBenchmarkBackend/internal/auth/util"
	"VPSBenchmarkBackend/internal/cache"
	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/config"
	"VPSBenchmarkBackend/internal/exporter"
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/response"
	"VPSBenchmarkBackend/internal/inspector/store"
	"VPSBenchmarkBackend/internal/inspector/util"
	"VPSBenchmarkBackend/internal/mq"
	"VPSBenchmarkBackend/pkg/batch"
	"VPSBenchmarkBackend/pkg/perfmon"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"
	"io"
	"log"
	"math/rand"
	"net/http"
	"strconv"
	"time"
)

var statusReports reportLimiter

const (
	pingInterval = 120 * time.Second
	putInterval  = 30 * time.Second
	putMaxLength = 1
	pingSource   = "inspector_ping"
)

func init() {
	common.RegisterCronJob(pingInterval, pingHosts)
	mq.LateSubscribe(pingSource, context.Background(), postPing)
}

// 向mq提交Ping任务，由Exporter消费并执行，然后异步接受结果
func pingHosts() {
	hosts, err := store.ListAllHost()
	if err != nil {
		log.Printf("Failed to list all hosts for pinging: %v", err)
		return
	}
	for _, host := range hosts {
		err = mq.PublishJSON(exporter.PingRoute, pingSource, exporter.PingReq{
			HostID:      host.ID,
			Target:      host.Target,
			MonitorType: host.MonitorType,
		})
		if err != nil {
			log.Printf("Failed to write ping messages to mq: %v", err)
		}
	}
}

func postPing(msg *amqp.Delivery) error {
	var resp exporter.PingResp
	err := json.Unmarshal(msg.Body, &resp)
	if err != nil {
		return fmt.Errorf("failed to unmarshal ping message: %v", err)
	}
	host, err := store.GetHostByID(resp.HostID)
	if err != nil {
		return fmt.Errorf("failed to get host by ID %d: %v", resp.HostID, err)
	}
	pingData := []model.PingPoint{{
		HostID:  resp.HostID,
		Latency: resp.Lat,
		Time:    time.Now(),
	}}

	if host.Notify {
		setting, err := store.GetSettingByUserID(host.UserID)
		if err != nil {
			return fmt.Errorf("failed to get setting for user %d: %v", host.UserID, err)
		}
		if setting.NotifyURL == nil {
			return nil
		}
		offlineNotifyKey := fmt.Sprintf("inspector:offline_notify:%d", host.ID)
		if resp.Lat == 0 {
			points, err := store.QueryLatestNPingPoints(host.ID, host.NotifyTolerance)
			if err != nil {
				return fmt.Errorf("failed to query latest ping points for host %d: %v", host.ID, err)
			}
			// 如果最新的 NotifyTolerance 条数据都是 0，才通知用户主机离线，避免偶尔的网络波动导致误报
			if int64(len(points)) == host.NotifyTolerance && batch.IsAllTrue(points, func(p model.PingPoint) bool { return p.Latency == 0 }) {
				exists, _ := cache.GetClient().Exists(context.Background(), offlineNotifyKey).Result()
				if exists == 0 {
					tryNotify(*setting.NotifyURL, fmt.Sprintf("主机 %s (%s) 离线", host.Name, host.Target))
					_ = cache.GetClient().Set(context.Background(), offlineNotifyKey, "1", time.Hour).Err()
				}
			}
		} else {
			// 如果主机之前被标记为离线了，现在恢复了，就通知用户主机上线了，并删除离线通知的标记
			exists, _ := cache.GetClient().Exists(context.Background(), offlineNotifyKey).Result()
			if exists > 0 {
				cache.GetClient().Del(context.Background(), offlineNotifyKey)
				tryNotify(*setting.NotifyURL, fmt.Sprintf("主机 %s (%s) 上线", host.Name, host.Target))
			}
		}
	}

	if err := store.SavePingPoints(pingData); err != nil {
		return fmt.Errorf("failed to save ping points for host %d: %v", host.ID, err)
	}
	return nil
}

func CreateHost(userID int64, target, monitorType, name, tags string, notify bool, notifyTolerance int64, trafficSettlementDay int, monthlyTrafficLimit float64) (int64, error) {
	hosts, err := store.CountUserHosts(userID)
	if err != nil {
		return 0, err
	}
	if !authUtil.CheckInspectorQuota(userID, hosts) {
		return 0, &common.LimitExceededError{Message: fmt.Sprintf("Host limit reached: %d hosts", hosts)}
	}
	id := rand.Int63()
	for _, err = store.GetHostByID(id); !errors.Is(err, gorm.ErrRecordNotFound); _, err = store.GetHostByID(id) {
		if err != nil {
			return 0, fmt.Errorf("failed to check host ID %d: %w", id, err)
		}
		id = rand.Int63()
	}
	host := &model.InspectHost{
		ID:                   id,
		UserID:               userID,
		Target:               target,
		MonitorType:          monitorType,
		Name:                 name,
		Tags:                 tags,
		Notify:               notify,
		NotifyTolerance:      notifyTolerance,
		TrafficSettlementDay: trafficSettlementDay,
		MonthlyTrafficLimit:  monthlyTrafficLimit,
	}
	if err := store.CreateHost(host); err != nil {
		return 0, err
	}
	return host.ID, nil
}

// hostOwnedByUser 判断主机是否属于指定用户
func hostOwnedByUser(userID, hostID int64) bool {
	ids := store.GetHostIDByUser(userID)
	for _, id := range ids {
		if id == hostID {
			return true
		}
	}
	return false
}

func UpdateHost(userID int64, hostID int64, name, tags, target, monitorType string, notify bool, notifyTolerance int64, trafficSettlementDay int, monthlyTrafficLimit float64) error {
	// 校验主机属于当前用户
	if !hostOwnedByUser(userID, hostID) {
		return &common.InvalidParamError{Message: fmt.Sprintf("host %d not found or not owned by user", hostID)}
	}

	host, err := store.GetHostByID(hostID)
	if err != nil {
		return fmt.Errorf("failed to get host by ID %d: %w", hostID, err)
	}
	host.Name = name
	host.Tags = tags
	host.Target = target
	host.MonitorType = monitorType
	host.Notify = notify
	host.NotifyTolerance = notifyTolerance
	host.TrafficSettlementDay = trafficSettlementDay
	host.MonthlyTrafficLimit = monthlyTrafficLimit

	store.UpdateHost(host)
	return nil
}

func DeleteHost(userID int64, hostID int64) error {
	// 校验主机属于当前用户
	if !hostOwnedByUser(userID, hostID) {
		return &common.InvalidParamError{Message: fmt.Sprintf("host %d not found or not owned by user", hostID)}
	}
	return store.DeleteHost(hostID)
}

func UpdateHostOrder(userID int64, hostIDs []int64) error {
	// 校验所有主机属于当前用户
	ids := store.GetHostIDByUser(userID)
	idSet := make(map[int64]bool)
	for _, id := range ids {
		idSet[id] = true
	}
	for _, hostID := range hostIDs {
		if !idSet[hostID] {
			return &common.InvalidParamError{Message: fmt.Sprintf("host %d not found or not owned by user", hostID)}
		}
	}

	// 更新custom_order，使用索引作为排序值
	for i, hostID := range hostIDs {
		host, err := store.GetHostByID(hostID)
		if err != nil {
			return err
		}
		host.CustomOrder = i
		store.UpdateHost(host)
	}
	return nil
}

func ListHosts(userID int64) ([]response.HostListResponse, error) {
	hosts, err := store.ListHostsByUser(userID)
	if err != nil {
		return nil, err
	}

	// 按 custom_order 和名称排序
	util.SortHosts(hosts)

	inspectHosts := make([]response.HostListResponse, len(hosts))
	for i, host := range hosts {
		inspectHosts[i] = response.HostListResponse{
			ID:                   strconv.FormatInt(host.ID, 10),
			UserID:               host.UserID,
			Target:               host.Target,
			MonitorType:          host.MonitorType,
			Name:                 host.Name,
			Tags:                 host.Tags,
			Notify:               host.Notify,
			NotifyTolerance:      host.NotifyTolerance,
			TrafficSettlementDay: host.TrafficSettlementDay,
			MonthlyTrafficLimit:  host.MonthlyTrafficLimit,
			CustomOrder:          host.CustomOrder,
			LastUpdate:           host.LastUpdate,
			ServerStatus:         host.ServerStatus,
		}
	}
	return inspectHosts, nil
}

func PutData(trafficData []model.TrafficPoint, hostInfo perfmon.ServerStatus, hostID int64) error {
	// 校验数据，理论上ID都是一样的
	_, err := store.GetHostByID(hostID)
	if err != nil {
		return &common.InvalidParamError{Message: fmt.Sprintf("host %d not found", hostID)}
	}
	for _, point := range trafficData {
		if point.HostID != hostID {
			return &common.InvalidParamError{Message: fmt.Sprintf("all data points must have the same host ID %d", hostID)}
		}
	}
	if len(trafficData) > putMaxLength {
		return &common.InvalidParamError{Message: fmt.Sprintf("too many data points, max length is %d", putMaxLength)}
	}
	return statusReports.run(hostID, putInterval, func() error {
		now := time.Now()
		if err := store.UpdateHostStatus(hostID, hostInfo, now); err != nil {
			return err
		}
		if err := store.SaveStatusPoint(model.StatusPoint{
			HostID:   hostID,
			Cpu:      hostInfo.CpuUsagePercent,
			Mem:      hostInfo.MemoryUsagePercent,
			Upload:   hostInfo.UploadMbps,
			Download: hostInfo.DownloadMbps,
			Time:     now,
		}); err != nil {
			return err
		}
		return store.SaveTrafficPoints(trafficData)
	})
}

// buildHostSeries 查询并组装主机在时间范围内的ping与状态序列，
// QueryData与GetVisitorPage共用；短时间范围（≤24h）保留丢包点，长时间范围聚合后不再保留
func buildHostSeries(hostID int64, start, end int64, interval string) (ping []response.PingPointData, status []response.StatusPointData, err error) {
	withLossPoints := (end - start) <= 24*3600*1000000000
	rawPingPoints, err := store.QueryPingPoints(hostID, start, end, interval, withLossPoints)
	if err != nil {
		return nil, nil, err
	}
	ping = util.ConvertToPointVO(rawPingPoints)

	rawStatusPoints, err := store.QueryStatusPoints(hostID, start, end, interval)
	if err != nil {
		return nil, nil, err
	}
	status = util.ConvertToStatusPointVO(rawStatusPoints)
	return ping, status, nil
}

func QueryData(userID int64, start, end int64, interval string) ([]*response.HostData, error) {
	hosts, err := store.ListHostsByUser(userID)
	if err != nil {
		return nil, err
	}

	// 按 custom_order 和名称排序
	util.SortHosts(hosts)

	data := make([]*response.HostData, len(hosts))
	for i, host := range hosts {
		pingPoints, statusPoints, err := buildHostSeries(host.ID, start, end, interval)
		if err != nil {
			return nil, err
		}

		recv, sent, err := store.QueryTrafficSum(host.ID, start, end)
		if err != nil {
			return nil, err
		}
		var trafficUsage float64
		if host.TrafficSettlementDay > 0 {
			since := calculateLastSettlementDate(host.TrafficSettlementDay, time.Now())
			trafficUsage, err = store.QueryTrafficSince(host.ID, since)
			if err != nil {
				return nil, err
			}
		}
		latestPing, err := store.QueryLatestPing(host.ID, start, end)
		if err != nil {
			return nil, err
		}
		lossRate, err := store.QueryLossRate(host.ID, start, end)
		if err != nil {
			return nil, err
		}
		returnPing, err := store.QueryReturnPing(host.ID, start, end, interval)
		if err != nil {
			return nil, err
		}
		data[i] = &response.HostData{
			Ping:                 pingPoints,
			Status:               statusPoints,
			ReturnPing:           returnPing,
			Loss:                 lossRate,
			Sent:                 sent,
			Recv:                 recv,
			ID:                   strconv.FormatInt(host.ID, 10),
			Target:               host.Target,
			MonitorType:          host.MonitorType,
			Name:                 host.Name,
			Tags:                 host.Tags,
			Notify:               host.Notify,
			NotifyTolerance:      host.NotifyTolerance,
			TrafficSettlementDay: host.TrafficSettlementDay,
			MonthlyTrafficLimit:  host.MonthlyTrafficLimit,
			CustomOrder:          host.CustomOrder,
			TrafficUsage:         trafficUsage,
			LatestPing:           latestPing,
			LastUpdate:           host.LastUpdate,
			ServerStatus:         host.ServerStatus,
		}
	}
	return data, nil
}

func GetUserSettings(userID int64) (*response.SettingData, error) {
	setting, err := store.GetSettingByUserID(userID)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			setting = &model.InspectorSetting{
				UserID: userID,
			}
			if err := store.UpsertSetting(setting); err != nil {
				log.Printf("Failed to create default setting for user %d: %v", userID, err)
			}
		} else {
			log.Printf("Failed to get setting for user %d: %v", userID, err)
			setting = &model.InspectorSetting{UserID: userID}
		}
	}
	allowedHostIDs, err := parseAllowedHostIDs(setting.AllowedHostIDs)
	if err != nil {
		return nil, fmt.Errorf("failed to parse allowed host IDs for user %d: %w", userID, err)
	}
	return &response.SettingData{
		NotifyURL:      setting.NotifyURL,
		BgURL:          setting.BgURL,
		VisitorEnabled: setting.VisitorEnabled,
		AllowedHostIDs: allowedHostIDs,
	}, nil
}

func UpdateUserSettings(userID int64, notifyURL, bgURL *string, visitorEnabled bool, allowedHostIDs []string) error {
	setting, err := store.GetSettingByUserID(userID)
	if err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		setting = &model.InspectorSetting{UserID: userID}
	}
	setting.BgURL = bgURL
	setting.NotifyURL = notifyURL
	setting.VisitorEnabled = visitorEnabled
	allowedHostIDsStr, err := formatAllowedHostIDs(allowedHostIDs)
	if err != nil {
		return fmt.Errorf("failed to format allowed host IDs for user %d: %w", userID, err)
	}
	setting.AllowedHostIDs = allowedHostIDsStr
	return store.UpsertSetting(setting)
}

func TestNotify(notifyURL string) {
	tryNotify(notifyURL, "这是一条测试通知")
}

func tryNotify(notifyURL string, message string) {
	// 发送通知
	go func() {
		notifyReq := map[string]interface{}{
			"urls":  notifyURL,
			"body":  message,
			"title": "Lolicon Monitor 通知",
		}
		reqBytes, err := json.Marshal(notifyReq)
		if err != nil {
			log.Printf("Failed to marshal notify request: %v", err)
			return
		}
		resp, err := http.Post(config.Get().AppriseURL, "application/json", bytes.NewReader(reqBytes))
		if err != nil {
			log.Printf("Failed to send notify request: %v", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			bodyBytes, _ := io.ReadAll(resp.Body)
			log.Printf("Failed to send notify request, status: %d, response: %s", resp.StatusCode, string(bodyBytes))
		}
	}()
}

func parseAllowedHostIDs(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}

	var hostIDs []string
	if err := json.Unmarshal([]byte(raw), &hostIDs); err != nil {
		return nil, err
	}
	return hostIDs, nil
}

func formatAllowedHostIDs(hostIDs []string) (string, error) {
	if len(hostIDs) == 0 {
		return "", nil
	}

	data, err := json.Marshal(hostIDs)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func calculateLastSettlementDate(day int, now time.Time) time.Time {
	if day <= 0 {
		return time.Time{}
	}
	year, month, today := now.Date()
	var settlementDay int
	if today >= day {
		settlementDay = day
	} else {
		month--
		if month == 0 {
			month = 12
			year--
		}
		settlementDay = day
	}
	lastDay := time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if settlementDay > lastDay {
		settlementDay = lastDay
	}
	return time.Date(year, month, settlementDay, 0, 0, 0, 0, time.UTC)
}
