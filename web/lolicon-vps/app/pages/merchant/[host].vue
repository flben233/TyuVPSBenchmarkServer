<script setup>
definePageMeta({
  key: route => `${route.path}:${route.query.page || 1}`,
  validate: route => /^[a-z0-9][a-z0-9.-]*$/i.test(route.params.host) && !!pageNumber(route.query.page),
});
const route = useRoute();
const page = pageNumber(route.query.page);
const { merchant, reports, deals, total } = await usePublicPage(`/deals/merchants/${route.params.host}`, { page });
const path = `/merchant/${merchant.host}`;
const pageUrl = n => listPath(path, n);
if (route.params.host !== merchant.host) await navigateTo(pageUrl(page), { redirectCode: 301, replace: true });

const activeCount = deals.filter(d => d.state === "active").length;
const stockCount = deals.filter(d => d.state === "stock").length;
const isThinEndedMerchant = page === 1 && activeCount === 0 && stockCount === 0 && reports.length === 0;
const title = `${merchant.name} (${merchant.host}) VPS 优惠码、历史价格与三网实测${page > 1 ? ` · 第 ${page} 页` : ""} - Lolicon VPS`;
const highlightDeal = deals[0]?.title || deals[0]?.plan || "";
const highlightReport = reports[0]?.title || "";
const merchantOverview = [
  `${merchant.name}（${merchant.host}）共收录 ${total} 场 VPS 优惠活动（当前在售 ${activeCount} 场${stockCount ? `、追踪补货 ${stockCount} 场` : ""}）与 ${reports.length} 篇服务器实测报告`,
  highlightDeal && `近期活动包含「${highlightDeal}」`,
  highlightReport && `最新实测「${highlightReport}」`,
  "提供套餐配置、公开优惠码、首期与续费价格、历史低价走势及三网回程评测参考。",
].filter(Boolean).join("，");
const description = merchantOverview.slice(0, 160);
useSeoMeta({
  title,
  description,
  ogTitle: title,
  ogDescription: description,
  ogType: "website",
  ...(isThinEndedMerchant ? { robots: "noindex, follow" } : {}),
});
usePageSchema((url, absolute) => [
  { "@type": "CollectionPage", url, name: title, description,
    about: { "@type": "Organization", name: merchant.name, url: `https://${merchant.host}/` },
    mainEntity: linkList(absolute, [
      ...deals.map(d => [d.title || d.plan, `/deal/${d.id}`]),
      ...reports.map(r => [r.title, `/report/${r.id}`]),
    ]),
  },
  breadcrumbs(absolute, [[merchant.name, path]]),
]);
const groups = [
  ["active", "在售优惠"], ["stock", "等待补货"], ["ended", "历史优惠"],
].map(([state, name]) => ({ name, rows: deals.filter(d => d.state === state) })).filter(group => group.rows.length);
const router = useRouter();
// 页面内部独立滚动，路由默认的窗口滚动无法定位到实测列表。
onMounted(() => {
  if (route.hash === "#reports") document.getElementById("reports")?.scrollIntoView();
});
</script>

<template>
  <main class="catalog-page">
    <div class="catalog-content">
      <nav><NuxtLink class="content-link" to="/">主页</NuxtLink> / 商家</nav>
      <h1>{{ merchant.name }} VPS 优惠与实测</h1>
      <div class="catalog-meta">
        <a class="content-link" :href="`https://${merchant.host}/`" target="_blank" rel="noopener">{{ merchant.host }} ↗</a>
        <span>收录 {{ total }} 场活动</span>
        <a v-if="reports.length" href="#reports" class="content-link">{{ reports.length }} 篇实测</a>
      </div>
      <p class="catalog-note">{{ merchantOverview }}</p>
      <el-card v-for="group in groups" :key="group.name" shadow="never">
        <h2>{{ group.name }}</h2>
        <HomeCampaign v-for="offer in group.rows" :key="offer.id" :offer="offer" eager />
      </el-card>
      <ReactivePagination v-if="total > 10" :current-page="page" :page-url="pageUrl" :total="total" :page-size="10"
        @update:current-page="router.push(pageUrl($event))" />
      <el-card v-if="reports.length" id="reports" shadow="never">
        <h2>本站实测</h2>
        <NuxtLink v-for="report in reports" :key="report.id" :to="`/report/${report.id}`" class="plain-link catalog-row">
          <span>{{ report.title }}</span><time>{{ report.time.slice(0, 10) }}</time>
        </NuxtLink>
      </el-card>
      <p class="catalog-note">实测结果仅代表测试时的对应配置，优惠价格与库存状态以商家官网实时页面为准。</p>
    </div>
  </main>
</template>
