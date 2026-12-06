// Agent路由辅助函数单测（探测间隔解析/环境变量回退/有效跳判定）。
// 全部为纯函数，无init副作用，运行无需SKIP_QUESTDB_INIT环境变量
package test

import (
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/probe"
	"os"
	"testing"
	"time"
)

// 测试名统一以TestRoute开头，保证 -run "TestRoute" 过滤器能选中全部用例
func TestRouteAgentInterval(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "unset falls back to 24h default", value: "", want: 24 * time.Hour},
		{name: "1h parses", value: "1h", want: time.Hour},
		{name: "30m parses", value: "30m", want: 30 * time.Minute},
		{name: "invalid string falls back to 24h default", value: "abc", want: 24 * time.Hour},
		{name: "zero falls back to 24h default", value: "0s", want: 24 * time.Hour},
		{name: "negative falls back to 24h default", value: "-1h", want: 24 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// 空字符串在AgentRouteInterval中等价于未设置
			t.Setenv("INSPECTOR_ROUTE_INTERVAL", tt.value)
			if got := probe.AgentRouteInterval(); got != tt.want {
				t.Errorf("AgentRouteInterval() with %q = %v, want %v", tt.value, got, tt.want)
			}
		})
	}
}

// 测试名统一以TestRoute开头，保证 -run "TestRoute" 过滤器能选中全部用例
func TestRouteEnvWithDefault(t *testing.T) {
	const key = "INSPECTOR_ROUTE_TEST_ENV_KEY"
	t.Run("set returns value", func(t *testing.T) {
		t.Setenv(key, "custom-target")
		if got := probe.EnvWithDefault(key, "fallback"); got != "custom-target" {
			t.Errorf("EnvWithDefault() = %q, want %q", got, "custom-target")
		}
	})
	t.Run("unset returns fallback", func(t *testing.T) {
		// t.Setenv注册恢复钩子后再真正移除，等价于变量从未设置
		t.Setenv(key, "placeholder")
		os.Unsetenv(key)
		if got := probe.EnvWithDefault(key, "fallback"); got != "fallback" {
			t.Errorf("EnvWithDefault() = %q, want %q", got, "fallback")
		}
	})
	t.Run("empty value returns fallback", func(t *testing.T) {
		t.Setenv(key, "")
		if got := probe.EnvWithDefault(key, "fallback"); got != "fallback" {
			t.Errorf("EnvWithDefault() = %q, want %q", got, "fallback")
		}
	})
}

// 测试名统一以TestRoute开头，保证 -run "TestRoute" 过滤器能选中全部用例
func TestRouteAgentHopValidation(t *testing.T) {
	tests := []struct {
		name string
		hops []model.RouteHop
		want bool
	}{
		{name: "hop with ip is valid", hops: []model.RouteHop{{Hop: 1, IP: "1.1.1.1"}}, want: true},
		{name: "valid hop after timeout hops", hops: []model.RouteHop{{Hop: 1, IP: ""}, {Hop: 2, IP: "2.2.2.2"}}, want: true},
		{name: "all timeout hops are invalid", hops: []model.RouteHop{{Hop: 1, IP: ""}, {Hop: 2, IP: ""}}, want: false},
		{name: "empty hop list is invalid", hops: []model.RouteHop{}, want: false},
		{name: "nil hop list is invalid", hops: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := probe.HasValidRouteHop(tt.hops); got != tt.want {
				t.Errorf("HasValidRouteHop(%+v) = %v, want %v", tt.hops, got, tt.want)
			}
		})
	}
}
