<script setup>
const route = useRoute();
const router = useRouter();
const tabs = [
  { label: "VPS 优惠", value: "deals" },
  { label: "测试记录", value: "reports" },
];
const activeTab = computed({
  get: () => route.query.tab === "reports" ? "reports" : "deals",
  set: (tab) => router.replace({ query: tab === "reports" ? { tab } : {} }),
});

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

const description = "查看 VPS 优惠活动、实付价格与续费条件，浏览云服务器性能评测、三网回程和流媒体解锁测试记录。";
useSeoMeta({
  title: "Lolicon VPS - VPS 优惠与云服务器评测",
  description,
  ogTitle: "Lolicon VPS - VPS 优惠与云服务器评测",
  ogDescription: description,
  ogType: "website",
});
</script>

<template>
  <div id="index-root">
    <h1 id="home-title">主页</h1>
    <el-segmented v-model="activeTab" :options="tabs" class="home-switcher" aria-label="主页内容" />
    <el-row>
      <el-col :span="17" :xs="24">
        <KeepAlive>
          <HomeDeals v-if="activeTab === 'deals'" />
          <HomeReports v-else />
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
