<script setup>
const props = defineProps({
  title: { type: String, required: true },
  intro: { type: String, required: true },
  faqs: { type: Array, default: () => [] },
});

usePageSchema(() => {
  if (!props.faqs.length) return [];
  return [{
    "@type": "FAQPage",
    mainEntity: props.faqs.map(item => ({
      "@type": "Question",
      name: item.q,
      acceptedAnswer: { "@type": "Answer", text: item.a },
    })),
  }];
});
</script>

<template>
  <el-card shadow="never" class="tool-guide-card">
    <h2 class="guide-heading">{{ title }}</h2>
    <p class="guide-intro">{{ intro }}</p>
    <div v-if="faqs.length" class="guide-faq-list">
      <div v-for="(item, idx) in faqs" :key="idx" class="guide-faq-item">
        <h3>{{ item.q }}</h3>
        <p>{{ item.a }}</p>
      </div>
    </div>
  </el-card>
</template>

<style scoped>
.tool-guide-card {
  margin-top: 20px;
}
.guide-heading {
  font-size: 18px;
  font-weight: 600;
  color: #303133;
  margin: 0 0 10px;
}
.guide-intro {
  font-size: 14px;
  line-height: 1.75;
  color: #606266;
  margin: 0 0 14px;
}
.guide-faq-item {
  margin-top: 12px;
  padding-top: 12px;
  border-top: 1px solid var(--el-border-color-lighter);
}
.guide-faq-item h3 {
  font-size: 15px;
  font-weight: 600;
  color: #303133;
  margin: 0 0 6px;
}
.guide-faq-item p {
  font-size: 14px;
  line-height: 1.7;
  color: #606266;
  margin: 0;
}
</style>
