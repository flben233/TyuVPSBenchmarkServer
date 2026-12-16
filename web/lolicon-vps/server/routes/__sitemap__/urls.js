import { defineSitemapEventHandler } from '#imports'

export default defineSitemapEventHandler(async () => {
  const resp = await $fetch("/api/deals/sitemap");
  if (resp?.code !== 0) throw createError({ statusCode: 503, statusMessage: "Sitemap unavailable" });
  return resp.data;
})
