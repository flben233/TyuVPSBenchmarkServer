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
const priceText = dealPrice(deal);
const titleParts = [heading, status || priceText || deal.coupon];
if (heading.length < 24) titleParts.push("VPS 优惠与历史价格");
titleParts.push("Lolicon VPS");
const title = titleParts.filter(Boolean).join(" - ");
const sampleOption = deal.options[0];
const sampleSpec = sampleOption
  ? [sampleOption.plan !== heading && sampleOption.plan, sampleOption.region, sampleOption.configuration].filter(Boolean).join(" / ")
  : "";
const dealOverview = [
  `${deal.merchant} ${heading}`,
  status ? `当前状态：${status}` : (priceText ? `实付起步价 ${priceText}` : ""),
  deal.coupon && `公开优惠码 ${deal.coupon}`,
  `共收录 ${deal.options.length} 款套餐`,
  sampleSpec && `代表配置包含 ${sampleSpec}`,
  deal.conditions,
  "支持查看首期与续费条款、同条件历史最低价走势、库存补货状态及商家实测报告。",
].filter(Boolean).join("，");
const description = dealOverview.slice(0, 160);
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
      <p class="catalog-note">{{ dealOverview }}</p>
      <el-card shadow="never">
        <el-alert v-if="status" type="warning" :closable="false"
          :title="deal.state === 'ended' ? '该活动已结束，以下价格与优惠码仅供历史参考。' : '套餐已售罄，正在追踪补货。'" />
        <HomeCampaign :offer="deal" full />
      </el-card>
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
