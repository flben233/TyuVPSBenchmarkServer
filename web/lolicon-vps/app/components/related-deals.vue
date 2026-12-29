<script setup>
const { merchantId, exclude } = defineProps({ merchantId: String, exclude: Number });
const { backendUrl } = useAppConfig();
const { data: links } = await useFetch(`${backendUrl}/deals`, {
  key: `related:${merchantId}:${exclude || ""}`,
  query: { merchant_id: merchantId, page_size: 4 },
  transform: result => (result?.data || []).filter(d => d.id !== exclude).slice(0, 3)
    .map(d => ({ id: d.id, title: d.title || d.plan, price: dealPrice(d) || d.coupon })),
});
</script>

<template>
  <el-card v-if="links?.length" shadow="never" class="related-deals">
    <h2>{{ exclude ? "同商家其他优惠" : "该商家当前优惠" }}</h2>
    <NuxtLink v-for="link in links" :key="link.id" :to="`/deal/${link.id}`" class="plain-link catalog-row">
      <span>{{ link.title }}</span><strong>{{ link.price }}</strong>
    </NuxtLink>
  </el-card>
</template>
