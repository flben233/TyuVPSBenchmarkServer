package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"VPSBenchmarkBackend/internal/common"
	"VPSBenchmarkBackend/internal/deals/model"
)

// MerchantFile 是 merchants.json 的导入导出结构，不包含禁用状态、别名等后台资料。
type MerchantFile struct {
	Merchants []MerchantConfig `json:"merchants"` // 商家配置列表
}

// MerchantConfig 是单个商家的可移植配置，导出时始终包含全部字段以便直接回导。
type MerchantConfig struct {
	Name      string               `json:"name"`      // 商家展示名称
	Host      string               `json:"host"`      // 官网主域名
	Hosts     []string             `json:"hosts"`     // 附加域名；导出为空数组而不是 null
	Affiliate *model.AffiliateRule `json:"affiliate"` // AFF 原链和替换规则；nil 导出为 null
}

// merchantImportEntry 是解析后的单条商家声明，零值或 false 标记表示字段未出现。
type merchantImportEntry struct {
	Host         string               // 规范化后的官网域名，同时作为已有商家匹配键
	Name         *string              // 未出现时为 nil，表示保留已有名称
	Hosts        []string             // 已规范化的附加域名列表
	HasHosts     bool                 // 文件是否显式声明 hosts
	Affiliate    *model.AffiliateRule // nil 且 HasAffiliate 为 true 时表示关闭 AFF
	HasAffiliate bool                 // 文件是否显式声明 affiliate
}

