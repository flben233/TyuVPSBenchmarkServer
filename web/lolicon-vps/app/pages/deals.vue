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
  email: "官方邮件",
  manual: "站长发布",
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
  if (!amount) return "";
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
          <div class="deal-name">{{ offer.merchant }} · {{ offer.title || offer.plan }}</div>
          <el-tag size="small" effect="plain" :type="verificationLabels[offer.verification].type">
            {{ offer.method === "cart" ? "购物车已核验" : verificationLabels[offer.verification].label }}
          </el-tag>
        </div>
        <section v-for="item in offer.options || [offer]" :key="item.id" class="deal-option">
          <div class="deal-header">
            <span>{{ [item.plan !== offer.title && item.plan, item.region, item.configuration].filter(Boolean).join(" · ") }}</span>
            <strong v-if="item.price">{{ formatPrice(item.price, item.currency, item.billing_months) }}</strong>
          </div>
          <div v-if="item.conditions" class="deal-spec">{{ item.conditions }}</div>
          <div class="deal-links">
            <span v-if="item.coupon">优惠码：<code>{{ item.coupon }}</code></span>
            <span v-if="item.renewal_price" class="deal-meta">续费：{{ formatPrice(item.renewal_price, item.renewal_currency || item.currency, item.renewal_months) }}</span>
            <el-tag v-if="item.availability === 'sold_out'" type="warning" size="small">售罄 · 追踪补货中</el-tag>
            <el-link v-else-if="item.purchase_url" :href="item.purchase_url" target="_blank" type="primary"
              :rel="item.affiliate ? 'sponsored noopener' : 'noopener'">
              {{ item.affiliate ? "前往商家（推广链接）" : "前往商家" }}
            </el-link>
          </div>
          <details v-if="item.history?.length > 1" class="deal-meta">
            <summary>历史最低 {{ formatPrice(Math.min(...item.history.map(p => Number(p.price))), item.currency, item.billing_months) }} · 查看价格变化</summary>
            <div v-for="point in item.history" :key="`${point.campaign_id}-${point.at}`">
              {{ dateFormat.format(new Date(point.at)) }} · {{ formatPrice(point.price, item.currency, item.billing_months) }}
              <span v-if="point.renewal"> · 续费 {{ formatPrice(point.renewal, item.renewal_currency || item.currency, item.renewal_months) }}</span>
            </div>
          </details>
        </section>
        <div class="deal-links">
          <span v-if="offer.first_seen" class="deal-meta">首次发现：{{ dateFormat.format(new Date(offer.first_seen)) }}</span>
          <span v-if="offer.expires_at" class="deal-meta">截止：{{ dateFormat.format(new Date(offer.expires_at)) }}</span>
          <span v-if="offer.verified_at" class="deal-meta">
            核验：{{ dateFormat.format(new Date(offer.verified_at)) }}
          </span>
          <template v-for="(source, i) in offer.sources" :key="i">
            <el-link v-if="source.url" :href="source.url" :title="source.quote" target="_blank" rel="noopener">
              {{ sourceLabels[source.kind] }} · {{ source.name }}
            </el-link>
            <details v-else class="deal-meta">
              <summary>{{ sourceLabels[source.kind] }} · {{ source.name }} · {{ dateFormat.format(new Date(source.seen_at)) }}</summary>
              {{ source.quote }}
            </details>
          </template>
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
.deal-option {
  padding: 12px 0;
  border-bottom: 1px solid var(--el-border-color-lighter);
}
summary { cursor: pointer; }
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
