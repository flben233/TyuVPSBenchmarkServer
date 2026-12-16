import test from "node:test";
import assert from "node:assert/strict";
import { canonicalPath, pageNumber, reportSummary } from "../seo.js";
import { productSchemas, dealPrice } from "../deal.js";

test("canonical keeps independent listing pages and folds tracking and slide URLs", () => {
  const canonical = (path, query = {}) => canonicalPath({ path, query });
  assert.equal(canonical("/", { page: "1", tab: "deals", utm_source: "x" }), "/");
  assert.equal(canonical("/", { page: "2", tab: "reports", code: "x" }), "/?tab=reports&page=2");
  assert.equal(canonical("/merchant/example.com/", { page: "3", tab: "reports" }), "/merchant/example.com?page=3");
  assert.equal(canonical("/slide/abc", { page: "2" }), "/report/abc");
  assert.equal(canonical("/deal/42/", { ref: "x" }), "/deal/42");
  for (const page of ["0", "-1", "1.2", "100001", ["1", "2"]]) assert.equal(pageNumber(page), 0);
});

test("summary quotes measured capacity, read speed and successful IPv4 examples only", () => {
  assert.equal(reportSummary({}), "");
  const summary = reportSummary({ time: "2026-11-28 12:00:00", ecs: {
    info: { "CPU 核心数": "2", "内存": "400 MiB / 1.92 GiB" },
    disk: { seq_read: "1.3 GB/s (test)" },
    trace: { types: { "上海电信v4": "电信163 [普通]", "上海联通v4": "未知", "上海移动v6": "移动CMI" } },
  } });
  assert.equal(summary, "2026-11-28 测试配置：2 核，1.92 GiB 内存。磁盘顺序读取 1.3 GB/s。本次 IPv4 回程样例：上海电信 电信163。");
});

test("schema requires explicit stock and numeric price; previews compare like billing terms", () => {
  const option = { id: 1, plan: "VPS", price: "12.50", currency: "USD", billing_months: 12,
    availability: "available", purchase_url: "https://example.com/order" };
  const deal = { state: "active", merchant: "Example", options: [option,
    { ...option, id: 2, price: "1", availability: "sold_out" },
    { ...option, id: 3, price: "2", billing_months: 1, availability: "unknown" },
    { ...option, id: 4, price: "3", currency: "CNY", purchase_url: "" },
  ] };
  const url = "https://lolicon.llc/deal/7";
  assert.equal(dealPrice(deal), "$12.50 / 年");
  const products = productSchemas(deal, url);
  assert.equal(products.length, 1);
  assert.equal(products[0].offers.price, "12.50");
  assert.equal(products[0].offers.url, url + "#plan-1");
  assert.deepEqual(productSchemas({ ...deal, options: [{ ...option, price: "询价" }] }, url), []);
  for (const state of ["ended", "stock"]) {
    assert.deepEqual(productSchemas({ ...deal, state }, url), []);
    assert.equal(dealPrice({ ...deal, state }), "");
  }
});
