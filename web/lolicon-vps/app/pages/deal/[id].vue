<script setup>
definePageMeta({ validate: route => /^[1-9]\d*$/.test(route.params.id) });
const route = useRoute();
const deal = await usePublicPage(`/deals/${route.params.id}`);
const path = `/deal/${deal.id}`;
if (String(deal.id) !== route.params.id) await navigateTo(path, { redirectCode: 301, replace: true });
const merchantPath = deal.merchant_host && `/merchant/${deal.merchant_host}`;
const name = deal.title || deal.plan;
const heading = name.toLowerCase().includes(deal.merchant.toLowerCase()) ? name : `${deal.merchant} · ${name}`;
const status = { stock: "已售罄", ended: "已结束" }[deal.state];
const title = [heading, status || dealPrice(deal) || deal.coupon, "Lolicon VPS"].filter(Boolean).join(" - ");
const description = [heading, status || dealPrice(deal), deal.coupon && `优惠码 ${deal.coupon}`,
  `${deal.options.length} 款套餐`, deal.conditions, "查看首期和续费条款、同条件历史价格及活动来源。"].filter(Boolean).join("，").slice(0, 165);
useSeoMeta({ title, description, ogTitle: title, ogDescription: description, ogType: "website" });
usePageSchema((url, absolute) => {
  const parents = merchantPath ? [[deal.merchant, merchantPath]] : [];
  const entries = [
    breadcrumbs(absolute, [...parents, [heading, path]]),
    { "@type": "WebPage", name: heading, url, description, dateModified: deal.updated_at },
  ];
  return [...entries, ...productSchemas(deal, url)];
});
</script>

<template>
  <main class="catalog-page">
    <div class="catalog-content">
      <nav>
        <NuxtLink class="content-link" to="/">主页</NuxtLink> /
        <NuxtLink v-if="merchantPath" class="content-link" :to="merchantPath">{{ deal.merchant }}</NuxtLink>
        <template v-else>{{ deal.merchant }}</template> / 活动详情
      </nav>
      <h1>{{ heading }}</h1>
      <div class="catalog-meta">
        <span>{{ deal.options.length }} 款套餐</span>
        <NuxtLink v-if="merchantPath && deal.report_count" class="content-link" :to="`${merchantPath}#reports`">
          {{ deal.merchant }} 实测（{{ deal.report_count }}）
        </NuxtLink>
      </div>
      <el-card shadow="never">
        <el-alert v-if="status" type="warning" :closable="false"
          :title="deal.state === 'ended' ? '该活动已结束，以下价格与优惠码仅供历史参考。' : '套餐已售罄，正在追踪补货。'" />
        <HomeCampaign :offer="deal" full />
      </el-card>
      <p v-if="deal.options.some(o => o.affiliate)" class="catalog-note">通过标注为推广的链接购买，本站可能获得佣金。</p>
      <el-card v-if="deal.reports?.length" shadow="never">
        <h2>{{ deal.merchant }} 近期实测</h2>
        <NuxtLink v-for="report in deal.reports" :key="report.id" :to="`/report/${report.id}`" class="plain-link catalog-row">
          <span>{{ report.title }}</span><time>{{ report.time.slice(0, 10) }}</time>
        </NuxtLink>
      </el-card>
      <RelatedDeals v-if="deal.merchant_id" :merchant-id="deal.merchant_id" :exclude="deal.id" />
    </div>
  </main>
</template>
