import AutoImport from "unplugin-auto-import/vite";
import Components from "unplugin-vue-components/vite";
import { ElementPlusResolver } from "unplugin-vue-components/resolvers";

// https://nuxt.com/docs/api/configuration/nuxt-config
export default defineNuxtConfig({
  compatibilityDate: "2025-07-15",
  devtools: { enabled: true },
  site: { url: "https://lolicon.llc", name: "Lolicon VPS", defaultLocale: "zh-CN" },
  runtimeConfig: {
    backendUrl: "",
    public: {
      githubClientId: "",
    },
  },
  app: {
    head: {
      htmlAttrs: { lang: "zh-CN" },
      title: "Lolicon VPS - 全球 VPS 优惠码、历史低价与云服务器三网回程实测", // 网站标题
      meta: [
        { charset: "utf-8" },
        { name: "viewport", content: "width=device-width, initial-scale=1" },
        {
          name: "description",
          content:
            "Lolicon VPS 云服务器性能评测与全球 VPS 优惠追踪平台，提供融合怪性能实测、电信/联通/移动三网回程路由追踪、流媒体解锁检测、Looking Glass 节点汇总以及 IP/WHOIS 在线诊断工具。",
        },
        {
          name: "keywords",
          content:
            "VPS测评,云服务器评测,VPS测速,服务器性能测试,VPS benchmark,主机监控,IP查询,路由追踪,traceroute,WHOIS查询,Looking Glass,回程线路,三网测速,流媒体解锁,Netflix解锁,中国电信,中国移动,中国联通,KVM,虚拟化,磁盘IO测试,网络延迟,带宽测试",
        },
      ],
      link: [{ rel: "icon", type: "image/x-icon", href: "/favicon.ico" }],
      script: [
        { async: true, src: 'https://hm.baidu.com/hm.js?b812ec888c5b927ccd8fef3a34a5dc16' }
      ]
    },
  },
  vite: {
    plugins: [
      AutoImport({
        resolvers: [ElementPlusResolver({ importStyle: true })],
      }),
      Components({
        resolvers: [ElementPlusResolver({ importStyle: true })],
      }),
    ],
  },
  routeRules: {
    "/report/**": { cache: false },
    "/slide/**": { cache: false },
    "/inspector": { ssr: false, robots: false },
    "/inspector/**": { ssr: false, robots: false },
    "/center": { ssr: false, robots: false },
    "/": { cache: false },
    "/looking-glass": { cache: false },
    "/deals": { redirect: "/" },
    "/monitor": { ssr: false, robots: false },
    "/search": { robots: false },
    "/webssh": { ssr: false, robots: false },
  },
  modules: ["@element-plus/nuxt", "@nuxtjs/sitemap", "@nuxtjs/robots"],
  // 手动全局引入 Element Plus 的 CSS
  css: ["element-plus/dist/index.css", "@/assets/main.css"],
  sitemap: {
    excludeAppSources: true,
    urls: ["/", "/?tab=reports", "/about", "/looking-glass", "/tools/ipquery", "/tools/traceroute", "/tools/whois"],
    sources: ["/__sitemap__/urls"],
  },
  robots: {
    sitemap: ["/sitemap.xml"],
  },
});
