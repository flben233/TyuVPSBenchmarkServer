<script setup>
import { ArrowRight } from "@element-plus/icons-vue";

const { offer, sourceLabels } = defineProps({ offer: Object, sourceLabels: Object });
const open = ref(false);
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

// 以首个可用报价的币种和周期为准，避免用月付与年付直接比价。
const priceLabel = computed(() => {
  const priced = offer.options.filter(item => item.price && !["sold_out", "expired"].includes(item.availability));
  if (!priced.length) return "";
  const first = priced[0];
  const comparable = priced.filter(item => item.currency === first.currency && item.billing_months === first.billing_months);
  const best = comparable.reduce((a, b) => Number(a.price) <= Number(b.price) ? a : b);
  const from = comparable.some(item => Number(item.price) > Number(best.price));
  return formatPrice(best.price, best.currency, best.billing_months) + (from ? " 起" : "");
});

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
  <details class="campaign" @toggle="open = $event.target.open">
    <summary class="campaign-summary">
      <div class="campaign-info">
        <div class="campaign-name">
          <span :title="offer.title || offer.plan">{{ offer.title || offer.plan }}</span>
          <el-tag size="small" effect="plain" :type="verificationLabels[offer.verification].type">
            {{ offer.method === "cart" ? "购物车已核验" : verificationLabels[offer.verification].label }}
          </el-tag>
        </div>
        <div class="campaign-meta">
          <time :datetime="offer.first_seen">首次发现 {{ dateFormat.format(new Date(offer.first_seen)) }}</time>
          <span v-if="offer.options.length > 1">{{ offer.options.length }} 款套餐</span>
          <span v-if="offer.coupon && priceLabel">优惠码 <code>{{ offer.coupon }}</code></span>
        </div>
      </div>
      <strong v-if="priceLabel">{{ priceLabel }}</strong>
      <span v-else-if="offer.coupon" class="campaign-coupon">优惠码 <code>{{ offer.coupon }}</code></span>
      <el-icon class="arrow"><ArrowRight /></el-icon>
    </summary>
    <template v-if="open">
      <section v-for="item in offer.options" :key="item.id" class="deal-option">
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
        <span v-if="offer.expires_at" class="deal-meta">截止：{{ dateFormat.format(new Date(offer.expires_at)) }}</span>
        <span v-if="offer.verified_at" class="deal-meta">核验：{{ dateFormat.format(new Date(offer.verified_at)) }}</span>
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
    </template>
  </details>
</template>

<style scoped>
.campaign {
  border-top: 1px solid var(--el-border-color-lighter);
}
.campaign-summary {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 8px 0;
  list-style: none;
}
.campaign-summary::-webkit-details-marker { display: none; }
.campaign-info {
  flex: 1;
  min-width: 0;
}
.campaign-name,
.campaign-meta,
.deal-header,
.deal-links {
  display: flex;
  flex-wrap: wrap;
  gap: 8px 12px;
  align-items: center;
}
.campaign-name {
  flex-wrap: nowrap;
  font-weight: 500;
  gap: 8px;
}
.campaign:not([open]) .campaign-name > span:first-child {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.campaign-meta {
  margin-top: 5px;
  row-gap: 4px;
  font-size: 13px;
  color: var(--el-text-color-secondary);
}
.campaign-coupon {
  max-width: 40%;
  font-size: 14px;
  color: var(--el-text-color-regular);
}
code { font-size: inherit; }
.arrow { color: var(--el-text-color-secondary); }
.campaign[open] .arrow { transform: rotate(90deg); }
.campaign-summary:hover .campaign-name,
.campaign-summary:hover .arrow {
  color: var(--el-color-primary);
}
.deal-option {
  padding: 10px 0;
  border-top: 1px dashed var(--el-border-color-lighter);
}
.campaign > .deal-links {
  margin: 0 0 12px;
}
summary { cursor: pointer; }
.deal-header {
  justify-content: space-between;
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
  .campaign-summary {
    display: grid;
    grid-template-columns: minmax(0, 1fr) fit-content(45%) auto;
    gap: 5px 8px;
  }
  .campaign-info { display: contents; }
  .campaign-name { grid-column: 1 / 3; font-size: 14px; }
  .campaign-meta { grid-row: 2; margin: 0; font-size: 12px; }
  .campaign-summary strong,
  .campaign-coupon {
    grid-area: 2 / 2 / 3 / 4;
    max-width: none;
    text-align: right;
    font-size: 13px;
  }
  .arrow { grid-area: 1 / 3; }
}
</style>
