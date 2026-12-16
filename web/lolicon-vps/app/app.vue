<script setup>
  const route = useRoute();
  const activePath = computed(() => route.path);
  const site = useSiteConfig();
  const canonical = computed(() => new URL(canonicalPath(route), site.url).href);
  const image = new URL("/logo-full.png", site.url).href;
  useHead(() => ({ link: [{ rel: "canonical", href: canonical.value }] }));
  useSeoMeta({ ogUrl: canonical, ogImage: image, ogSiteName: "Lolicon VPS", twitterCard: "summary", twitterImage: image });
  const tools = {
    "/tools/ipquery": "IP 查询",
    "/tools/traceroute": "路由追踪",
    "/tools/whois": "WHOIS 查询",
    "/looking-glass": "Looking Glass",
  };
  usePageSchema((url, absolute) => {
    const name = tools[route.path];
    if (name) return [
      { "@type": "WebApplication", name, url, applicationCategory: "UtilitiesApplication", operatingSystem: "Web" },
      breadcrumbs(absolute, [[name, route.path]]),
    ];
    if (route.path !== "/") return [];
    return [
      { "@type": "Organization", "@id": absolute("/#organization"), name: "Lolicon VPS", url: absolute("/"), logo: image },
      { "@type": "WebSite", name: "Lolicon VPS", url: absolute("/"), inLanguage: "zh-CN", publisher: { "@id": absolute("/#organization") } },
    ];
  });
  const excludePaths = ["/slide/", "/inspector"];

  const { userInfo, login, refreshToken, token } = useAuth();

  onMounted(async () => {
    const params = new URLSearchParams(window.location.search);
    const code = params.get("code");
    console.log("OAuth code from URL:", code);
    if (code) {
      const cleanUrl = window.location.origin + window.location.pathname;
      window.history.replaceState({}, document.title, cleanUrl);
      await login(code);
      console.log("User Info after login:", userInfo.value);
    } else if (!userInfo.value && token.value) {
      await refreshToken();
    }
  });
</script>

<template>
  <div id="app">
    <NuxtLoadingIndicator color="#39C5BB" />
    <Sidebar v-if="!excludePaths.some(path => activePath.includes(path))"/>
    <NuxtPage class="page"/>
  </div>
</template>

<style>
  @media screen and (max-width: 768px) {
    #app {
      flex-direction: column;
    }
    .el-dialog {
      width: 95% !important;
    }
  }
  #app {
    display: flex;
    height: 100vh;
    width: 100vw;
    font-family: sans-serif;
  }
  .page {
    flex: 1;  /* 这里不能写 width: 100%，否则会导致menu空间被挤占使得动画出现跳变 */
  }
  body {
    margin: 0;
  }
  .el-input__wrapper, .el-select__wrapper {
    box-shadow: none !important;
    border-radius: 0 !important;
    border-bottom: 1px var(--el-border-color) solid;
    padding: 1px 8px;
    transition: var(--el-transition-border);
    background: transparent !important;
  }
  .el-input__wrapper:hover {
    box-shadow: none;
    border-bottom: 1px var(--el-input-hover-border-color) solid;
  }
  .el-input__wrapper.is-focus {
    box-shadow: none;
    border-bottom: 1px var(--el-color-primary) solid;
  }
  .el-input-number__decrease, .el-input-number__increase {
    background-color: transparent;
    border: none !important;
  }
  .el-input-number__decrease.is-hovering {
    box-shadow: none !important;
    border-bottom: 1px var(--el-border-color-hover) solid;
  }
  .el-select__wrapper.is-hovering {
    box-shadow: none !important;
    border-bottom: 1px var(--el-border-color-hover) solid;
  }
  .el-select__wrapper.is-focused {
    box-shadow: none !important;
    border-bottom: 1px var(--el-color-primary) solid;
  }
  .el-popper__arrow {
    display: none;
  }
</style>
