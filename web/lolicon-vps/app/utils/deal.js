export const dealSources = {
  website: "官网",
  telegram: "官方 Telegram",
  merchant_forum: "商家发布",
  community: "网友分享",
  email: "官方邮件",
  manual: "站长发布",
};

export function formatPrice(amount, currency, months) {
  if (amount == null || amount === "") return "";
  const symbol = { USD: "$", CNY: "¥", EUR: "€", GBP: "£" }[currency];
  const price = symbol ? `${symbol}${amount}` : `${amount} ${currency}`;
  const period = { 0: "一次", 1: "月", 3: "季", 6: "半年", 12: "年", 24: "两年", 36: "三年" }[months];
  if (months == null) return price;
  return `${price} / ${period ?? `${months} 个月`}`;
}

// 仅在同币种、同周期的可用报价之间比较。
export function dealPrice(offer) {
  const priced = offer.options.filter(item => item.price && !["sold_out", "expired"].includes(item.availability));
  if (offer.state !== "active" || !priced.length) return "";
  const first = priced[0];
  const comparable = priced.filter(item => item.currency === first.currency && item.billing_months === first.billing_months);
  const best = comparable.reduce((a, b) => Number(a.price) <= Number(b.price) ? a : b);
  const from = comparable.some(item => Number(item.price) > Number(best.price));
  return formatPrice(best.price, best.currency, best.billing_months) + (from ? " 起" : "");
}

export function priceLine(history) {
  const prices = [...history].sort((a,b) => Date.parse(a.at) - Date.parse(b.at)).map(p => Number(p.price));
  const min = Math.min(...prices);
  const range = Math.max(...prices) - min;
  return prices.map((p, i) => `${i * 200 / (prices.length - 1)},${range ? 34 - 30 * (p - min) / range : 19}`).join(" ");
}

// 仅给有明确库存、实付金额和购买入口的套餐生成可购买报价。
export function productSchemas(deal, url) {
  if (deal.state !== "active") return [];
  return deal.options.filter(o => o.plan && o.availability === "available" && o.purchase_url &&
    /^\d+(\.\d+)?$/.test(o.price) && /^[A-Z]{3}$/.test(o.currency)).map(o => {
    const plan = `${url}#plan-${o.id}`;
    return {
      "@type": "Product", name: `${deal.merchant} ${o.plan}`, url: plan,
      description: [o.region, o.configuration, formatPrice(o.price, o.currency, o.billing_months), o.conditions, o.eligibility].filter(Boolean).join(" · "),
      offers: { "@type": "Offer", url: plan, price: o.price, priceCurrency: o.currency,
        availability: "https://schema.org/InStock", seller: { "@type": "Organization", name: deal.merchant } },
    };
  });
}
