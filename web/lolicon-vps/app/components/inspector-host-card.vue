<script setup>
import { ArrowDown, ArrowUp, Delete, EditPen } from "@element-plus/icons-vue";
import {
  formatBytes,
  formatNetworkSpeed,
  formatPercent,
  formatTrafficAmount,
  formatUptime, generateIdStar, generateIpStar,
  getLatestPingValue,
} from "~/utils/inspector";

const props = defineProps({
  host: {
    type: Object,
    required: true,
  },
  readOnly: {
    type: Boolean,
    default: false,
  },
  interval: { type: String, required: true },
});

const emit = defineEmits(["edit", "delete"]);

const expanded = ref(false);
const showId = ref(false)
const showIp = ref(false)
const activeTab = ref("overview");
const activeCharts = reactive({ cpu: true, mem: true, net: true });
const monitorTypeLabelMap = {
  ping: "Ping",
  tcp: "TCPing",
  http: "HTTPing",
};
const isAgentActive = computed(() => Number(props.host.uptimeSeconds) > 0);
const hasResourceHistory = computed(() => isAgentActive.value || props.host.status?.length > 0);
const hasReturnMonitoring = computed(() => isAgentActive.value || props.host.returnPing?.length > 0);
const tabs = computed(() => [
  { value: "overview", label: "概览" },
  ...(hasResourceHistory.value ? [{ value: "resources", label: "资源趋势" }] : []),
  ...(hasReturnMonitoring.value ? [{ value: "return", label: "三网回程" }] : []),
]);
const isOnline = computed(() => props.host.latestPing > 0);
const latestPingText = computed(() => getLatestPingValue(props.host.ping, props.host.latestPing));
const monitorTypeLabel = computed(() => monitorTypeLabelMap[props.host.monitorType] || "Ping");
const packetLossRateText = computed(() => {
  return formatPercent(props.host.loss * 100);
});

const compactMetrics = computed(() => {
  if (!isAgentActive.value) {
    return [{ label: "延迟", value: latestPingText.value }];
  }

  return [
    { label: "延迟", value: latestPingText.value },
    { label: "CPU", value: formatPercent(props.host.cpuUsagePercent), metric: "cpu", toggleable: true },
    { label: "内存", value: formatPercent(props.host.memoryUsagePercent), metric: "mem", toggleable: true },
    {
      label: "网速",
      value: `↑ ${formatNetworkSpeed(props.host.uploadMbps)} / ↓ ${formatNetworkSpeed(props.host.downloadMbps)}`,
      metric: "net",
      toggleable: true,
    },
  ];
});

const statusPanelTitles = {
  cpu: "CPU 使用率趋势",
  mem: "内存使用率趋势",
  net: "网速趋势",
};
const activeStatusMetrics = computed(() => {
  return ["cpu", "mem", "net"].filter((metric) => activeCharts[metric]);
});

function onMetricChipClick(item, event) {
  if (!expanded.value) {
    return;
  }

  event.stopPropagation();
  if (!item.toggleable) {
    activeTab.value = "overview";
    return;
  }

  if (activeTab.value !== "resources") {
    for (const metric of Object.keys(activeCharts)) {
      activeCharts[metric] = metric === item.metric;
    }
    activeTab.value = "resources";
    return;
  }

  activeCharts[item.metric] = !activeCharts[item.metric];
}

const { getHostRoutes } = useInspector();
const hostRoutes = ref([]);
const routesLoading = ref(false);
const routesError = ref("");
watch(tabs, (options) => {
  if (!options.some((option) => option.value === activeTab.value)) {
    activeTab.value = "overview";
  }
});

watch([expanded, activeTab], ([open, tab]) => {
  if (open && tab === "return" && !props.readOnly) fetchHostRoutes();
});

async function fetchHostRoutes() {
  if (!props.host.id || routesLoading.value) {
    return;
  }

  routesLoading.value = true;
  const result = await getHostRoutes(props.host.id);
  routesLoading.value = false;

  if (result.success) {
    hostRoutes.value = result.data || [];
    routesError.value = "";
  } else {
    routesError.value = result.message || "获取回程路由失败";
  }
}

