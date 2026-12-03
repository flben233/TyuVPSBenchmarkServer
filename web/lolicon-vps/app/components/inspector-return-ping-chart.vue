<script setup>
import VChart from "vue-echarts";
import { use } from "echarts/core";
import { LineChart, ScatterChart } from "echarts/charts";
import { GridComponent, TooltipComponent } from "echarts/components";
import { CanvasRenderer } from "echarts/renderers";
import { formatTimestamp, parseIntervalToMs } from "~/utils/inspector";

use([CanvasRenderer, LineChart, ScatterChart, GridComponent, TooltipComponent]);

const props = defineProps({
  points: { type: Array, default: () => [] },
  interval: { type: String, required: true },
  readOnly: { type: Boolean, default: false },
});

const networks = [
  { id: "telecom", name: "中国电信", color: "#409eff" },
  { id: "unicom", name: "中国联通", color: "#b88230" },
  { id: "mobile", name: "中国移动", color: "#39c5bb" },
];

const series = computed(() => {
  const step = parseIntervalToMs(props.interval);
  return networks.flatMap(({ id, name, color }) => {
    const targets = new Map();
    for (const point of props.points) {
      if (point.isp !== id) continue;
      const time = Date.parse(point.time);
      if (!Number.isFinite(time)) continue;
      if (!targets.has(point.target)) targets.set(point.target, []);
      targets.get(point.target).push([time, point.rtt_ms, point.sent, point.received]);
    }
    return [...targets.entries()].flatMap(([target, data]) => {
      const line = [];
      const loss = [];
      const label = props.readOnly || !target ? name : `${name} · ${target}`;
      for (const point of data.sort((a, b) => a[0] - b[0])) {
        const [time, rtt, sent, received] = point;
        const previous = line.at(-1);
        if (previous && time - previous[0] > step) {
          line.push([(previous[0] + time) / 2, null]);
        }
        line.push(point);
        if (rtt == null && sent > 0 && received === 0) {
          loss.push([time, 0, sent, received]);
        }
      }
      return [
        { type: "line", name: label, data: line, itemStyle: { color }, symbol: "circle", symbolSize: 4, connectNulls: false },
        { type: "scatter", name: label, data: loss, itemStyle: { color }, symbol: "emptyCircle", symbolSize: 8, z: 3 },
      ];
    });
  });
});

const option = computed(() => ({
  animation: false,
  grid: { left: 58, right: 20, top: 15, bottom: 28 },
  xAxis: { type: "time", axisLabel: { color: "#909399", fontSize: 11, hideOverlap: true } },
  yAxis: {
    type: "value",
    min: 0,
    minInterval: 1,
    splitNumber: 4,
    axisLabel: { formatter: "{value} ms", color: "#909399", fontSize: 11 },
    splitLine: { lineStyle: { color: "#ebeef5" } },
  },
  tooltip: {
    trigger: "axis",
    confine: true,
    renderMode: "richText",
    formatter(items) {
      const samples = items.filter(({ value }) => value?.[1] != null && value[2] > 0);
      if (!samples.length) return "暂无数据";
      return [
        formatTimestamp(new Date(samples[0].value[0]).toISOString()),
        ...samples.map(({ seriesName, seriesType, value: [, rtt, sent, received] }) => {
          const latency = seriesType === "scatter" ? "全丢包" : `${rtt.toFixed(1)} ms`;
          const loss = ((sent - received) * 100 / sent).toFixed(1);
          return `${seriesName}：${latency} · 丢包 ${loss}% (${sent - received}/${sent})`;
        }),
      ].join("\n");
    },
  },
  series: series.value,
}));
</script>

<template>
  <div class="return-chart">
    <div class="chart-header">
      <h3>回程延迟趋势</h3>
      <div class="legend">
        <span v-for="network in networks" :key="network.id"><i :style="{ backgroundColor: network.color }"></i>{{ network.name }}</span>
        <span><i class="loss"></i>全丢包</span>
      </div>
    </div>
    <ClientOnly v-if="series.length"><VChart :option="option" autoresize class="chart" /></ClientOnly>
    <el-empty v-else :image-size="48" description="暂无回程延迟数据" />
  </div>
</template>

<style scoped>
.chart-header { display: flex; justify-content: space-between; align-items: center; flex-wrap: wrap; gap: 8px; }
h3 { margin: 0; font-size: 14px; font-weight: 600; }
.legend, .legend span { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.legend { gap: 6px 10px; color: var(--el-text-color-secondary); font-size: 12px; }
.legend i { width: 7px; height: 7px; border-radius: 50%; }
.legend .loss { box-sizing: border-box; border: 1px solid currentColor; }
.chart { width: 100%; height: 180px; }
</style>
