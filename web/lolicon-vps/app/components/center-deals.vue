<script setup>
import { ElMessage, ElMessageBox } from "element-plus";
import { fetchWithAuth, requestWithAuth } from "~/composables/useAuth.js";

const data = ref({});
const busy = ref(false);
const page = ref(1);
const filter = reactive({ q: "", state: "", source: "" });
const campaigns = ref([]);
const total = ref(0);
const loading = ref(false);
const campaignsURL = "/admin/deals/campaigns";
const form = ref(null);
const sourceFile = ref(null);
const sourcesURL = "/admin/deals/sources";
const merchantFile = ref(null);
const merchantsURL = "/admin/deals/merchants";
const effort = ref("default");
const efforts = {
  default: "跟随部署配置", none: "关闭 (none)", minimal: "最低 (minimal)",
  low: "低 (low)", medium: "中 (medium)", high: "高 (high)", xhigh: "极高 (xhigh)", max: "最高 (max)",
};

async function importSources(event) {
  const file = event.target.files[0];
  event.target.value = "";
  if (!file) return;
  if (file.size > 1024 * 1024) return ElMessage.error("来源文件不能超过 1 MiB");
  try {
    await ElMessageBox.confirm(
      `用 ${file.name} 替换当前 ${data.value.sources?.length || 0} 个来源的配置？未列出的来源将停止采集，历史活动和商家记录会保留。`,
      "导入来源配置", { confirmButtonText: "替换配置", cancelButtonText: "取消" });
  } catch { return; }
  busy.value = true;
  try {
    const body = new FormData();
    body.append("file", file);
    const response = await fetchWithAuth(sourcesURL, { method: "POST", body });
    const result = await response.json();
    if (!response.ok || result.code !== 0) return ElMessage.error(result.message || "来源导入失败");
    ElMessage.success("来源配置已更新");
    await load();
  } catch {
    ElMessage.error("来源导入失败，请检查网络或登录状态");
  } finally {
    busy.value = false;
  }
}

async function exportSources() {
  try {
    const response = await fetchWithAuth(sourcesURL);
    if (!response.ok) throw new Error();
    const link = document.createElement("a");
    link.href = URL.createObjectURL(await response.blob());
    link.download = "sources.json";
    link.click();
    URL.revokeObjectURL(link.href);
  } catch {
    ElMessage.error("来源导出失败");
  }
}

async function importMerchants(event) {
  const file = event.target.files[0];
  event.target.value = "";
  if (!file) return;
  if (file.size > 1024 * 1024) return ElMessage.error("商家文件不能超过 1 MiB");
  try {
    await ElMessageBox.confirm(
      `用 ${file.name} 新增或更新商家配置？文件中已有商家只更新出现的字段，未列出的商家、禁用状态、别名和论坛账号等会保留。`,
      "导入商家配置", { confirmButtonText: "导入商家", cancelButtonText: "取消" });
  } catch { return; }
  busy.value = true;
  try {
    const body = new FormData();
    body.append("file", file);
    const response = await fetchWithAuth(merchantsURL, { method: "POST", body });
    const result = await response.json();
    if (!response.ok || result.code !== 0) return ElMessage.error(result.message || "商家导入失败");
    ElMessage.success("商家配置已更新");
    await load();
  } catch {
    ElMessage.error("商家导入失败，请检查网络或登录状态");
  } finally {
    busy.value = false;
  }
}

