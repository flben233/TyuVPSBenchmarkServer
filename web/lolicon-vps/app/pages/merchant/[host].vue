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

const title = `${merchant.name} VPS 优惠与实测${page > 1 ? ` · 第 ${page} 页` : ""} - Lolicon VPS`;
const description = `${merchant.name}（${merchant.host}）收录 ${total} 场优惠活动、${reports.length} 篇实测。查看套餐报价、优惠码、续费条件与历史记录。`;
useSeoMeta({ title, description, ogTitle: title, ogDescription: description, ogType: "website" });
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
      <p class="catalog-note">实测结果仅代表测试时的对应配置。标注为推广的链接可能为本站带来佣金。</p>
    </div>
  </main>
</template>
