export function checkListing(response, page, size) {
  if (response?.code !== 0) throw createError({ statusCode: 503, statusMessage: "Service Unavailable" });
  if (page > 1 && (page - 1) * size >= response.total) throw createError({ statusCode: 404, statusMessage: "Not Found" });
}

// SSR 和客户端导航都保留真实的不存在/暂不可用状态。
export async function usePublicPage(path, query) {
  const { backendUrl } = useAppConfig();
  const { data, error } = await useFetch(`${backendUrl}${path}`, { query });
  if (error.value || data.value?.code !== 0 || !data.value.data) {
    const missing = error.value?.statusCode === 404 || data.value?.code === 404;
    throw createError({ statusCode: missing ? 404 : 503, statusMessage: missing ? "Not Found" : "Service Unavailable", fatal: import.meta.client });
  }
  return data.value.data;
}

export function usePageSchema(build) {
  const site = useSiteConfig();
  const route = useRoute();
  const absolute = path => new URL(path, site.url).href;
  useHead(() => {
    const url = absolute(canonicalPath(route));
    const entries = build(url, absolute);
    if (!entries.length) return {};
    const json = JSON.stringify({ "@context": "https://schema.org", "@graph": entries });
    return { script: [{ type: "application/ld+json", innerHTML: json.replaceAll("<", "\\u003c") }] };
  });
}

export function breadcrumbs(absolute, items) {
  return {
    "@type": "BreadcrumbList",
    itemListElement: [["主页", "/"], ...items].map(([name, path], index) =>
      ({ "@type": "ListItem", position: index + 1, name, item: absolute(path) })),
  };
}

export function linkList(absolute, items) {
  return {
    "@type": "ItemList",
    itemListElement: items.map(([name, path], index) =>
      ({ "@type": "ListItem", position: index + 1, name, url: absolute(path) })),
  };
}