async function exportMerchants() {
  try {
    const response = await fetchWithAuth(merchantsURL);
    if (!response.ok) throw new Error();
    const link = document.createElement("a");
    link.href = URL.createObjectURL(await response.blob());
    link.download = "merchants.json";
    link.click();
    URL.revokeObjectURL(link.href);
  } catch {
    ElMessage.error("商家导出失败");
  }
}
const states = {
  active: "在架", hidden: "暂时隐藏", stock: "追踪补货", ended: "已结束",
  stopped: "停止追踪", removed: "人工下架",
};
const date = value => value ? new Date(value).toLocaleString("zh-CN") : "—";
// 快速切换筛选条件时，只允许最近一次请求更新表格。
let sequence = 0;
async function loadCampaigns() {
  const id = ++sequence;
  loading.value = true;
  try {
    const res = await requestWithAuth(campaignsURL, "GET", { query: { ...filter, page: page.value } });
    if (id !== sequence) return;
    if (res?.code !== 0) throw new Error();
    total.value = res.total;
    const last = Math.max(1, Math.ceil(res.total / res.page_size));
    if (page.value > last) {
      page.value = last;
      return;
    }
    campaigns.value = res.data.map(c => ({ ...c, tracking: ["active", "stock", "hidden"].includes(c.State) }));
  } catch {
    if (id !== sequence) return;
    campaigns.value = [];
    total.value = 0;
    ElMessage.error("活动列表加载失败");
  } finally {
    if (id === sequence) loading.value = false;
  }
}
watch(page, loadCampaigns);
watch(filter, (_, __, cleanup) => {
  // 防抖窗口内也不接受旧筛选结果。
  sequence++;
  loading.value = true;
  const timer = setTimeout(() => {
    if (page.value === 1) loadCampaigns();
    else page.value = 1;
  }, 250);
  cleanup(() => clearTimeout(timer));
});
async function expand(row, expanded) {
  if (!expanded.some(c => c.ID === row.ID) || row.detail || row.loading) return;
  row.loading = true;
  try {
    const res = await requestWithAuth(`${campaignsURL}/${row.ID}`, "GET");
    if (res?.code !== 0) throw new Error();
    row.detail = res.data;
  } catch {
    if (campaigns.value.includes(row)) ElMessage.error("活动详情加载失败，请重新展开");
  } finally {
    row.loading = false;
  }
}
async function load() {
  busy.value = true;
  try {
    const [res] = await Promise.all([requestWithAuth("/admin/deals", "GET"), loadCampaigns()]);
    if (res?.code !== 0) throw new Error();
    data.value = res.data;
    effort.value = res.data.reasoning_effort || "default";
  } catch {
    ElMessage.error("优惠管理数据加载失败");
  } finally {
    busy.value = false;
  }
}
const profileLists = { hosts: "已确认的附加域名", aliases: "别名", product_params: "商品参数（按优先级）" };
function editVendor(row) {
  form.value = {
    action: "profile", key: row.ID, merchant: row.Name, host: row.Host,
    hosts: [...(row.Hosts || [])], aliases: [...(row.Aliases || [])],
    product_params: [...(row.ProductParams || [])], public_params: [...(row.PublicParams || [])],
    accounts: JSON.stringify(row.ForumAccounts || {}, null, 2),
    affiliate: row.Affiliate ? { ...row.Affiliate } : null,
  };
}
async function submit(body) {
  if (body.action === "profile") {
    const { accounts, ...profile } = body;
    try { body = { ...profile, forum_accounts: JSON.parse(accounts || "{}") }; }
    catch { return ElMessage.error("论坛账号需要填写有效的 JSON"); }
  }
  if (body.action === "merge") {
    const target = data.value.merchants.find(v => v.ID === body.target);
    if (!target) return ElMessage.error("请选择保留的商家");
    try { await ElMessageBox.confirm(`将 ${body.host} 的域名、活动和价格历史并入 ${target.Name}（${target.Host}），并确认这些域名的归属？此操作不可撤销。`, "合并商家"); }
    catch { return; }
  }
  if (body.action === "remove") {
    try { await ElMessageBox.confirm("下架后将停止追踪，直至手动恢复。", "确认下架"); }
    catch { return; }
  }
  try {
    const res = await requestWithAuth("/admin/deals", "POST", { body });
    if (res?.code !== 0) throw new Error();
    form.value = null;
    ElMessage.success(["collect", "check"].includes(body.action) ? "已加入调度" : "已保存");
    await load();
  } catch {
    ElMessage.error("操作失败，请检查输入或活动状态");
  }
}
onMounted(load);
</script>

