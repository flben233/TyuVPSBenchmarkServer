<script setup>
import { ArrowDown, ArrowUp } from "@element-plus/icons-vue";

const { offers, filters } = defineProps({ offers: Array, filters: Object });
const merchantPath = computed(() => offers[0].merchant_host && `/merchant/${offers[0].merchant_host}`);
const { backendUrl } = useAppConfig();
const expanded = ref(false);
const loading = ref(false);
const failed = ref(false);
const campaigns = ref([]);
const pageSize = 10;
const page = ref(0);
const total = ref(offers[0].merchant_total ?? offers.length);
const visible = computed(() => {
  const rows = page.value ? campaigns.value : offers;
  return expanded.value ? rows : rows.slice(0, 2);
});

async function loadMore() {
  if (loading.value) return;
  loading.value = true;
  failed.value = false;
  try {
    const result = await $fetch(`${backendUrl}/deals`, {
      query: { ...filters, merchant_id: offers[0].merchant_id, page: page.value + 1, page_size: pageSize },
    });
    if (result.code !== 0) throw new Error();
    // 首次展开以完整第一页替换预览，翻页时防止新活动插入造成重复。
    const seen = new Set(campaigns.value.map(item => item.id));
    campaigns.value.push(...result.data.filter(item => !seen.has(item.id)));
    total.value = result.total;
    page.value++;
  } catch {
    failed.value = true;
  } finally {
    loading.value = false;
  }
}

function toggle() {
  expanded.value = !expanded.value;
  if (expanded.value && !page.value && offers[0].merchant_total) loadMore();
}
</script>

<template>
  <el-card class="deal-card" shadow="never">
    <div class="merchant-header">
      <h2>
        <NuxtLink v-if="merchantPath" class="plain-link" :to="merchantPath">{{ offers[0].merchant }}</NuxtLink>
        <template v-else>{{ offers[0].merchant }}</template>
      </h2>
      <span>{{ total }} 个活动</span>
      <NuxtLink v-if="merchantPath && offers[0].report_count" class="content-link" :to="`${merchantPath}#reports`">{{ offers[0].report_count }} 篇实测</NuxtLink>
      <el-button v-if="total > 2" link type="primary" :aria-expanded="expanded" @click="toggle">
        {{ expanded ? "收起" : "展开更多" }}
        <el-icon class="el-icon--right"><ArrowUp v-if="expanded" /><ArrowDown v-else /></el-icon>
      </el-button>
    </div>
    <HomeCampaign v-for="offer in visible" :key="offer.id" :offer="offer" />
    <div v-if="expanded && offers[0].merchant_total && page * pageSize < total" class="merchant-more">
      <el-button link type="primary" :loading="loading" @click="loadMore">
        {{ failed ? "加载失败，点击重试" : "加载更多活动" }}
      </el-button>
    </div>
  </el-card>
</template>

<style scoped>
.deal-card {
  --el-card-padding: 0 16px;
  margin-bottom: 16px;
  overflow-wrap: anywhere;
}
.merchant-header {
  display: flex;
  align-items: center;
  gap: 10px;
  min-height: 44px;
}
h2 {
  margin: 0;
  font-size: 18px;
  font-weight: 600;
}
.merchant-header > span, .merchant-header > a {
  flex-shrink: 0;
  font-size: 13px;
}
.merchant-header > span { color: var(--el-text-color-secondary); }
.merchant-header .el-button { margin-left: auto; }
.merchant-more {
  padding: 8px 0;
  border-top: 1px solid var(--el-border-color-lighter);
  text-align: center;
}
@media (max-width: 768px) {
  .deal-card { --el-card-padding: 0 12px; }
  h2 { font-size: 16px; }
}
</style>
