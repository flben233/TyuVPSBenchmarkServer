<script setup>
import {
  Clock,
  Connection,
  DataBoard,
  Filter,
  PieChart,
  TrendCharts,
} from "@element-plus/icons-vue";

const props = defineProps({
  stats: {
    type: Object,
    default: () => ({
      hostCountText: "0 / 0",
      onlineCountText: "0 台",
      totalTrafficText: "0 MB",
      storageUsageText: "0%",
      storageUsageDetail: "0 B / 0 B",
      averageCpuText: "0.0%",
      averageMemoryText: "0.0%",
    }),
  },
  range: {
    type: Array,
    default: () => [],
  },
  rangeMode: {
    type: String,
    default: "absolute",
  },
  relativeRange: {
    type: Number,
    default: 24 * 60 * 60 * 1000,
  },
  relativeRangeOptions: {
    type: Array,
    default: () => [],
  },
  interval: {
    type: String,
    default: "1h",
  },
  intervalOptions: {
    type: Array,
    default: () => [],
  },
  tags: {
    type: Array,
    default: () => [],
  },
  selectedTags: {
    type: Array,
    default: () => [],
  },
  monitorType: { type: String, default: "all" },
  agentStatus: { type: String, default: "all" },
  loading: {
    type: Boolean,
    default: false,
  },
});

const emit = defineEmits([
  "update:range",
  "update:rangeMode",
  "update:relativeRange",
  "update:interval",
  "update:selectedTags",
  "update:monitorType",
  "update:agentStatus",
  "apply",
  "reset",
  "preset",
]);

const rangeModel = computed({
  get: () => props.range,
  set: (value) => emit("update:range", value),
});

const intervalModel = computed({
  get: () => props.interval,
  set: (value) => emit("update:interval", value),
});

const rangeModeModel = computed({
  get: () => props.rangeMode,
  set: (value) => emit("update:rangeMode", value),
});

const relativeRangeModel = computed({
  get: () => props.relativeRange,
  set: (value) => emit("update:relativeRange", value),
});

const selectedTagsModel = computed({
  get: () => props.selectedTags,
  set: (value) => emit("update:selectedTags", value),
});

const overviewItems = computed(() => [
  {
    icon: Connection,
    label: "在线主机",
    value: props.stats.onlineCountText,
    detail: `当前展示 ${props.stats.hostCountText}`,
  },
  {
    icon: PieChart,
    label: "总流量",
    value: props.stats.totalTrafficText,
    detail: "累计入站 + 出站",
  },
  {
    icon: DataBoard,
    label: "总内存占比",
    value: props.stats.storageUsageText,
    detail: props.stats.storageUsageDetail,
  },
  {
    icon: TrendCharts,
    label: "平均 CPU",
    value: props.stats.averageCpuText,
    detail: `平均内存 ${props.stats.averageMemoryText}`,
  },
]);
</script>

