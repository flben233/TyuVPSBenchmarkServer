package main

import (
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/request"
	"VPSBenchmarkBackend/internal/inspector/util"
	"context"
	"fmt"
	"log"
	"net/netip"
	"os/exec"
	"time"
)

const (
	// 回程路由三网探测目标默认值
	defaultRouteTelecomTarget = "219.141.136.12"
	defaultRouteUnicomTarget  = "202.106.50.1"
	defaultRouteMobileTarget  = "221.131.143.69"
	// 首次运行延迟5分钟避免启动时突发（探测间隔默认值见util.DefaultAgentRouteInterval）
	routeFirstDelay = 5 * time.Minute
	// 单个目标的探测超时
	routeTraceTimeout = 120 * time.Second
)

// collectRoutesLoop 在后台按固定间隔采集三网回程路由并上报，
// 独立于状态/流量上报运行，任何失败仅记录日志，不影响其他上报
func collectRoutesLoop(hostID int64, serverURL string, targets []returnTarget) {
	time.Sleep(routeFirstDelay)
	for {
		collectRoutesOnce(hostID, serverURL, targets)
		time.Sleep(util.AgentRouteInterval())
	}
}

type returnTarget struct {
	isp     string
	address string
}

func returnTargets() []returnTarget {
	configured := []returnTarget{
		{model.ISPTelecom, util.EnvWithDefault("INSPECTOR_ROUTE_TELECOM", defaultRouteTelecomTarget)},
		{model.ISPUnicom, util.EnvWithDefault("INSPECTOR_ROUTE_UNICOM", defaultRouteUnicomTarget)},
		{model.ISPMobile, util.EnvWithDefault("INSPECTOR_ROUTE_MOBILE", defaultRouteMobileTarget)},
	}
	targets := make([]returnTarget, 0, len(configured))
	for _, target := range configured {
		address, err := netip.ParseAddr(target.address)
		if err != nil || address.Zone() != "" {
			log.Printf("Invalid return probe IP for %s: %s", target.isp, target.address)
			continue
		}
		targets = append(targets, returnTarget{target.isp, address.Unmap().String()})
	}
	return targets
}

func collectRoutesOnce(hostID int64, serverURL string, targets []returnTarget) {
	if _, err := exec.LookPath("nexttrace"); err != nil {
		log.Println("nexttrace not found in PATH, skip route collection")
		return
	}
	routes := make([]request.RouteReportItem, 0, len(targets))
	for _, t := range targets {
		output, err := runNexttrace(t.address)
		if err != nil {
			log.Printf("Route trace to %s (%s) failed: %v", t.address, t.isp, err)
			continue
		}
		hops := util.ParseRouteOutput(output)
		// 失败或空的路由不产生记录
		if !util.HasValidRouteHop(hops) {
			log.Printf("Route trace to %s (%s) returned no usable hops, skip", t.address, t.isp)
			continue
		}
		routes = append(routes, request.RouteReportItem{ISP: t.isp, Target: t.address, Hops: hops})
	}
	if len(routes) == 0 {
		return
	}
	if err := reportInspectorData(serverURL, "/api/inspector/data/route", request.PutRouteRequest{HostID: hostID, Routes: routes}); err != nil {
		log.Printf("Return route report failed: %v", err)
	}
}

func runNexttrace(target string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), routeTraceTimeout)
	defer cancel()
	output, err := exec.CommandContext(ctx, "nexttrace", "--raw", target).Output()
	if err != nil {
		return "", fmt.Errorf("nexttrace --raw %s: %w", target, err)
	}
	return string(output), nil
}