/*
parseMerchants
@Description 严格解析 merchants.json，区分省略字段与显式清空，并校验单条域名及 AFF 格式。
@Create OpenCode 2026-12-29
@Param data []byte 上传的 merchants.json 内容
@Return entries []merchantImportEntry 规范化后的商家声明
@Return err error 格式或字段错误
*/
func parseMerchants(data []byte) ([]merchantImportEntry, error) {
	// 兼容带 BOM 的导出文件，拒绝未知顶层字段、尾随对象和缺失数组。
	decoder := json.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	decoder.DisallowUnknownFields()
	var file struct {
		Merchants json.RawMessage `json:"merchants"` // 保留原文以区分缺失和 null
	}
	if err := decoder.Decode(&file); err != nil {
		return nil, fmt.Errorf("无效的商家配置文件: %w", err)
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("只允许一个 JSON 对象")
	}
	rawMerchants := bytes.TrimSpace(file.Merchants)
	if len(rawMerchants) == 0 || bytes.Equal(rawMerchants, []byte("null")) {
		return nil, fmt.Errorf("必须包含 merchants 数组")
	}
	var rawEntries []json.RawMessage
	if err := json.Unmarshal(rawMerchants, &rawEntries); err != nil {
		return nil, fmt.Errorf("merchants 必须是数组")
	}
	entries := make([]merchantImportEntry, 0, len(rawEntries))
	roots := map[string]int{}
	for index, rawEntry := range rawEntries {
		entry, err := parseMerchantEntry(rawEntry)
		if err != nil {
			return nil, fmt.Errorf("第 %d 个商家: %w", index+1, err)
		}
		// 文件中不同商家不能共享注册域，附加域名也参与检查，避免一次导入出现归属歧义。
		for _, host := range append([]string{entry.Host}, entry.Hosts...) {
			root := model.SiteRoot(host)
			if previous, exists := roots[root]; exists && previous != index {
				return nil, fmt.Errorf("域名 %s 在文件中重复或归属冲突", host)
			}
			roots[root] = index
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

/*
parseMerchantEntry
@Description 解码单条商家对象，记录可选字段是否出现并校验名称、域名和 AFF 规则。
@Create OpenCode 2026-12-29
@Param raw json.RawMessage 单个商家对象的 JSON 原文
@Return entry merchantImportEntry 规范化后的商家声明
@Return err error 字段类型或取值错误
*/
func parseMerchantEntry(raw json.RawMessage) (merchantImportEntry, error) {
	var entry merchantImportEntry
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return entry, fmt.Errorf("必须是 JSON 对象")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return entry, fmt.Errorf("JSON 格式错误: %w", err)
	}
	// 仅允许五个便携字段，避免把后台状态或其他备份格式混入商家导入。
	for field := range fields {
		switch field {
		case "name", "host", "hosts", "affiliate":
		default:
			return entry, fmt.Errorf("未知字段 %q", field)
		}
	}
	rawHost, ok := fields["host"]
	if !ok {
		return entry, fmt.Errorf("缺少官网域名 host")
	}
	host, err := decodeMerchantString(rawHost)
	if err != nil {
		return entry, fmt.Errorf("host %w", err)
	}
	entry.Host = strings.ToLower(strings.TrimSpace(host))
	if !ValidHost(entry.Host) {
		return entry, fmt.Errorf("无效的官网域名 %q", host)
	}
	if rawName, ok := fields["name"]; ok {
		name, err := decodeMerchantString(rawName)
		if err != nil {
			return entry, fmt.Errorf("name %w", err)
		}
		name = strings.TrimSpace(name)
		if name == "" || utf8.RuneCountInString(name) > 160 {
			return entry, fmt.Errorf("name 不能为空且不能超过 160 个字符")
		}
		entry.Name = &name
	}
	if rawHosts, ok := fields["hosts"]; ok {
		hosts, err := decodeMerchantHosts(rawHosts)
		if err != nil {
			return entry, fmt.Errorf("hosts %w", err)
		}
		seen := map[string]bool{entry.Host: true}
		normalized := make([]string, 0, len(hosts))
		for _, rawHost := range hosts {
			host := strings.ToLower(strings.TrimSpace(rawHost))
			if !ValidHost(host) {
				return entry, fmt.Errorf("无效的附加域名 %q", rawHost)
			}
			// 主域名和重复附加域名只保留一次，避免同一授权写入多个位置。
			if seen[host] {
				continue
			}
			seen[host] = true
			normalized = append(normalized, host)
		}
		if len(normalized) > 64 {
			return entry, fmt.Errorf("附加域名不能超过 64 个")
		}
		entry.Hosts, entry.HasHosts = normalized, true
	}
	if rawAffiliate, ok := fields["affiliate"]; ok {
		entry.HasAffiliate = true
		if !bytes.Equal(bytes.TrimSpace(rawAffiliate), []byte("null")) {
			rule, err := parseAffiliateRule(rawAffiliate)
			if err != nil {
				return entry, err
			}
			entry.Affiliate = rule
		}
	}
	return entry, nil
}

/*
decodeMerchantString
@Description 要求 JSON 值是非 null 字符串，避免 null 被标准库静默解码为空串。
@Create OpenCode 2026-12-29
@Param raw json.RawMessage 待解码字段原文
@Return value string 解码后的字符串
@Return err error 类型错误
*/
func decodeMerchantString(raw json.RawMessage) (string, error) {
	var value *string
	if err := json.Unmarshal(raw, &value); err != nil || value == nil {
		return "", fmt.Errorf("必须是字符串")
	}
	return *value, nil
}

/*
decodeMerchantHosts
@Description 解码附加域名字符串数组并拒绝 null 元素和非数组值。
@Create OpenCode 2026-12-29
@Param raw json.RawMessage hosts 字段原文
@Return hosts []string 解码后的域名列表
@Return err error 类型错误
*/
func decodeMerchantHosts(raw json.RawMessage) ([]string, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, fmt.Errorf("必须是字符串数组")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(trimmed, &items); err != nil {
		return nil, fmt.Errorf("必须是字符串数组")
	}
	hosts := make([]string, 0, len(items))
	for _, item := range items {
		host, err := decodeMerchantString(item)
		if err != nil {
			return nil, fmt.Errorf("必须是字符串数组")
		}
		hosts = append(hosts, host)
	}
	return hosts, nil
}

/*
parseAffiliateRule
@Description 校验 AFF 规则对象必须同时提供公开 HTTPS 原链和非空替换说明。
@Create OpenCode 2026-12-29
@Param raw json.RawMessage affiliate 字段原文
@Return rule *model.AffiliateRule 规范化后的推广规则
@Return err error 字段或取值错误
*/
func parseAffiliateRule(raw json.RawMessage) (*model.AffiliateRule, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, fmt.Errorf("affiliate 必须是对象或 null")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &fields); err != nil {
		return nil, fmt.Errorf("affiliate 格式错误: %w", err)
	}
	for field := range fields {
		if field != "url" && field != "rule" {
			return nil, fmt.Errorf("affiliate 包含未知字段 %q", field)
		}
	}
	rawURL, hasURL := fields["url"]
	rawRule, hasRule := fields["rule"]
	if !hasURL || !hasRule {
		return nil, fmt.Errorf("affiliate 必须同时包含 url 和 rule")
	}
	url, err := decodeMerchantString(rawURL)
	if err != nil {
		return nil, fmt.Errorf("affiliate.url %w", err)
	}
	rule, err := decodeMerchantString(rawRule)
	if err != nil {
		return nil, fmt.Errorf("affiliate.rule %w", err)
	}
	url, rule = strings.TrimSpace(url), strings.TrimSpace(rule)
	if _, valid := publicURL(url); !valid || rule == "" || utf8.RuneCountInString(rule) > 4000 {
		return nil, fmt.Errorf("需要有效的 AFF 链接及不超过 4000 个字符的替换说明")
	}
	return &model.AffiliateRule{URL: url, Rule: rule}, nil
}

/*
ImportMerchants
@Description 校验整份 merchants.json 后按官网注册域批量新增或局部更新商家，失败时不修改任何记录。
@Create OpenCode 2026-12-29
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param raw []byte 上传的商家配置字节
@Return err error 校验或保存错误
*/
func ImportMerchants(ctx context.Context, actor int64, raw []byte) error {
	p := scheduled
	if p == nil {
		return ErrStoreUnavailable
	}
	entries, err := parseMerchants(raw)
	if err != nil {
		return &common.InvalidParamError{Message: err.Error()}
	}
	return p.importMerchants(ctx, actor, entries)
}

/*
importMerchants
@Description 在配置锁内匹配已有商家、校验域名归属并一次性保存变更，提交后热替换内存索引。
@Create OpenCode 2026-12-29
@Param ctx context.Context 请求上下文和取消信号
@Param actor int64 已认证的操作人 ID
@Param entries []merchantImportEntry 已解析的商家声明
@Return err error 域名冲突或持久化错误
*/
func (p *Pipeline) importMerchants(ctx context.Context, actor int64, entries []merchantImportEntry) error {
	p.importMu.Lock()
	defer p.importMu.Unlock()
	p.configMu.Lock()
	defer p.configMu.Unlock()
	rows, err := p.store.Vendors(ctx)
	if err != nil {
		return err
	}
	indexByID := make(map[string]int, len(rows))
	hostOwners := make(map[string]string)
	rootOwners := make(map[string]string)
	rootConflicts := make(map[string]bool)
	for index, v := range rows {
		indexByID[v.ID] = index
		for _, host := range vendorProfile(v).Hosts {
			if hostOwners[host] == "" {
				hostOwners[host] = v.ID
			}
			root := model.SiteRoot(host)
			if owner := rootOwners[root]; owner != "" && owner != v.ID {
				rootConflicts[root] = true
			} else {
				rootOwners[root] = v.ID
			}
		}
	}
	// owner 同时检查精确主机和注册域；已有数据中同域多商家时拒绝猜测归属。
	owner := func(host string) (string, bool) {
		exact := hostOwners[host]
		root := model.SiteRoot(host)
		if rootConflicts[root] {
			return "", true
		}
		byRoot := rootOwners[root]
		if exact != "" && byRoot != "" && exact != byRoot {
			return "", true
		}
		if exact == "" {
			exact = byRoot
		}
		return exact, false
	}
	nextRows := slices.Clone(rows)
	changed := make([]model.Vendor, 0, len(entries))
	touched := make(map[string]bool)
	newIDs := make(map[string]bool)
	created, updated := 0, 0
	for _, entry := range entries {
		matched, ambiguous := owner(entry.Host)
		if ambiguous {
			return &common.InvalidParamError{Message: fmt.Sprintf("域名 %s 的商家归属不唯一，无法导入", entry.Host)}
		}
		if matched != "" {
			// 同一已有商家可能被主域名和附加域名重复命中，必须由管理员明确选择一条。
			if touched[matched] {
				return &common.InvalidParamError{Message: fmt.Sprintf("商家 %s 在文件中重复出现", entry.Host)}
			}
			touched[matched] = true
			index, exists := indexByID[matched]
			if !exists {
				return &common.InvalidParamError{Message: fmt.Sprintf("商家 %s 不存在", matched)}
			}
			original := rows[index]
			v := original
			if entry.Name != nil {
				v.Name = *entry.Name
			}
			// 主域名保持不变；声明的主域名属于同站其他子域时作为附加域名记录，避免遗漏管理员确认。
			extras := make([]string, 0, len(entry.Hosts)+1)
			if entry.HasHosts {
				extras = append(extras, entry.Hosts...)
			} else {
				extras = append(extras, v.Hosts...)
			}
			if entry.Host != v.Host && !slices.Contains(extras, entry.Host) {
				extras = append(extras, entry.Host)
			}
			filtered := make([]string, 0, len(extras))
			seen := map[string]bool{v.Host: true}
			for _, host := range extras {
				if seen[host] {
					continue
				}
				hostOwner, conflict := owner(host)
				if conflict || hostOwner != "" && hostOwner != v.ID {
					return &common.InvalidParamError{Message: fmt.Sprintf("域名 %s 已登记给商家 %s", host, firstText(hostOwner, "其他商家"))}
				}
				seen[host] = true
				filtered = append(filtered, host)
			}
			if entry.HasHosts {
				v.Hosts = filtered
			} else if !slices.Equal(v.Hosts, filtered) {
				v.Hosts = filtered
			}
			if entry.HasAffiliate {
				if entry.Affiliate == nil {
					v.Affiliate = nil
				} else {
					rule := *entry.Affiliate
					v.Affiliate = &rule
				}
			}
			v.Manual, v.Managed = true, true
			v.Discovered = slices.DeleteFunc(slices.Clone(v.Discovered), func(host string) bool {
				return host == v.Host || host == entry.Host || slices.Contains(v.Hosts, host)
			})
			if err := vendorProfile(v).validate(); err != nil {
				return &common.InvalidParamError{Message: err.Error()}
			}
			if sameImportedVendor(original, v) {
				continue
			}
			nextRows[index] = v
			changed = append(changed, v)
			updated++
			continue
		}
		if entry.Name == nil {
			return &common.InvalidParamError{Message: fmt.Sprintf("新商家 %s 必须填写 name", entry.Host)}
		}
		id := AutoID(entry.Host)
		if _, exists := indexByID[id]; exists || newIDs[id] {
			return &common.InvalidParamError{Message: fmt.Sprintf("商家 ID 冲突: %s", id)}
		}
		extras := make([]string, 0, len(entry.Hosts))
		for _, host := range entry.Hosts {
			hostOwner, conflict := owner(host)
			if conflict || hostOwner != "" {
				return &common.InvalidParamError{Message: fmt.Sprintf("域名 %s 已登记给商家 %s", host, firstText(hostOwner, "其他商家"))}
			}
			extras = append(extras, host)
		}
		v := model.Vendor{ID: id, Name: *entry.Name, Host: entry.Host, Hosts: extras, Manual: true, Managed: true}
		if entry.HasAffiliate && entry.Affiliate != nil {
			rule := *entry.Affiliate
			v.Affiliate = &rule
		}
		if err := vendorProfile(v).validate(); err != nil {
			return &common.InvalidParamError{Message: err.Error()}
		}
		nextRows = append(nextRows, v)
		newIDs[id] = true
		changed = append(changed, v)
		created++
	}
	if len(changed) == 0 {
		return nil
	}
	// 用完整商家行重建索引，同时校验来源授权域名与本次声明是否冲突。
	runtime, _, err := sourceRegistry(p.sources, nextRows)
	if err != nil {
		return err
	}
	if err := p.store.ImportVendors(ctx, actor, changed, created, updated); err != nil {
		return err
	}
	p.registry = runtime
	return nil
}

/*
sameImportedVendor
@Description 比较导入会修改的字段，使相同内容重复导入不推进版本、不写审计。
@Create OpenCode 2026-12-29
@Param a model.Vendor 导入前的商家
@Param b model.Vendor 导入后的商家
@Return same bool 语义上是否完全一致
*/
func sameImportedVendor(a, b model.Vendor) bool {
	if a.Name != b.Name || a.Host != b.Host || a.Manual != b.Manual || a.Managed != b.Managed ||
		!slices.Equal(a.Hosts, b.Hosts) || !slices.Equal(a.Discovered, b.Discovered) {
		return false
	}
	if a.Affiliate == nil || b.Affiliate == nil {
		return a.Affiliate == b.Affiliate
	}
	return *a.Affiliate == *b.Affiliate
}

/*
ExportMerchants
@Description 导出人工确认或编辑过的商家，字段与导入格式一致且不包含自动发现的未确认商家。
@Create OpenCode 2026-12-29
@Param ctx context.Context 请求上下文和取消信号
@Return file MerchantFile 可重新导入的商家清单
@Return err error 查询错误
*/
func ExportMerchants(ctx context.Context) (MerchantFile, error) {
	p := scheduled
	if p == nil {
		return MerchantFile{}, ErrStoreUnavailable
	}
	p.configMu.RLock()
	defer p.configMu.RUnlock()
	rows, err := p.store.Vendors(ctx)
	if err != nil {
		return MerchantFile{}, err
	}
	file := MerchantFile{Merchants: make([]MerchantConfig, 0)}
	for _, v := range rows {
		if !v.Manual {
			continue
		}
		hosts := make([]string, len(v.Hosts))
		copy(hosts, v.Hosts)
		config := MerchantConfig{Name: v.Name, Host: v.Host, Hosts: hosts}
		if v.Affiliate != nil {
			rule := *v.Affiliate
			config.Affiliate = &rule
		}
		file.Merchants = append(file.Merchants, config)
	}
	slices.SortFunc(file.Merchants, func(a, b MerchantConfig) int { return strings.Compare(a.Host, b.Host) })
	return file, nil
}
