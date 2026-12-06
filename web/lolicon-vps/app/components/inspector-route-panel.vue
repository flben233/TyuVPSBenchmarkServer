<script setup>
import { formatTimestamp } from "~/utils/inspector";

const props = defineProps({
  routes: { type: Array, default: () => [] },
  loading: { type: Boolean, default: false },
  error: { type: String, default: "" },
});
const emit = defineEmits(["retry"]);
const networks = [
  { value: "telecom", label: "电信" },
  { value: "unicom", label: "联通" },
  { value: "mobile", label: "移动" },
];
const network = ref("telecom");
const routeIndex = ref(0);
const records = computed(() => props.routes
  .filter(({ isp }) => isp === network.value)
  .sort((a, b) => Date.parse(b.lastTime) - Date.parse(a.lastTime)));
const route = computed(() => records.value[routeIndex.value] ?? records.value[0]);

function selectNetwork(value) {
  network.value = value;
  routeIndex.value = 0;
}

function formatASN(asn) {
  const value = String(asn || "").trim();
  return /^\d+$/.test(value) ? `AS${value}` : value || "—";
}
</script>

<template>
  <div class="inspector-route-panel">
    <div class="route-header">
      <h3>回程路径</h3>
      <el-radio-group :model-value="network" aria-label="路由运营商" size="small" @update:model-value="selectNetwork">
        <el-radio-button v-for="item in networks" :key="item.value" :value="item.value">{{ item.label }}</el-radio-button>
      </el-radio-group>
    </div>
    <p v-if="loading" role="status">回程路由加载中…</p>
    <el-alert v-else-if="error" type="error" :title="error" :closable="false">
      <el-button link type="primary" @click="emit('retry')">重试</el-button>
    </el-alert>
    <template v-else-if="route">
      <div class="route-summary">
        <el-select v-model="routeIndex" class="route-select" size="small" aria-label="已观测路径">
          <el-option v-for="(item, index) in records" :key="item.routeHash" :value="index"
            :label="`${index === 0 ? '最新路径' : '历史路径'} · ${formatTimestamp(item.lastTime)}`" />
        </el-select>
        <code v-if="route.target">{{ route.target }}</code>
        <span>首次 {{ formatTimestamp(route.firstTime) }} · 最后 {{ formatTimestamp(route.lastTime) }}</span>
      </div>
      <ol class="hops">
        <li v-for="hop in route.hops" :key="hop.hop">
          <span class="hop-index">{{ hop.hop }}</span>
          <code>{{ hop.ip || "超时" }}</code>
          <code>{{ formatASN(hop.asn) }}</code>
          <span>{{ hop.geo || hop.hostname }}</span>
        </li>
      </ol>
    </template>
    <el-empty v-else :image-size="48" description="暂无回程路由记录" />
  </div>
</template>

<style scoped>
.route-header, .route-summary { display: flex; align-items: center; flex-wrap: wrap; gap: 8px 12px; }
.route-header { justify-content: space-between; }
h3 { margin: 0; font-size: 14px; font-weight: 600; }
.route-summary { margin-top: 8px; padding: 8px; background: var(--el-fill-color-light); border-radius: 6px; font-size: 12px; }
.route-select { width: 240px; max-width: 100%; }
.hops { margin: 8px 0 0; padding: 0; list-style: none; }
.hops li { display: grid; grid-template-columns: 23px minmax(90px, 1fr) minmax(52px, 0.5fr) minmax(0, 2fr); gap: 8px; align-items: center; padding: 7px 0; font-size: 12px; overflow-wrap: anywhere; }
.hops li + li { border-top: 1px solid var(--el-border-color-lighter); }
.hop-index { display: grid; place-items: center; width: 19px; height: 19px; background: var(--el-fill-color-light); border-radius: 4px; }
p { font-size: 13px; }
</style>
