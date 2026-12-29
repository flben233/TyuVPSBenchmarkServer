<script setup>
const { listReports } = useReport();
const page = defineModel("page");
const pageSize = 10;
const { data, pending: loading, error, refresh } = await listReports(page, pageSize);
if (import.meta.server) checkListing(data.value, page.value, pageSize);
const reports = computed(() => data.value?.code === 0 ? data.value.data : []);
const total = computed(() => data.value?.total ?? 0);
usePageSchema((url, absolute) => reports.value.length
  ? [linkList(absolute, reports.value.map(r => [r.name, `/report/${r.id}`]))] : []);
</script>

<template>
  <div>
    <el-skeleton :rows="5" animated v-if="loading" />
    <el-button v-else-if="error" @click="refresh()">测试记录加载失败，重试</el-button>
    <template v-else>
      <NuxtLink v-for="report in reports" :key="report.id" :to="`/report/${report.id}`" class="plain-link report-link">
        <el-card shadow="never" class="report-item">
          <div class="report-item-header">{{ report.name }}</div>
          <div>创建时间: {{ report.date }}</div>
        </el-card>
      </NuxtLink>
    </template>
    <reactive-pagination
      v-model:current-page="page"
      :disabled="loading"
      :total="total"
      :page-size="pageSize"
      :page-url="n => listPath('/', n, 'reports')"
    />
    <div class="privacy">
      登录意味着您同意我们的
      <el-link href="/privacy.html" target="_blank" type="primary">隐私政策</el-link>
    </div>
  </div>
</template>

<style scoped>
.report-link { display: block; }
.report-item {
  margin-bottom: 16px;
  cursor: pointer;
}
.report-item:hover {
  border-color: var(--el-color-primary);
}
.report-item-header {
  font-weight: 600;
  font-size: 18px;
  margin-bottom: 8px;
}

.privacy {
  font-size: 14px;
  color: #606266;
  align-items: baseline;
  display: flex;
  margin-top: 16px;
}
</style>
