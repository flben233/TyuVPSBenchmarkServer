<script>
const METRIC_CONFIG = {
  cpu: { label: "CPU", emptyText: "暂无 CPU 数据" },
  mem: { label: "内存", emptyText: "暂无内存数据" },
  net: { label: "网速", emptyText: "暂无网速数据" },
};
</script>

<script setup>
import VChart from "vue-echarts";
import { use } from "echarts/core";
import { CanvasRenderer } from "echarts/renderers";
import { LineChart } from "echarts/charts";
import { GridComponent, LegendComponent, TooltipComponent } from "echarts/components";
import { formatTimestamp } from "~/utils/inspector";

use([CanvasRenderer, LineChart, GridComponent, LegendComponent, TooltipComponent]);

const props = defineProps({
  points: {
    type: Array,
    default: () => [],
  },
  metric: {
    type: String,
    default: "cpu",
    validator: (value) => Boolean(METRIC_CONFIG[value]),
  },
});

const metricConfig = computed(() => METRIC_CONFIG[props.metric] || METRIC_CONFIG.cpu);
const hasData = computed(() => Array.isArray(props.points) && props.points.length > 0);

const chartOption = computed(() => {
  const isNet = props.metric === "net";
  const xAxisData = props.points.map((point) => formatTimestamp(point.time));
  const singleValues = isNet ? [] : props.points.map((point) => Number(point[props.metric] || 0));
  const uploadValues = props.points.map((point) => Number(point.upload || 0));
  const downloadValues = props.points.map((point) => Number(point.download || 0));
  const chartMax = isNet
    ? Math.max(...uploadValues, ...downloadValues, 0)
    : Math.max(...singleValues, 0);
  const metricLabel = metricConfig.value.label;

  return {
    animation: true,
    grid: {
      top: isNet ? 30 : 8,
      right: 6,
      bottom: 12,
      left: 6,
    },
    tooltip: {
      trigger: "axis",
      formatter: (params) => {
        const dataIndex = Number(params?.[0]?.dataIndex ?? -1);
        const label = xAxisData[dataIndex] || "-";

        if (isNet) {
          const upload = uploadValues[dataIndex];
          const download = downloadValues[dataIndex];
          if (upload === undefined && download === undefined) {
            return `${label}<br/>暂无数据`;
          }

          return `${label}<br/>上行 ${(upload ?? 0).toFixed(1)} Mbps<br/>下行 ${(download ?? 0).toFixed(1)} Mbps`;
        }

        const value = singleValues[dataIndex];
        if (value === undefined) {
          return `${label}<br/>暂无数据`;
        }

        return `${label}<br/>${metricLabel} ${value.toFixed(1)}%`;
      },
    },
    legend: isNet ? {
      top: 0,
      itemWidth: 12,
      textStyle: { color: "#606266" },
    } : undefined,
    xAxis: {
      type: "category",
      boundaryGap: false,
      data: xAxisData,
      axisLabel: {
        color: "#909399",
        fontSize: 11,
        showMaxLabel: false,
      },
      axisLine: {
        lineStyle: { color: "#dcdfe6" },
      },
    },
    yAxis: isNet ? {
      type: "value",
      min: 0,
      max: Math.max(10, Math.ceil(chartMax * 1.15)),
      splitNumber: 3,
      axisLabel: {
        color: "#909399",
        fontSize: 11,
        formatter: "{value} Mbps",
      },
      splitLine: {
        lineStyle: { color: "#ebeef5" },
      },
    } : {
      type: "value",
      min: 0,
      max: 100,
      interval: 25,
      axisLabel: {
        color: "#909399",
        fontSize: 11,
        formatter: "{value}%",
      },
      splitLine: {
        lineStyle: { color: "#ebeef5" },
      },
    },
    series: isNet ? [
      {
        type: "line",
        name: "上行",
        smooth: true,
        showSymbol: false,
        symbolSize: 6,
        itemStyle: { color: "#409eff" },
        lineStyle: { color: "#409eff", width: 2 },
        areaStyle: { color: "rgba(64, 158, 255, 0.15)" },
        data: uploadValues,
      },
      {
        type: "line",
        name: "下行",
        smooth: true,
        showSymbol: false,
        symbolSize: 6,
        itemStyle: { color: "#67c23a" },
        lineStyle: { color: "#67c23a", width: 2 },
        areaStyle: { color: "rgba(103, 194, 58, 0.15)" },
        data: downloadValues,
      },
    ] : [
      {
        type: "line",
        smooth: true,
        showSymbol: false,
        symbolSize: 6,
        lineStyle: { color: "#39c5bb", width: 2 },
        areaStyle: { color: "rgba(57, 197, 187, 0.15)" },
        data: singleValues,
      },
    ],
  };
});
</script>

<template>
  <div class="inspector-chart-panel">
    <div v-if="hasData" class="chart-wrapper">
      <ClientOnly>
        <VChart :option="chartOption" autoresize class="chart" />
      </ClientOnly>
    </div>
    <div v-else class="empty-chart">{{ metricConfig.emptyText }}</div>
  </div>
</template>

<style scoped>
.inspector-chart-panel {
  box-sizing: border-box;
}

.chart-wrapper,
.chart {
  width: 100%;
  height: 120px;
}

.empty-chart {
  min-height: 120px;
  display: flex;
  align-items: center;
  justify-content: center;
  color: #909399;
}
</style>
