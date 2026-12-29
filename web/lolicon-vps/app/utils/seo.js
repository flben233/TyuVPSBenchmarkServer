export function pageNumber(value) {
  if (value == null) return 1;
  return typeof value === "string" && /^[1-9]\d{0,5}$/.test(value) && Number(value) <= 100000 ? Number(value) : 0;
}

export function listPath(path, page, tab) {
  const query = new URLSearchParams();
  if (tab === "reports") query.set("tab", tab);
  if (page > 1) query.set("page", page);
  return query.size ? `${path}?${query}` : path;
}

export function canonicalPath(route) {
  const path = route.path.replace(/\/+$/, "") || "/";
  if (path === "/" || path.startsWith("/merchant/")) {
    return listPath(path, pageNumber(route.query.page), path === "/" ? route.query.tab : null);
  }
  return path.replace(/^\/slide\//, "/report/");
}

export function reportSummary(report) {
  const { info, disk, trace } = report.ecs || {};
  const cpu = info?.["CPU 型号"]?.trim();
  const cores = info?.["CPU 核心数"]?.trim();
  const memory = info?.["内存"]?.split("/").at(-1)?.trim();
  const hardware = [cpu, cores && (/^\d+$/.test(cores) ? `${cores} 核` : cores), memory && `${memory} 内存`].filter(Boolean);
  const facts = [];
  if (hardware.length) facts.push(`测试配置：${hardware.join("，")}`);
  const read = disk?.seq_read?.split("(")[0].trim();
  if (read && /\d/.test(read)) facts.push(`磁盘顺序读取 ${read}`);
  const paths = Object.entries(trace?.types || {}).filter(([name, value]) =>
    name.endsWith("v4") && value && !/检测不到|未知|失败|超时/.test(value));
  const examples = ["电信", "联通", "移动"].map(isp => paths.find(([name]) => name.includes(isp)))
    .filter(Boolean).map(([name, value]) => `${name.slice(0, -2)} ${value.replace(/\s*\[.*?\]/g, "")}`);
  if (examples.length) facts.push(`本次 IPv4 回程样例：${examples.join("；")}`);
  if (!facts.length) return "";
  const date = report.time?.slice(0, 10);
  return `${date && !date.startsWith("0001-") ? date : ""} ${facts.join("。")}。`.trim();
}