const detailItems = computed(() => {
  let items = [];
  if (!props.readOnly) {
    if (showIp.value) {
      items.push({
        label: "目标地址",
        value: props.host.target || "-",
        onHover: () => showIp.value = true,
        onLeave: () => showIp.value = false
      });
    } else {
      items.push({
        label: "目标地址",
        value: generateIpStar(props.host.target || "-"),
        onHover: () => showIp.value = true,
        onLeave: () => showIp.value = false
      });
    }
  }
  if (isAgentActive.value) {
    items.push(
        { label: "系统信息", value: props.host.system || "未知系统" },
        { label: "运行时间", value: formatUptime(props.host.uptimeSeconds) }
    )
  }
  items.push({ label: "丢包率", value: packetLossRateText.value })

  if (props.host.monthlyTrafficLimit > 0) {
    const used = formatTrafficAmount(props.host.trafficUsage);
    const limit = formatTrafficAmount(props.host.monthlyTrafficLimit);
    items.push({ label: "结算周期已用", value: `${used} / ${limit}` });
  } else if (props.host.trafficUsage > 0 && props.host.trafficSettlementDay > 0) {
    items.push({ label: "结算周期已用", value: formatTrafficAmount(props.host.trafficUsage) });
  }

  return items;
});
</script>

<template>
  <el-card shadow="never" class="inspector-host-card" :class="{ collapsed: !expanded }" @click="expanded = true">
    <div class="compact-row" @click.stop="expanded = !expanded">
      <div class="host-identity">
        <span class="status-dot" :class="{ online: isOnline }"></span>
        <div class="host-text">
          <div class="host-name">{{ host.name }}</div>
        </div>
      </div>

      <div class="compact-metrics">
        <component
          v-for="item in compactMetrics"
          :key="item.label"
          :is="expanded ? 'button' : 'div'"
          :type="expanded ? 'button' : undefined"
          class="metric-chip"
          :class="{ toggleable: expanded, active: expanded && activeTab === 'resources' && activeCharts[item.metric] }"
          :aria-pressed="expanded && item.toggleable ? activeTab === 'resources' && activeCharts[item.metric] : undefined"
          @click="onMetricChipClick(item, $event)"
        >
          <span class="metric-label">{{ item.label }}</span>
          <span class="metric-value">{{ item.value }}</span>
        </component>
      </div>

      <el-icon class="expand-indicator">
        <component :is="expanded ? ArrowUp : ArrowDown" />
      </el-icon>
    </div>

    <transition name="expand-fade">
      <div v-if="expanded" class="expanded-content">
        <div class="expanded-header">
          <div class="tag-row">
            <el-tag size="small" effect="dark" @mouseenter="showId = true" @mouseleave="showId = false" v-if="!readOnly">ID {{ showId ? host.id : generateIdStar(host.id) }}</el-tag>
            <el-tag size="small" :type="host.notify ? 'warning' : 'info'" effect="dark" v-if="!readOnly">
              {{ host.notify ? "通知已开启" : "通知未开启" }}
            </el-tag>
            <el-tag size="small" type="success" effect="dark">{{ monitorTypeLabel }}</el-tag>
            <el-tag v-if="host.trafficSettlementDay > 0" size="small" type="warning" effect="dark">每月{{ host.trafficSettlementDay }}日结算</el-tag>
            <el-tag size="small" type="info" effect="dark">
              {{ host.lastUpdate ? `上次上报 ${formatUptime((Date.now() - new Date(host.lastUpdate).getTime()) / 1000)} 前` : "未上报" }}
            </el-tag>
            <el-tag v-for="tag in host.tags" :key="tag" size="small" effect="dark">{{ tag }}</el-tag>
          </div>

          <div v-if="!readOnly" class="header-actions">
            <el-button link :icon="EditPen" @click.stop="emit('edit', host)">编辑</el-button>
            <el-button link type="danger" :icon="Delete" @click.stop="emit('delete', host)">删除</el-button>
          </div>
        </div>

        <el-segmented v-if="tabs.length > 1" v-model="activeTab" :options="tabs" class="detail-switcher" aria-label="主机详情" />
        <template v-if="activeTab === 'overview'">
          <div class="detail-grid" :class="{ single: !isAgentActive }">
            <div class="detail-panel">
              <div class="panel-title">基础信息</div>
              <div v-for="item in detailItems" :key="item.label" class="detail-item" @mouseenter="item.onHover" @mouseleave="item.onLeave">
                <span class="detail-label">{{ item.label }}</span>
                <span class="detail-value">{{ item.value }}</span>
              </div>
            </div>

            <div class="detail-panel" v-if="isAgentActive">
              <div class="panel-title">资源状态</div>
              <div class="progress-title">CPU 使用率</div>
              <el-progress :stroke-width="18" :text-inside="true" :percentage="Number(host.cpuUsagePercent.toFixed(1))" />
              <div class="spacer"></div>
              <div class="progress-title">
                内存使用率 {{ `(${formatBytes(host.memoryUsedBytes)} / ${formatBytes(host.memoryTotalBytes)})` }}
              </div>
              <el-progress :stroke-width="18" :text-inside="true" :percentage="Number(host.memoryUsagePercent.toFixed(1))" />
              <div class="spacer"></div>
              <div class="traffic-values">
                <span>上传 {{ host.uploadMbps.toFixed(2) }} Mbps</span>
                <span>下载 {{ host.downloadMbps.toFixed(2) }} Mbps</span>
              </div>
            </div>
          </div>

          <div class="chart-grid" :class="{ single: !isAgentActive }">
            <InspectorTrafficChart v-if="isAgentActive" :sent="host.sent" :recv="host.recv" />
            <div class="detail-panel ping-panel">
              <div class="panel-title">{{ monitorTypeLabel }} 趋势</div>
              <InspectorPingChart :points="host.ping" />
            </div>
          </div>
        </template>

        <template v-else-if="activeTab === 'resources'">
          <div v-if="activeStatusMetrics.length" class="detail-grid">
            <div v-for="metric in activeStatusMetrics" :key="metric" class="detail-panel status-panel" :class="{ wide: metric === 'net' }">
              <div class="panel-title">{{ statusPanelTitles[metric] }}</div>
              <InspectorStatusChart :points="host.status" :metric="metric" />
            </div>
          </div>
          <el-empty v-else description="选择 CPU、内存或网速，查看历史趋势" />
        </template>

        <div v-else class="return-panels">
          <div class="detail-panel">
            <InspectorReturnPingChart :points="host.returnPing" :interval="interval" :read-only="readOnly" />
          </div>
          <InspectorRoutePanel v-if="!readOnly" class="detail-panel" :routes="hostRoutes" :loading="routesLoading"
            :error="routesError" @retry="fetchHostRoutes" />
        </div>
      </div>
    </transition>
  </el-card>