<template>
  <div class="inspector-sidebar">
    <el-card shadow="never" class="sidebar-card">


      <div class="overview-list">
        <div v-for="item in overviewItems" :key="item.label" class="overview-item">
          <div class="overview-icon">
            <el-icon><component :is="item.icon" /></el-icon>
          </div>
          <div class="overview-content">
            <div class="overview-label">{{ item.label }}</div>
            <div class="overview-value">{{ item.value }}</div>
            <div class="overview-detail">{{ item.detail }}</div>
          </div>
        </div>
      </div>
    </el-card>

    <el-card shadow="never" class="sidebar-card">
      <div class="section-title">
        <el-icon><Clock /></el-icon>
        <span>时间范围</span>
      </div>

      <div class="preset-row">
        <el-button link @click="emit('preset', '6h')">6 小时</el-button>
        <el-button link @click="emit('preset', '24h')">24 小时</el-button>
        <el-button link @click="emit('preset', '7d')">7 天</el-button>
        <el-button link @click="emit('preset', '15d')">15 天</el-button>
        <el-button link @click="emit('preset', '30d')">30 天</el-button>
      </div>

      <el-form label-position="top">
        <el-form-item label="时间类型">
          <el-radio-group v-model="rangeModeModel">
            <el-radio-button label="absolute">绝对时间</el-radio-button>
            <el-radio-button label="relative">相对时间</el-radio-button>
          </el-radio-group>
        </el-form-item>

        <el-form-item v-if="rangeModeModel === 'relative'" label="过去时间段">
          <el-select v-model="relativeRangeModel" class="full-width">
            <el-option
              v-for="option in relativeRangeOptions"
              :key="option.value"
              :label="option.label"
              :value="option.value"
            />
          </el-select>
        </el-form-item>

        <el-form-item v-else label="查询时间段">
          <el-date-picker
            v-model="rangeModel"
            type="datetimerange"
            unlink-panels
            range-separator="至"
            start-placeholder="开始时间"
            end-placeholder="结束时间"
            format="YYYY-MM-DD HH:mm"
            class="full-width"
            :disabled="rangeModeModel === 'relative'"
          />
        </el-form-item>

        <el-form-item label="时间粒度">
          <el-select v-model="intervalModel" class="full-width">
            <el-option
              v-for="option in intervalOptions"
              :key="option.value"
              :label="option.label"
              :value="option.value"
            />
          </el-select>
        </el-form-item>
      </el-form>

      <div class="action-row">
        <el-button link @click="emit('reset')">重置</el-button>
        <el-button link type="primary" :loading="loading" @click="emit('apply')">应用</el-button>
      </div>
    </el-card>

    <el-card shadow="never" class="sidebar-card">
      <div class="section-title">
        <el-icon><Filter /></el-icon>
        <span>筛选</span>
      </div>

      <el-form label-position="top">
        <el-form-item label="标签">
          <el-select v-model="selectedTagsModel" multiple clearable collapse-tags collapse-tags-tooltip
            placeholder="选择需要显示的标签" no-data-text="当前没有可用标签" class="full-width">
            <el-option v-for="tag in tags" :key="tag" :label="tag" :value="tag" />
          </el-select>
        </el-form-item>
        <el-form-item label="监控类型">
          <el-select :model-value="monitorType" class="full-width" @update:model-value="emit('update:monitorType', $event)">
            <el-option label="全部" value="all" />
            <el-option label="Ping" value="ping" />
            <el-option label="TCPing" value="tcp" />
            <el-option label="HTTPing" value="http" />
          </el-select>
        </el-form-item>
        <el-form-item label="Agent 状态" class="last-filter">
          <el-select :model-value="agentStatus" class="full-width" @update:model-value="emit('update:agentStatus', $event)">
            <el-option label="全部" value="all" />
            <el-option label="已连接" value="connected" />
            <el-option label="未连接" value="disconnected" />
          </el-select>
        </el-form-item>
      </el-form>
    </el-card>
  </div>
</template>

<style scoped>
.inspector-sidebar {
  display: grid;
  gap: 16px;
  position: sticky;
  top: 16px;
}

.sidebar-card {
  border-radius: 6px;
  background: rgba(255, 255, 255, 0.72);
  border: var(--border);
  backdrop-filter: blur(6px);
}

.section-title {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 14px;
  font-size: 15px;
  font-weight: 600;
  color: #303133;
}

.overview-list {
  display: grid;
  gap: 12px;
  grid-template-columns: repeat(2, 1fr);
}

.overview-item {
  display: flex;
  padding: 12px 0;
}

.overview-icon {
  width: 34px;
  height: 34px;
  display: flex;
  align-items: center;
  justify-content: center;
  border-radius: 6px;
  background: rgba(57, 197, 187, 0.12);
  color: #39c5bb;
  font-size: 18px;
}

.overview-content {
  min-width: 0;
  margin-left: 8px;
}

.overview-label {
  color: #909399;
  font-size: 12px;
  margin-bottom: 4px;
}

.overview-value {
  color: #303133;
  font-size: 18px;
  font-weight: 600;
  line-height: 1.2;
}

.overview-detail {
  margin-top: 4px;
  color: #606266;
  font-size: 12px;
}

.preset-row {
  display: flex;
  flex-wrap: wrap;
  gap: 6px;
  margin-bottom: 8px;
}

.preset-row :deep(.el-button) {
  margin-left: 0;
  padding: 2px 0;
}

.full-width {
  width: 100%;
}

.action-row {
  display: flex;
  justify-content: flex-end;
  gap: 8px;
}

.last-filter {
  margin-bottom: 0;
}

@media screen and (max-width: 1024px) {
  .inspector-sidebar {
    position: static;
  }
}
</style>
