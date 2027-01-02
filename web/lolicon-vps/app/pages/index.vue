<script setup>
const route = useRoute();
const router = useRouter();
const tabs = [
  { label: "VPS 优惠", value: "deals" },
  { label: "测试记录", value: "reports" },
];
const pages = reactive({ deals: 1, reports: 1 });
const currentTab = computed(() => route.query.tab === "reports" ? "reports" : "deals");
watch(() => [currentTab.value, route.query.page], ([tab, value]) => {
  pages[tab] = pageNumber(value) || 1;
}, { immediate: true });
definePageMeta({ validate: route => !!pageNumber(route.query.page) });
const activeTab = computed({
  get: () => currentTab.value,
  set: tab => router.replace(listPath("/", pages[tab], tab)),
});
function changePage(page) {
  router.push(listPath("/", page, currentTab.value));
}

const { getServerStatus } = useMonitor();
const status = ref(null);
async function updateStatus() {
  const server = await getServerStatus();
  if (!server) return;
  status.value = {
    uptime: fmtSecond(server.uptime_seconds),
    cpuUsage: `${server.cpu_usage_percent.toFixed(2)}%`,
    memoryUsage: `${server.memory_usage_percent.toFixed(2)}%`,
    uploadSpeed: `${server.upload_mbps.toFixed(2)} Mbps`,
    downloadSpeed: `${server.download_mbps.toFixed(2)} Mbps`,
  };
}

let intervalId;
onMounted(() => {
  updateStatus();
  intervalId = setInterval(updateStatus, 10000);
});
onUnmounted(() => clearInterval(intervalId));

const title = computed(() => {
  const page = pages[currentTab.value];
  return `Lolicon VPS - ${currentTab.value === "reports"
    ? "VPS 性能实测记录、三网回程线路与流媒体解锁评测"
    : "全球 VPS 优惠码、历史低价与云服务器三网回程实测"}${page > 1 ? ` · 第 ${page} 页` : ""}`;
});
const description = computed(() => currentTab.value === "reports"
  ? "浏览 Lolicon VPS 收录的云服务器性能实测记录，完整覆盖 CPU 跑分、内存与磁盘 I/O 读写速度、电信/联通/移动三网去程与回程路由追踪以及流媒体解锁检测结果。"
  : "按商家聚合追踪全球最新 VPS 优惠活动、公开优惠码、首期实付价格、续费条件与库存补货动态，同步提供同条件历史低价对比与云服务器三网回程性能实测报告。");
useSeoMeta({
  title,
  description,
  ogTitle: title,
  ogDescription: description,
  ogType: "website",
});
</script>

<template>
  <div id="index-root">
    <h1 id="home-title">{{ currentTab === "reports" ? "VPS 性能实测与三网回程记录" : "VPS 优惠活动与云服务器实测" }}</h1>
    <el-segmented v-model="activeTab" :options="tabs" class="home-switcher" aria-label="主页内容">
      <template #default="{ item }">
        <NuxtLink class="plain-link" replace :to="listPath('/', pages[item.value], item.value)">{{ item.label }}</NuxtLink>
      </template>
    </el-segmented>
    <el-row>
      <el-col :span="17" :xs="24">
        <KeepAlive>
          <HomeDeals v-if="activeTab === 'deals'" :page="pages.deals" @update:page="changePage" />
          <HomeReports v-else :page="pages.reports" @update:page="changePage" />
        </KeepAlive>
      </el-col>
      <el-col :span="6" :xs="0" :offset="1">
        <Profile>
          <ClientOnly>
            <div v-if="status">
              <div style="font-weight: 600; color: #303133">服务器状态</div>
              <div class="s-item">
                <div>开机时间</div>
                <div>{{ status.uptime }}</div>
              </div>
              <div class="s-item">
                <div>CPU占用</div>
                <div>{{ status.cpuUsage }}</div>
              </div>
              <div class="s-item">
                <div>内存占用</div>
                <div>{{ status.memoryUsage }}</div>
              </div>
              <div class="s-item">
                <div>上传速度</div>
                <div>{{ status.uploadSpeed }}</div>
              </div>
              <div class="s-item">
                <div>下载速度</div>
                <div>{{ status.downloadSpeed }}</div>
              </div>
            </div>
          </ClientOnly>
        </Profile>
      </el-col>
    </el-row>
  </div>
</template>

<style scoped>
#index-root {
  min-width: 0;
  padding: 16px;
  box-sizing: border-box;
  overflow-y: auto;
}
#home-title {
  font-size: 28px;
  font-weight: 300;
  margin: 0 0 16px;
}
.home-switcher {
  --el-border-radius-base: 6px;
  margin-bottom: 16px;
}
.s-item {
  margin-top: 8px;
  font-size: 14px;
  display: grid;
  grid-template-columns: auto auto;
  justify-content: space-between;
  color: #303133;
}
</style>