</template>

<style scoped>
.inspector-host-card.collapsed {
  cursor: pointer;
}

button.metric-chip {
  font: inherit;
  text-align: left;
}

.inspector-host-card {
  border-radius: 6px;
  background: rgba(255, 255, 255, 0.72);
  border: var(--border);
  backdrop-filter: blur(6px);
}

.compact-row {
  display: flex;
  flex-wrap: wrap;
  gap: 12px;
  align-items: center;
  cursor: pointer;
}

.host-identity {
  min-width: 0;
  display: flex;
  align-items: center;
  gap: 12px;
  flex: 1 1 260px;
}

.status-dot {
  width: 10px;
  height: 10px;
  border-radius: 999px;
  background: rgba(144, 147, 153, 0.55);
  box-shadow: 0 0 0 4px rgba(144, 147, 153, 0.14);
  flex: none;
}

.status-dot.online {
  background: #67c23a;
  box-shadow: 0 0 0 4px rgba(103, 194, 58, 0.18);
}

.host-text {
  min-width: 0;
}

.host-name {
  font-size: 18px;
  font-weight: 600;
  color: #303133;
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}

.compact-metrics {
  display: flex;
  flex: 999 1 0;
  flex-wrap: wrap;
  align-items: stretch;
  justify-content: flex-end;
  gap: 10px;
  min-width: 0;
}

