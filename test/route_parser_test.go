package test

import (
	"VPSBenchmarkBackend/internal/inspector/model"
	"VPSBenchmarkBackend/internal/inspector/probe"
	"VPSBenchmarkBackend/internal/inspector/util"
	"reflect"
	"testing"
)

func TestRouteParser(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  []model.RouteHop
	}{
		{
			name:  "normal hop with full fields",
			input: "1|192.168.31.1|XiaoQin|1.67|0||局域网|局域网|局域网|局域网|0.0000|0.0000\n",
			want: []model.RouteHop{
				{Hop: 1, IP: "192.168.31.1", Hostname: "XiaoQin", RTT: "1.67", ASN: "0", Geo: "局域网 局域网 局域网 局域网", Latency: 1.67},
			},
		},
		{
			name:  "normal hop with empty hostname and partial geo",
			input: "2|100.100.100.100||5.23|4134|中国|浙江|杭州||电信|30.274100|120.155100\n",
			want: []model.RouteHop{
				{Hop: 2, IP: "100.100.100.100", Hostname: "", RTT: "5.23", ASN: "4134", Geo: "中国 浙江 杭州 电信", Latency: 5.23},
			},
		},
		{
			name:  "timeout hop",
			input: "3|*||||||\n",
			want: []model.RouteHop{
				{Hop: 3, IP: "", Hostname: "", RTT: "", ASN: "", Geo: "", Latency: 0},
			},
		},
		{
			name: "mixed output keeps first success per ttl",
			input: "1|192.168.31.1|XiaoQin|1.67|0||局域网|局域网|局域网|局域网|0.0000|0.0000\n" +
				"1|192.168.31.1|XiaoQin|2.05|0||局域网|局域网|局域网|局域网|0.0000|0.0000\n" +
				"2|*||||||\n" +
				"2|*||||||\n" +
				"3|202.97.0.1||4.85|4134|中国|广东|广州||电信|23.129100|113.264400\n",
			want: []model.RouteHop{
				{Hop: 1, IP: "192.168.31.1", Hostname: "XiaoQin", RTT: "1.67", ASN: "0", Geo: "局域网 局域网 局域网 局域网", Latency: 1.67},
				{Hop: 2, IP: "", Hostname: "", RTT: "", ASN: "", Geo: "", Latency: 0},
				{Hop: 3, IP: "202.97.0.1", Hostname: "", RTT: "4.85", ASN: "4134", Geo: "中国 广东 广州 电信", Latency: 4.85},
			},
		},
		{
			name: "successful probe overrides earlier timeout probe of same ttl",
			input: "4|*||||||\n" +
				"4|1.2.3.4|host|9.99|6453||美国||||32.100000|-110.900000\n",
			want: []model.RouteHop{
				{Hop: 4, IP: "1.2.3.4", Hostname: "host", RTT: "9.99", ASN: "6453", Geo: "美国", Latency: 9.99},
			},
		},
		{
			name:  "CRLF output",
			input: "1|1.1.1.1||0.50|13335|美国|||||-32.000000|146.000000\r\n2|*||||||\r\n",
			want: []model.RouteHop{
				{Hop: 1, IP: "1.1.1.1", Hostname: "", RTT: "0.50", ASN: "13335", Geo: "美国", Latency: 0.5},
				{Hop: 2, IP: "", Hostname: "", RTT: "", ASN: "", Geo: "", Latency: 0},
			},
		},
		{
			name:  "empty and malformed lines are skipped",
			input: "\ngarbage\nabc|def\n1.5|1.1.1.1\n7|1.1.1.1|host|1.2\n\n",
			want:  []model.RouteHop{},
		},
		{
			name:  "empty output",
			input: "",
			want:  []model.RouteHop{},
		},
		{
			name: "banner-like lines before hops are ignored",
			input: "NextTrace 1.4.2, connect by unknown\n" +
				"1|1.1.1.1|one.one.one.one|0.50|13335|美国|||||-32.000000|146.000000\n",
			want: []model.RouteHop{
				{Hop: 1, IP: "1.1.1.1", Hostname: "one.one.one.one", RTT: "0.50", ASN: "13335", Geo: "美国", Latency: 0.5},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := probe.ParseRouteOutput(tt.input)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("ParseRouteOutput() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRouteHash(t *testing.T) {
	telecom := []model.RouteHop{
		{Hop: 1, IP: "192.168.31.1", Hostname: "XiaoQin", RTT: "1.67", ASN: "", Geo: "局域网", Latency: 1.67},
		{Hop: 2, IP: "100.100.100.100", Hostname: "", RTT: "5.23", ASN: "4134", Geo: "中国 浙江 杭州 电信", Latency: 5.23},
	}
	// 同一路径仅时延不同
	telecomJitter := []model.RouteHop{
		{Hop: 1, IP: "192.168.31.1", Hostname: "XiaoQin", RTT: "9.99", ASN: "", Geo: "局域网", Latency: 9.99},
		{Hop: 2, IP: "100.100.100.100", Hostname: "", RTT: "8.88", ASN: "4134", Geo: "中国 浙江 杭州 电信", Latency: 8.88},
	}
	// 中途换了节点
	telecomRerouted := []model.RouteHop{
		{Hop: 1, IP: "192.168.31.1", Hostname: "XiaoQin", RTT: "1.67", ASN: "", Geo: "局域网", Latency: 1.67},
		{Hop: 2, IP: "202.97.0.1", Hostname: "", RTT: "5.23", ASN: "4134", Geo: "中国 广东 广州 电信", Latency: 5.23},
	}
	// AS号变化
	telecomOtherASN := []model.RouteHop{
		{Hop: 1, IP: "192.168.31.1", Hostname: "XiaoQin", RTT: "1.67", ASN: "", Geo: "局域网", Latency: 1.67},
		{Hop: 2, IP: "100.100.100.100", Hostname: "", RTT: "5.23", ASN: "4837", Geo: "中国 浙江 杭州 电信", Latency: 5.23},
	}
	timeouts := []model.RouteHop{
		{Hop: 1, IP: "", RTT: "", Latency: 0},
		{Hop: 2, IP: "", RTT: "", Latency: 0},
	}
	// 成功跳相同但超时跳不同（超时跳不参与哈希计算）
	telecomTimeout3 := append(append([]model.RouteHop{}, telecom...), model.RouteHop{Hop: 3, IP: "", RTT: "", Latency: 0})
	telecomTimeout4 := append(append([]model.RouteHop{}, telecom...), model.RouteHop{Hop: 4, IP: "", RTT: "", Latency: 0})

	tests := []struct {
		name string
		a    []model.RouteHop
		b    []model.RouteHop
		same bool
	}{
		{name: "same path with different rtt has same hash", a: telecom, b: telecomJitter, same: true},
		{name: "changed ip changes hash", a: telecom, b: telecomRerouted, same: false},
		{name: "changed asn changes hash", a: telecom, b: telecomOtherASN, same: false},
		{name: "same IPs at different TTLs", a: telecom, b: []model.RouteHop{telecom[0], {Hop: 3, IP: telecom[1].IP, ASN: telecom[1].ASN}}, same: false},
		{name: "hop order matters", a: telecom, b: []model.RouteHop{telecom[1], telecom[0]}, same: false},
		{name: "all-timeout path hashes same as empty path", a: timeouts, b: []model.RouteHop{}, same: true},
		{name: "same successful hops with different timeout hops has same hash", a: telecomTimeout3, b: telecomTimeout4, same: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotSame := util.RouteHash(tt.a) == util.RouteHash(tt.b)
			if gotSame != tt.same {
				t.Errorf("RouteHash(%+v) vs RouteHash(%+v): same = %v, want %v", tt.a, tt.b, gotSame, tt.same)
			}
		})
	}

	t.Run("stable digest for known two-hop path", func(t *testing.T) {
		// 序列化结果为 "1|1.1.1.1|13335\n2|2.2.2.2|4837\n" 的SHA-256
		want := "c1302241aeecabb2106e91ccef692e5abe00ef6d52c35d411c23eca62c8a8dd0"
		got := util.RouteHash([]model.RouteHop{
			{Hop: 1, IP: "1.1.1.1", ASN: "13335", RTT: "0.50", Latency: 0.5},
			{Hop: 2, IP: "2.2.2.2", ASN: "4837", RTT: "20.01", Latency: 20.01},
		})
		if got != want {
			t.Errorf("RouteHash() = %q, want %q", got, want)
		}
	})

	t.Run("stable digest for empty hop list", func(t *testing.T) {
		// 空序列化结果的SHA-256
		want := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
		if got := util.RouteHash(nil); got != want {
			t.Errorf("RouteHash(nil) = %q, want %q", got, want)
		}
	})

	t.Run("stable digest skips timeout hops", func(t *testing.T) {
		// 超时跳被跳过，序列化结果为 "1|1.1.1.1|13335\n" 的SHA-256
		want := "d5833d961078f7cc00cc4ddac16bc29186f4fb6ea21259963f5beb380aa3c6d5"
		got := util.RouteHash([]model.RouteHop{
			{Hop: 1, IP: "1.1.1.1", ASN: "13335", RTT: "0.50", Latency: 0.5},
			{Hop: 2, IP: "", RTT: "", Latency: 0},
		})
		if got != want {
			t.Errorf("RouteHash() = %q, want %q", got, want)
		}
	})
}
