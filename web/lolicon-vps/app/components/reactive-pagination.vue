<script setup>
const currentPage = defineModel("current-page");
const props = defineProps({
  pageUrl: Function,
  total: {
    type: Number,
    required: true,
  },
  pageSize: {
    type: Number,
    default: 10,
  },
  disabled: {
    type: Boolean,
    default: false,
  },
});
const paginationSize = ref("default");
const layout = ref("total, prev, pager, next, jumper");
const handleWidthChange = () => {
  if (window.innerWidth < 768) {
    paginationSize.value = "small";
  } else {
    paginationSize.value = "default";
  }

  if (window.innerWidth < 480) {
    layout.value = "total, prev, pager, next";
  } else {
    layout.value = "total, prev, pager, next, jumper";
  }
};
onMounted(() => {
  handleWidthChange();
  window.addEventListener("resize", handleWidthChange);
});
onUnmounted(() => window.removeEventListener("resize", handleWidthChange));
const last = computed(() => Math.ceil(props.total / props.pageSize));
const linked = computed(() => props.pageUrl && last.value > 1);
</script>

<template>
  <div class="pagination-row">
    <NuxtLink v-if="linked && currentPage > 1" rel="prev" :to="pageUrl(currentPage - 1)">上一页</NuxtLink>
    <el-pagination
      v-model:current-page="currentPage"
      :disabled="disabled"
      :background="false"
      :layout="linked ? 'pager' : layout"
      :pager-count="paginationSize === 'small' ? 5 : 7"
      :total="total"
      :page-size="pageSize"
      :size="paginationSize"
    />
    <NuxtLink v-if="linked && currentPage < last" rel="next" :to="pageUrl(currentPage + 1)">下一页</NuxtLink>
  </div>
</template>

<style scoped>
.pagination-row { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; }
.pagination-row a { font-size: 14px; color: var(--el-color-primary-dark-2); text-decoration: none; }
</style>
