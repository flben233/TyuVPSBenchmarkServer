<script setup>
import { ElMessage } from "element-plus";
import { requestWithAuth } from "~/composables/useAuth.js";

const tasks = ref([]);
const selected = ref("");
const current = computed(() => tasks.value.find(t => t.ID === selected.value));
const unavailable = ref(false);
const health = ref("");
const checking = ref(false);
async function checkTools() {
  checking.value = true;
  const labels = { ready: "正常", unconfigured: "未配置", invalid_config: "配置错误", auth: "认证失败",
    timeout: "连接超时", missing_tool: "工具缺失", unavailable: "不可用" };
  try {
    const res = await requestWithAuth("/admin/deals/mcp-health", "GET");
    if (res?.code !== 0) throw new Error();
    health.value = [["活动查询", "deals"], ["Fetch", "fetch"], ["Playwright", "playwright"]]
      .map(([label, key]) => `${label}：${labels[res.data[key]] ?? labels.unconfigured}`).join(" · ");
  } catch {
    health.value = "任务服务未启用或不可用";
  } finally {
    checking.value = false;
  }
}
const clock = ref(Date.now());
const states = {
  pending: "等待投递", queued: "排队中", running: "执行中", cancelling: "取消中",
  succeeded: "已完成", partial: "部分完成", failed: "失败", timed_out: "超时", cancelled: "已取消",
  applied: "已提交", skipped: "已跳过", validated: "仅校验", stale: "版本已失效", retry: "待重试",
  blocked: "自动重试已暂停",
};
const steps = {
  started: "开始执行", resumed: "从断点恢复", connecting: "连接 MCP", read_file: "读取工作流或上下文",
  model_started: "等待模型响应", model_finished: "模型已响应", model_failed: "模型调用失败", tool_started: "调用工具",
  tool_finished: "工具已返回", tool_failed: "工具失败", waiting_browser: "等待浏览器会话",
  cart_open: "打开独立试券会话", cart_before: "读取用券前快照",
  cart_filled: "读取填券后快照", cart_after: "读取应用后快照",
};
const couponStates = {
  applied: "折扣已核实", expired: "已过期", invalid: "已失效", ineligible: "用户资格不符",
  not_applicable: "套餐不适用", minimum_not_met: "未达到门槛", login_required: "需要登录",
  sold_out: "已售罄", unavailable: "页面或工具不可用", unknown: "证据不足",
};
const reviewStates = {
  valid: "活动有效", invalid: "活动失效", sold_out: "已售罄", inventory: "仅更新库存",
  unknown: "证据不足", transient: "临时故障", budget: "预算耗尽",
};
const label = step => steps[step] || states[step] || step;
function itemSummary(kind, item) {
  if (item.Status === "blocked") return "修正参数后可手动重试";
  if (item.Status === "retry" && item.Summary === "single") return "下次单独投递";
  return kind === "review" ? reviewStates[item.Summary] || item.Summary : item.Summary;
}
const kinds = { discover: "官网发现", extract: "内容提取", review: "活动复查" };
const number = value => value.toLocaleString("zh-CN");
// 每批只用累计用量，避免重复计入时间线；失败和部分完成单独统计。
const usage = computed(() => {
  const groups = new Map();
  let total = 0;
  for (const t of tasks.value) {
    const { input_tokens: input, output_tokens: output } = t.Usage;
    if (!t.Finished || input + output === 0) continue;
    const name = `${kinds[t.Kind] || t.Kind} · ${label(t.State)}`;
    if (!groups.has(name)) groups.set(name, { name, input: 0, output: 0, values: [] });
    const group = groups.get(name);
    group.input += input;
    group.output += output;
    group.values.push(input + output);
    total += input + output;
  }
  const rows = Array.from(groups.values(), ({ name, input, output, values }) => {
    values.sort((a, b) => a - b);
    const n = values.length;
    return { name, n, input, output, p50: values[Math.ceil(n * 0.5) - 1], p95: values[Math.ceil(n * 0.95) - 1], max: values[n - 1] };
  });
  return { total, rows };
});
const date = value => value ? new Date(value).toLocaleString("zh-CN") : "—";
const seconds = (from, to) => Math.max(0, Math.floor(((to ? Date.parse(to) : clock.value) - Date.parse(from)) / 1000));
function status(t) {
  if (t.State === "running") {
    if (seconds(t.Heartbeat || t.Started) > 45) return "心跳失联";
    if (seconds(t.Progress || t.Started) > 120) return "长时间无进展";
  }
  return states[t.State] || t.State;
}

let timer, disposed = false, loading = false;
async function refresh() {
  if (loading) return;
  loading = true;
  clearTimeout(timer);
  try {
    const response = await requestWithAuth("/admin/deals/tasks", "GET");
    if (response?.code !== 0) throw new Error();
    tasks.value = response.data || [];
    unavailable.value = false;
  } catch {
    unavailable.value = true;
  } finally {
    clock.value = Date.now();
    loading = false;
    if (!disposed) timer = setTimeout(refresh, tasks.value.some(t => !t.Finished) ? 3000 : 30000);
  }
}
async function act(action, key) {
  try {
    const res = await requestWithAuth("/admin/deals", "POST", { body: { action, key } });
    if (res?.code !== 0) throw new Error();
    ElMessage.success(action === "cancel" ? "已请求取消" : "已提交失败项");
    await refresh();
  } catch {
    ElMessage.error("操作失败，请检查任务状态和来源配置");
  }
}
onMounted(refresh);
onBeforeUnmount(() => { disposed = true; clearTimeout(timer); });
</script>

