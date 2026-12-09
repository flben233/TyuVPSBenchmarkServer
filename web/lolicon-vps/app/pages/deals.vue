<script setup>
useHead({
  title: "VPS 优惠 - Lolicon VPS",
  meta: [{ name: "description", content: "来自商家官网、论坛和官方频道的 VPS 优惠，包含实付价格、续费条件和原文来源。" }],
});

const { backendUrl } = useAppConfig();
const page = ref(1);
const pageSize = 10;
const filters = reactive({ q: "", region: "", billing_months: "", source: "" });
const applied = ref({});
const query = computed(() => ({ ...applied.value, page: page.value, page_size: pageSize }));
const { data, error, status, refresh } = await useFetch(`${backendUrl}/deals`, { query });
const loading = computed(() => status.value === "pending");
const offers = computed(() => data.value?.data ?? []);

const sourceLabels = {
  website: "官网",
  telegram: "官方 Telegram",
  merchant_forum: "商家发布",
  community: "网友分享",
};
const billingPeriods = [
  [1, "月付"], [3, "季付"], [6, "半年付"], [12, "年付"],
  [24, "两年付"], [36, "三年付"], [0, "一次性"],
];
const verificationLabels = {
  verified: { label: "已核验", type: "success" },
  stale: { label: "待复核", type: "warning" },
  unverified: { label: "未核验", type: "info" },
};
const dateFormat = new Intl.DateTimeFormat("zh-CN", {
  dateStyle: "medium",
  timeStyle: "short",
  timeZone: "Asia/Shanghai",
});

function applyFilters() {
  page.value = 1;
  applied.value = Object.fromEntries(
    Object.entries({ ...filters, q: filters.q.trim(), region: filters.region.trim() })
      .filter(([, value]) => value !== "" && value != null),
  );
}

function formatPrice(amount, currency, months) {
  const symbol = { USD: "$", CNY: "¥", EUR: "€", GBP: "£" }[currency];
  const price = symbol ? `${symbol}${amount}` : `${amount} ${currency}`;
  const period = { 0: "一次", 1: "月", 3: "季", 6: "半年", 12: "年", 24: "两年", 36: "三年" }[months];
  if (months == null) return price;
  return `${price} / ${period ?? `${months} 个月`}`;
}
</script>

<template>
  <div id="deals-root">
    <h1 id="deals-title">VPS 优惠</h1>
    <el-form class="deals-filters" @submit.prevent="applyFilters">
      <el-input v-model="filters.q" aria-label="搜索商家或套餐" placeholder="搜索商家或套餐" clearable />
      <el-input v-model="filters.region" aria-label="机房" placeholder="机房" clearable />
      <el-select v-model="filters.billing_months" aria-label="付款周期" placeholder="付款周期" clearable>
        <el-option v-for="[months, label] in billingPeriods" :key="months" :value="months" :label="label" />
      </el-select>
      <el-select v-model="filters.source" aria-label="来源" placeholder="来源" clearable>
        <el-option v-for="(label, source) in sourceLabels" :key="source" :value="source" :label="label" />
      </el-select>
      <el-button native-type="submit" type="primary">筛选</el-button>
    </el-form>

    <el-skeleton v-if="loading" :rows="5" animated />
    <div v-else-if="error || (data && data.code !== 0)" class="deals-error">
      <el-alert title="优惠加载失败" type="error" :closable="false" />
      <el-button @click="refresh()">重试</el-button>
    </div>
    <el-empty v-else-if="offers.length === 0" description="暂无符合条件的 VPS 优惠" />
    <template v-else>
      <el-card v-for="offer in offers" :key="offer.id" class="deal-card" shadow="never">
        <div class="deal-header">
          <div class="deal-name">{{ offer.merchant }} · {{ offer.plan }}</div>
          <strong>{{ formatPrice(offer.price, offer.currency, offer.billing_months) }}</strong>
        </div>
        <div v-if="offer.region || offer.configuration" class="deal-spec">
          {{ [offer.region, offer.configuration].filter(Boolean).join(" · ") }}
        </div>
        <div class="deal-meta">
          续费：{{ offer.renewal_price ? formatPrice(offer.renewal_price, offer.renewal_currency || offer.currency, offer.renewal_months) : "未注明" }}
          <span v-if="offer.coupon"> · 优惠码：<code>{{ offer.coupon }}</code></span>
          <span v-if="offer.expires_at"> · 截止：{{ dateFormat.format(new Date(offer.expires_at)) }}</span>
        </div>
        <div v-if="offer.conditions" class="deal-meta">{{ offer.conditions }}</div>
        <div class="deal-links">
          <el-tag size="small" effect="plain" :type="verificationLabels[offer.verification].type">
            {{ verificationLabels[offer.verification].label }}
          </el-tag>
          <span v-if="offer.verified_at" class="deal-meta">
            核验：{{ dateFormat.format(new Date(offer.verified_at)) }}
          </span>
          <el-link
            v-for="source in offer.sources"
            :key="`${source.kind}-${source.url}`"
            :href="source.url"
            :title="source.quote"
            target="_blank"
            rel="noopener"
          >
            {{ sourceLabels[source.kind] }} · {{ source.name }}
          </el-link>
          <el-link
            v-if="offer.purchase_url"
            :href="offer.purchase_url"
            :rel="offer.affiliate ? 'sponsored noopener' : 'noopener'"
            target="_blank"
            type="primary"
          >
            {{ offer.affiliate ? "前往商家（推广链接）" : "前往商家" }}
          </el-link>
        </div>
      </el-card>
    </template>
    <reactive-pagination
      v-if="data?.total > pageSize"
      v-model:current-page="page"
      :disabled="loading"
      :total="data.total"
      :page-size="pageSize"
    />
  </div>
</template>

<style scoped>
#deals-root {
  min-width: 0;
  padding: 16px;
  box-sizing: border-box;
  overflow-y: auto;
}
#deals-title {
  font-size: 28px;
  font-weight: 300;
  margin: 0 0 16px;
}
.deals-filters,
.deal-header,
.deal-links,
.deals-error {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 12px;
  align-items: center;
}
.deals-filters,
.deal-card {
  margin-bottom: 16px;
}
.deals-filters :is(.el-input, .el-select) {
  flex: 0 1 180px;
  min-width: 120px;
}
.deal-card {
  overflow-wrap: anywhere;
}
.deal-header {
  justify-content: space-between;
}
.deal-name {
  font-size: 18px;
  font-weight: 600;
}
.deal-spec,
.deal-meta,
.deal-links {
  margin-top: 8px;
}
.deal-meta {
  font-size: 14px;
  color: var(--el-text-color-secondary);
}
.deal-links .deal-meta {
  margin-top: 0;
}
@media (max-width: 768px) {
  .deals-filters :is(.el-input, .el-select) {
    flex: 1 1 40%;
  }
}
</style>
