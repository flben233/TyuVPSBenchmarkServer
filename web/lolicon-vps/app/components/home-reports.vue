<script setup>
const { listReports } = useReport();
const page = useState("indexPage", () => 1);
const pageSize = 10;
const { data, pending: loading } = listReports(page, pageSize);
const reports = computed(() => data.value?.code === 0 ? data.value.data : []);
const total = computed(() => data.value?.total ?? 0);
</script>

<template>
  <div>
    <el-skeleton :rows="5" animated v-if="loading" />
    <el-card
      v-if="!loading"
      shadow="never"
      class="report-item"
      v-for="report in reports"
      :key="report.id"
      @click="navigateTo(`/report/${report.id}`)"
    >
      <div class="report-item-header">{{ report.name }}</div>
      <div>创建时间: {{ report.date }}</div>
    </el-card>
    <reactive-pagination
      v-model:current-page="page"
      :disabled="loading"
      :total="total"
      :page-size="pageSize"
    />
    <div class="privacy">
      登录意味着您同意我们的
      <el-link href="/privacy.html" target="_blank" type="primary">隐私政策</el-link>
    </div>
  </div>
</template>

<style scoped>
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
