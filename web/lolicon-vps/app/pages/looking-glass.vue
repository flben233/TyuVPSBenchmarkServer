<script setup>
useHead({
  title: '全球 VPS Looking Glass 节点列表与在线测速入口 - Lolicon VPS',
  meta: [
    { name: 'description', content: '汇总全球各大 VPS 与云服务器商家的官方 Looking Glass 测试节点入口，支持在线 Ping 延迟检测、BGP 路由查询、三网去程/回程 Traceroute 路由追踪与下载测速，选购海外服务器前先测链路质量。' },
    { name: 'keywords', content: 'Looking Glass,LG,VPS测速节点,路由追踪,网络测试,Ping测试,网络诊断,traceroute,BGP,三网回程' },
    { property: 'og:title', content: '全球 VPS Looking Glass 节点列表与在线测速入口 - Lolicon VPS' },
    { property: 'og:description', content: '汇总全球各大 VPS 与云服务器商家的官方 Looking Glass 测试节点入口，支持在线 Ping、Traceroute 路由追踪与下载测速。' },
    { property: 'og:type', content: 'website' }
  ]
});

const lgFaqs = [
  {
    q: '什么是 VPS Looking Glass（LG）？',
    a: 'Looking Glass 是服务器机房或 VPS 服务商提供的公开网络诊断页面，无需购买机器即可直接从目标机房发起 Ping、Traceroute、MTR 和 BGP 路由表查询，并下载测试文件评估带宽质量。',
  },
  {
    q: '购买海外 VPS 前应该重点看哪些 Looking Glass 指标？',
    a: '建议优先在晚高峰（20:00–23:00）通过 Looking Glass 向本地电信、联通、移动 IP 发起 MTR 或 Traceroute，观察回程是否走 CN2 GIA、CUII 9929 或 CMIN2 等优化线路，同时确认丢包率与抖动情况。',
  },
  {
    q: 'Looking Glass 的下载测速和实际使用体验一致吗？',
    a: '单线程下载测速和晚高峰 MTR 丢包率最接近日常 SSH、建站与代理体验；多线程测速通常只反映机房出口峰值带宽，建议结合本站实测报告综合判断。',
  },
];

const lgData = ref([]);
const { listPublicLookingGlass } = useLookingGlass();
const resp = await listPublicLookingGlass();
if (resp.data.value && resp.data.value.code === 0) {
  lgData.value = resp.data.value.data;
}
</script>

<template>
  <div id="lg-root">
    <h1 id="lg-title"> Looking Glass 列表 </h1>
    <el-empty v-if="lgData.length === 0" description="暂无 Looking Glass 数据" />
    <el-card class="lg-item" v-for="item in lgData" :key="item.id" shadow="never">
      <div class="lg-item-header">
        {{ item.server_name }}
      </div>
        <el-link :href="item.test_url" target="_blank" type="primary" class="lg-item-url">
        {{ item.test_url }}
      </el-link>
      <div class="lg-item-uploader">
        上传者: {{ item.uploader_name }}
      </div>
    </el-card>
    <ToolGuide
      title="Looking Glass 使用说明与常见问题"
      intro="本页收录由社区与站长整理的全球 VPS 机房 Looking Glass 测试入口，方便在下单前实时验证目标机房到国内电信、联通、移动及海外节点的延迟、路由走向与带宽表现。"
      :faqs="lgFaqs"
    />
  </div>
</template>

<style scoped>
  #lg-root {
    padding: 16px;
    box-sizing: border-box;
    height: 100%;
    overflow-y: auto;
  }
  #lg-title {
    font-size: 28px;
    font-weight: 300;
    margin-bottom: 16px;
    margin-top: -3px;
    font-family: Noto Sans SC, sans-serif;
  }
  .lg-item {
    margin-bottom: 16px;
  }
  .lg-item-header {
    font-weight: 600;
    font-size: 18px;
    margin-bottom: 8px;
  }
  .lg-item-url {
    margin-bottom: 2px;
    font-size: 16px;
  }
  .lg-item-uploader {
    font-size: 14px;
    color: #909399;
  }
</style>