<template>
  <div v-loading="busy">
    <el-form inline @submit.prevent>
      <el-form-item><el-input v-model="filter.q" maxlength="120" clearable placeholder="商家或活动" /></el-form-item>
      <el-form-item>
        <el-select v-model="filter.state" clearable placeholder="状态" style="width:140px">
          <el-option v-for="(name, id) in states" :key="id" :label="name" :value="id" />
        </el-select>
      </el-form-item>
      <el-form-item>
        <el-select v-model="filter.source" clearable placeholder="来源" style="width:140px">
          <el-option v-for="(name, id) in {website:'官网',community:'网友',merchant_forum:'商家',email:'邮件',telegram:'Telegram',manual:'手动'}" :key="id" :label="name" :value="id" />
        </el-select>
      </el-form-item>
      <el-button type="primary" @click="form = {action:'create'}">新增活动</el-button>
      <el-button @click="load">刷新</el-button>
    </el-form>
    <el-table v-loading="loading" :data="campaigns" @expand-change="expand">
      <el-table-column type="expand">
        <template #default="{row}">
          <p>{{ row.Reason || '暂无复查结论' }} · 上次检查 {{ date(row.Checked) }} · 下次 {{ row.tracking ? date(row.NextCheck) : '—' }}</p>
          <p v-if="row.loading">正在加载证据和价格历史…</p>
          <p v-for="(s, i) in row.detail?.sources" :key="i">{{ s.name }} · {{ s.url }} · {{ s.quote }}</p>
          <p v-for="(path, i) in row.detail?.paths" :key="`path-${i}`">访问路径：{{ path.join(" → ") }}</p>
          <p v-for="o in row.detail?.options" :key="o.id">{{ o.plan }} {{ o.region }} · {{ o.conditions }}
            <span v-for="h in o.history" :key="h.at"> · {{ date(h.at) }} {{ h.price }} {{ o.currency }}</span>
          </p>
        </template>
      </el-table-column>
      <el-table-column prop="Merchant" label="商家" min-width="120" />
      <el-table-column prop="Title" label="活动" min-width="180" />
      <el-table-column label="状态" width="110"><template #default="{row}">{{ states[row.State] }}</template></el-table-column>
      <el-table-column label="操作" width="190">
        <template #default="{row}">
          <el-button link type="primary" @click="form={action:'edit',id:row.ID,title:row.Title}">纠错</el-button>
          <el-button v-if="row.tracking" link @click="submit({action:'check',id:row.ID})">复查</el-button>
          <el-button link :type="row.tracking?'danger':'primary'" @click="submit({action:row.tracking?'remove':'restore',id:row.ID})">{{ row.tracking?'下架':'恢复' }}</el-button>
        </template>
      </el-table-column>
    </el-table>
    <el-pagination v-model:current-page="page" :total="total" layout="prev,pager,next" />
    <el-collapse>
      <el-collapse-item title="Agent 任务与执行时间线">
        <el-form inline @submit.prevent="submit({ action: 'reasoning', key: effort })">
          <el-form-item label="模型思考强度">
            <el-select v-model="effort" style="width: 180px">
              <el-option v-for="(label, key) in efforts" :key="key" :label="label" :value="key" />
            </el-select>
          </el-form-item>
          <el-form-item>
            <el-button type="primary" native-type="submit" :disabled="effort === data.reasoning_effort">保存</el-button>
          </el-form-item>
          <el-text type="info">仅对新任务和手动重试生效。可用档位取决于模型。</el-text>
        </el-form>
        <center-deals-tasks />
      </el-collapse-item>
      <el-collapse-item title="商家注册表">
        <input ref="merchantFile" type="file" accept=".json,application/json" hidden @change="importMerchants" />
        <el-button @click="form={action:'register'}">新增商家</el-button>
        <el-button type="primary" @click="merchantFile.click()">上传 merchants.json</el-button>
        <el-button @click="exportMerchants">导出商家</el-button>
        <el-table :data="data.merchants" row-key="ID">
          <el-table-column prop="Name" label="名称" />
          <el-table-column label="主域名 / 关联来源" min-width="160"><template #default="{row}">
            {{ row.Host }}<br>{{ row.Sources?.join("、") || (row.Manual ? "人工确认" : "自动发现，未确认") }}
          </template></el-table-column>
          <el-table-column label="活动 / 库存追踪"><template #default="{row}">
            {{ row.Tracking }} / {{ row.Stock }}
          </template></el-table-column>
          <el-table-column label="管理" width="260"><template #default="{row}">
            <span v-if="row.Manual">人工</span>
            <el-button v-else link type="primary" @click="submit({action:'promote',key:row.ID})">确认并保留</el-button>
            <el-button link @click="editVendor(row)">资料与 AFF</el-button>
            <el-button link :disabled="row.Disabled" @click="form={action:'merge',key:row.ID,host:row.Host}">合并</el-button>
            <el-button link @click="submit({action:'vendor',key:row.ID,disabled:!row.Disabled})">{{ row.Disabled?'启用':'停用' }}</el-button>
          </template></el-table-column>
        </el-table>
      </el-collapse-item>
      <el-collapse-item title="来源与采集状态">
        <input ref="sourceFile" type="file" accept=".json,application/json" hidden @change="importSources" />
        <el-button type="primary" @click="sourceFile.click()">上传 sources.json</el-button>
        <el-button @click="exportSources">导出配置</el-button>
        <p v-if="data.enabled === false">自动调度已关闭。设置 DEALS_ENABLED=1 后启用采集与复查。</p>
        <p v-else-if="!data.sources?.length">请上传包含 sources 数组的 JSON 文件。系统会自动登记商家。</p>
        <el-table :data="data.sources">
          <el-table-column label="源 / 版本" min-width="190"><template #default="{row}">{{ row.id }} · {{ row.version }}</template></el-table-column>
          <el-table-column label="采集 / 发现" min-width="175"><template #default="{row}">{{ date(row.state.LastSuccess) }}<br>{{ date(row.state.LastDiscovery) }}</template></el-table-column>
          <el-table-column label="待处理 / 连续失败" min-width="165"><template #default="{row}">
            {{ row.pending }} / {{ row.state.Failures }}
            <div v-if="row.state.Problem"><el-text type="warning">{{ row.state.Problem }}</el-text></div>
          </template></el-table-column>
          <el-table-column label="提取 / 复查" min-width="158"><template #default="{row}">
            {{ row.state.ExtractCalls }} / {{ row.state.ReviewCalls }}
            <br>失败 {{ row.state.ModelErrors }} · {{ row.state.Tokens }} token
          </template></el-table-column>
          <el-table-column label="操作" width="140"><template #default="{row}">
            <el-button link :disabled="row.state.Disabled" @click="submit({action:'collect',key:row.id})">采集</el-button>
            <el-button link @click="submit({action:'source',key:row.id,disabled:!row.state.Disabled})">{{ row.state.Disabled?'启用':'停用' }}</el-button>
          </template></el-table-column>
        </el-table>
      </el-collapse-item>
      <el-collapse-item title="操作记录">
        <p v-for="entry in data.audit" :key="entry.ID">{{ date(entry.CreatedAt) }} · {{ entry.Actor }} · {{ entry.Action }} · {{ entry.Target }} · {{ entry.Detail }}</p>
      </el-collapse-item>
    </el-collapse>
    <el-drawer :model-value="!!form" title="优惠管理" size="min(420px, 95vw)" @close="form=null">
      <el-form v-if="form" label-position="top" @submit.prevent="submit(form)">
        <template v-if="form.action==='register'">
          <el-form-item label="商家"><el-input v-model="form.merchant" /></el-form-item>
          <el-form-item label="官网域名"><el-input v-model="form.host" placeholder="example.com" /></el-form-item>
        </template>
        <template v-else-if="form.action==='profile'">
          <p>保存后将确认 {{ form.host }} 的归属并永久保留商家。</p>
          <el-form-item label="商家名称"><el-input v-model="form.merchant" /></el-form-item>
          <el-form-item v-for="(label, key) in profileLists" :key="key" :label="label">
            <el-select v-model="form[key]" multiple filterable allow-create default-first-option placeholder="输入后按回车">
              <template v-if="key==='hosts'">
                <el-option v-for="host in data.merchants.find(v=>v.ID===form.key)?.Discovered" :key="host" :label="`${host}（待确认）`" :value="host" />
              </template>
            </el-select>
          </el-form-item>
          <el-form-item label="已确认的论坛账号，例如 {&quot;let&quot;:[&quot;Vendor&quot;]}">
            <el-input type="textarea" v-model="form.accounts" autosize />
          </el-form-item>
          <el-form-item label="启用 AFF"><el-switch :model-value="!!form.affiliate" @change="enabled=>form.affiliate=enabled?{}:null" /></el-form-item>
          <template v-if="form.affiliate">
            <el-form-item label="原始 AFF 链接">
              <el-input v-model="form.affiliate.url" placeholder="https://…" />
            </el-form-item>
            <el-form-item label="替换规则">
              <el-input v-model="form.affiliate.rule" type="textarea" :rows="3" maxlength="4000" placeholder="例如：把推广链接中的 aff 参数加入商品链接，保留原套餐、地区和账期。" />
              <small>AI 在下次上新时生成推广链接。修改规则后，旧链接先回退到商品直链。</small>
            </el-form-item>
          </template>
        </template>
        <template v-else-if="form.action==='merge'">
          <el-form-item :label="`将 ${form.host} 合并到`">
            <el-select v-model="form.target" filterable>
              <el-option v-for="v in data.merchants.filter(v=>!v.Disabled && v.ID!==form.key)" :key="v.ID" :label="`${v.Name} · ${v.Host}`" :value="v.ID" />
            </el-select>
          </el-form-item>
        </template>
        <template v-else>
          <template v-if="form.action==='create'">
            <el-form-item label="商家"><el-select v-model="form.key"><el-option v-for="v in data.merchants" :key="v.ID" :label="v.Name" :value="v.ID" /></el-select></el-form-item>
            <el-form-item label="活动链接"><el-input v-model="form.url" /></el-form-item>
            <el-form-item label="优惠码"><el-input v-model="form.coupon" /></el-form-item>
          </template>
          <el-form-item label="活动标题"><el-input v-model="form.title" /></el-form-item>
          <el-form-item label="统一适用条件（留空不修改）"><el-input v-model="form.conditions" type="textarea" /></el-form-item>
        </template>
        <el-button type="primary" native-type="submit">保存</el-button>
      </el-form>
    </el-drawer>
  </div>
</template>

<style scoped>
p { padding: 0 12px; overflow-wrap: anywhere; }
.el-pagination { margin: 16px 0; }
</style>
