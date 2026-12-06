package main

import (
	"VPSBenchmarkBackend/internal/inspector/probe"
	"VPSBenchmarkBackend/internal/inspector/request"
	"log"
	"time"

	probing "github.com/prometheus-community/pro-bing"
)

const defaultReturnPingInterval = 5 * time.Minute

func collectReturnPingLoop(hostID int64, serverURL string, targets []returnTarget) {
	interval, err := time.ParseDuration(probe.EnvWithDefault("INSPECTOR_RETURN_PING_INTERVAL", defaultReturnPingInterval.String()))
	if err != nil || interval < time.Minute {
		log.Printf("Invalid INSPECTOR_RETURN_PING_INTERVAL; using %s", defaultReturnPingInterval)
		interval = defaultReturnPingInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		collectReturnPing(hostID, serverURL, targets)
		<-ticker.C
	}
}

func collectReturnPing(hostID int64, serverURL string, targets []returnTarget) {
	report := request.PutReturnPingRequest{HostID: hostID, Time: time.Now().UTC()}
	for _, target := range targets {
		pinger := probing.New(target.address)
		pinger.SetPrivileged(true)
		pinger.Count = 3
		pinger.Interval = 300 * time.Millisecond
		pinger.Timeout = 4 * time.Second
		if err := pinger.Run(); err != nil {
			log.Printf("Return ping to %s (%s) failed: %v", target.address, target.isp, err)
			continue
		}
		stats := pinger.Statistics()
		if stats.PacketsSent > 0 {
			report.Samples = append(report.Samples, request.ReturnPingSample{
				ISP: target.isp, Target: target.address,
				Sent: int64(stats.PacketsSent), Received: int64(stats.PacketsRecv),
				RTT: float64(stats.AvgRtt) / float64(time.Millisecond),
			})
		}
	}
	if len(report.Samples) > 0 {
		if err := reportInspectorData(serverURL, "/api/inspector/data/return-ping", report); err != nil {
			log.Printf("Return ping report failed: %v", err)
		}
	}
}