.metric-chip {
  min-width: 96px;
  max-width: 100%;
  padding: 10px 12px;
  border-radius: 6px;
  background: rgba(255, 255, 255, 0.72);
  border: var(--border);
  display: flex;
  flex: 1 1 96px;
  flex-direction: column;
  gap: 4px;
}

.metric-chip.toggleable {
  cursor: pointer;
  transition: border-color 0.2s ease, background 0.2s ease;
}

.metric-chip.active {
  border-color: #39c5bb;
  background: rgba(57, 197, 187, 0.08);
}

.metric-label,
.detail-label,
.progress-title {
  color: #909399;
  font-size: 12px;
}

.metric-value {
  color: var(--el-text-color-regular);
  font-size: 13px;
  font-weight: 600;
  line-height: 1.3;
  word-break: break-word;
}

.expand-indicator {
  color: #909399;
  font-size: 18px;
  flex: none;
  margin-left: auto;
}

.expanded-content {
  padding-top: 16px;
  margin-top: 16px;
  border-top: 1px solid rgba(255, 255, 255, 0.48);
}

.expanded-header {
  display: flex;
  justify-content: space-between;
  align-items: center;
  gap: 12px;
  margin-bottom: 12px;
}

.tag-row {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.header-actions {
  display: flex;
  align-items: center;
  gap: 4px;
}

.detail-grid,
.chart-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 12px;
}

.detail-grid.single,
.chart-grid.single {
  grid-template-columns: 1fr;
}

.chart-grid {
  margin-top: 12px;
}

.detail-switcher {
  --el-border-radius-base: 6px;
  margin-bottom: 12px;
}

.return-panels { display: grid; gap: 12px; }
.status-panel.wide { grid-column: 1 / -1; }

.detail-panel {
  background: rgba(255, 255, 255, 0.75);
  border: var(--border);
  border-radius: 6px;
  padding: 12px;
  box-sizing: border-box;
}

.panel-title {
  color: #303133;
  font-size: 14px;
  font-weight: 600;
  margin-bottom: 12px;
}

.detail-item {
  display: flex;
  align-items: baseline;
  justify-content: space-between;
  margin-bottom: 8px;
}

.detail-item:last-child {
  margin-bottom: 0;
}

.detail-value {
  color: #303133;
  font-size: 14px;
  text-align: right;
  word-break: break-word;
}

.spacer {
  height: 8px;
}

.traffic-values {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  color: var(--el-text-color-regular);
  font-size: 14px;
}

.ping-panel :deep(.chart-wrapper),
.ping-panel :deep(.chart) {
  height: 180px;
}

.status-panel :deep(.chart-wrapper),
.status-panel :deep(.chart) {
  height: 180px;
}

@media screen and (max-width: 900px) {
  .compact-row,
  .expanded-header {
    flex-direction: column;
    align-items: stretch;
  }

  .detail-grid,
  .chart-grid {
    grid-template-columns: 1fr;
  }

  .compact-metrics,
  .header-actions {
    width: 100%;
    justify-content: stretch;
  }

  .metric-chip {
    min-width: 0;
  }

  .expand-indicator {
    margin-left: 0;
    align-self: flex-end;
  }

  .host-identity {
    flex: none;
  }
}

.expand-fade-enter-active,
.expand-fade-leave-active {
  transition: opacity 0.2s ease, transform 0.2s ease;
}

.expand-fade-enter-from,
.expand-fade-leave-to {
  opacity: 0;
  transform: translateY(-4px);
}
</style>
