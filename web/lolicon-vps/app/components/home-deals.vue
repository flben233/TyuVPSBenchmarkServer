<script setup>
const { backendUrl } = useAppConfig();
const page = defineModel("page");
const pageSize = 10;
const filters = reactive({ q: "", region: "", billing_months: "", source: "" });
const applied = ref({});
const query = computed(() => ({ ...applied.value, group_by: "merchant", page: page.value, page_size: pageSize }));
const { data, error, status, refresh } = await useFetch(`${backendUrl}/deals`, { query });
if (import.meta.server) checkListing(data.value, page.value, pageSize);
usePageSchema((url, absolute) => {
  const rows = data.value?.data || [];
  return rows.length ? [linkList(absolute, rows.map(d => [d.title || d.plan, `/deal/${d.id}`]))] : [];
});
const loading = computed(() => status.value === "pending");
const merchants = computed(() => {
  const groups = new Map();
  for (const offer of data.value?.data ?? []) {
    const id = offer.merchant_id || offer.merchant;
    if (!groups.has(id)) groups.set(id, []);
    groups.get(id).push(offer);
  }
  return groups;
});

const billingPeriods = [
  [1, "月付"], [3, "季付"], [6, "半年付"], [12, "年付"],
  [24, "两年付"], [36, "三年付"], [0, "一次性"],
];

function applyFilters() {
  page.value = 1;
  applied.value = Object.fromEntries(
    Object.entries({ ...filters, q: filters.q.trim(), region: filters.region.trim() })
      .filter(([, value]) => value !== "" && value != null),
  );
}
</script>

<template>
  <div>
    <el-form class="deals-filters" @submit.prevent="applyFilters">
      <el-input v-model="filters.q" aria-label="搜索商家或套餐" placeholder="搜索商家或套餐" clearable />
      <el-input v-model="filters.region" aria-label="机房" placeholder="机房" clearable />
      <el-select v-model="filters.billing_months" aria-label="付款周期" placeholder="付款周期" clearable>
        <el-option v-for="[months, label] in billingPeriods" :key="months" :value="months" :label="label" />
      </el-select>
      <el-select v-model="filters.source" aria-label="来源" placeholder="来源" clearable>
        <el-option v-for="(label, source) in dealSources" :key="source" :value="source" :label="label" />
      </el-select>
      <el-button native-type="submit" type="primary">筛选</el-button>
    </el-form>

    <el-skeleton v-if="loading" :rows="5" animated />
    <div v-else-if="error || (data && data.code !== 0)" class="deals-error">
      <el-alert title="优惠加载失败" type="error" :closable="false" />
      <el-button @click="refresh()">重试</el-button>
    </div>
    <el-empty v-else-if="!merchants.size" description="暂无符合条件的 VPS 优惠" />
    <template v-else>
      <HomeMerchantCard
        v-for="[id, offers] in merchants"
        :key="id"
        :offers="offers"
        :filters="applied"
      />
    </template>
    <reactive-pagination
      v-if="data?.total > pageSize"
      v-model:current-page="page"
      :disabled="loading"
      :total="data.total"
      :page-size="pageSize"
      :page-url="Object.keys(applied).length ? undefined : n => listPath('/', n)"
    />
  </div>
</template>

<style scoped>
.deals-filters,
.deals-error {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 12px;
  align-items: center;
}
.deals-filters {
  margin-bottom: 16px;
}
.deals-filters :is(.el-input, .el-select) {
  flex: 1 1 120px;
  min-width: 120px;
}
@media (max-width: 768px) {
  .deals-filters :is(.el-input, .el-select) {
    flex: 1 1 40%;
  }
}
</style>