<template>
  <el-button @click="refresh">刷新任务</el-button>
  <el-button :loading="checking" @click="checkTools">检查 MCP</el-button>
  <p v-if="health">{{ health }}</p>
  <el-text v-if="unavailable" type="warning">同步失败，正在显示上次结果</el-text>
  <details v-if="usage.rows.length" class="usage">
    <summary>Token 用量 · {{ number(usage.total) }}（最近 {{ tasks.length }} 批中已结束且有用量的任务）</summary>
    <el-table :data="usage.rows" size="small">
      <el-table-column label="类型 / 状态" prop="name" min-width="165" />
      <el-table-column label="批数" prop="n" width="65" />
      <el-table-column v-for="(title, key) in { input: '输入合计', output: '输出合计', p50: '单批 P50', p95: '单批 P95', max: '单批最高' }"
                       :key="key" :label="title" min-width="108" align="right">
        <template #default="{ row }">{{ number(row[key]) }}</template>
      </el-table-column>
    </el-table>
  </details>
  <el-table :data="tasks" row-key="ID" max-height="420" empty-text="暂无 Agent 任务">
    <el-table-column label="来源 / 类型" min-width="175">
      <template #default="{row}">
        {{ row.Source }} · {{ row.Kind }}
        <div>{{ row.Items.length }} 项 · {{ row.Parent ? '重试' : '调度' }}</div>
      </template>
    </el-table-column>
    <el-table-column label="状态 / 最近步骤" min-width="165">
      <template #default="{row}">{{ status(row) }}<div>{{ row.Error || label(row.Events?.at(-1)?.step) }}</div></template>
    </el-table-column>
    <el-table-column label="排队 / 执行" min-width="130">
      <template #default="{row}">{{ seconds(row.CreatedAt, row.Started || row.Finished) }}s / {{ row.Started ? seconds(row.Started, row.Finished) + 's' : '—' }}</template>
    </el-table-column>
    <el-table-column label="推理 / Fetch / 浏览器" min-width="170">
      <template #default="{row}">
        {{ row.Usage.model_calls }} / {{ row.Usage.fetch_calls }} / {{ row.Usage.browser_calls }}
        <div>{{ row.Usage.input_tokens }} 入 · {{ row.Usage.output_tokens }} 出</div>
      </template>
    </el-table-column>
    <el-table-column label="操作" width="155" fixed="right">
      <template #default="{row}">
        <el-button link type="primary" @click="selected=row.ID">时间线</el-button>
        <el-button v-if="!row.Finished && row.State!=='cancelling'" link type="danger" @click="act('cancel', row.ID)">取消</el-button>
        <el-button v-if="row.Finished && row.Items.some(i=>['retry','blocked'].includes(i.Status))" link @click="act('retry',row.ID)">重试失败项</el-button>
      </template>
    </el-table-column>
  </el-table>
  <el-drawer :model-value="!!current" title="任务详情" append-to-body size="min(540px, 96vw)" @close="selected=''">
    <div v-if="current" class="details">
      <strong>{{ current.Source }} · {{ status(current) }}</strong>
      <p>{{ current.ID }} · 版本 {{ current.Version }}</p>
      <p v-if="current.Parent">重试自 {{ current.Parent }}</p>
      <p>最近心跳 {{ date(current.Heartbeat) }}<br>有效进展 {{ date(current.Progress) }}</p>
      <p v-for="i in current.Items" :key="i.ID">
        {{ i.ID }} · {{ label(i.Status) }} · {{ itemSummary(current.Kind, i) }} {{ i.Count ? `${i.Count} 个报价` : '' }}
        <template v-if="i.Evidence?.length"><br>证据：{{ i.Evidence.join('、') }}</template>
        <template v-for="check in i.Coupons" :key="check.OptionID">
          <br>匿名验券 · 套餐 #{{ check.OptionID }} · {{ couponStates[check.Status] || "未核验" }}
          <template v-if="check.Months"> · {{ check.Months }} 个月</template>
          <template v-if="check.Before"> · {{ check.Currency }} {{ check.Before }} → {{ check.After }}</template>
        </template>
      </p>
      <el-timeline>
        <el-timeline-item v-for="e in current.Events" :key="e.seq" :timestamp="date(e.at)">
          {{ label(e.step) }} {{ e.tool }} {{ e.host }} {{ e.error }}
          <span v-if="e.ms">{{ e.ms }} ms</span>
          <span v-if="e.input_tokens">{{ e.input_tokens }} 入 / {{ e.output_tokens }} 出</span>
        </el-timeline-item>
        <el-timeline-item v-if="current.Finished" :timestamp="date(current.Finished)">本地对账完成</el-timeline-item>
      </el-timeline>
    </div>
  </el-drawer>
</template>

<style scoped>
.details { overflow-wrap: anywhere; }
.usage { margin: 12px 0; font-size: 14px; }
.usage summary { cursor: pointer; }
.el-timeline { padding-left: 6px; margin-top: 20px; }
</style>
