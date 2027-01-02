<script setup>
useHead({
  title: '在线域名与 IP WHOIS 注册信息及网段归属查询工具 - Lolicon VPS',
  meta: [
    { name: 'description', content: '免费在线域名与 IP WHOIS 查询工具，一键获取域名注册商、注册日期、到期时间、域名状态、NS 服务器，以及 IP 网段分配机构（ARIN/RIPE/APNIC）、所有者组织与滥用联系信息。' },
    { name: 'keywords', content: 'WHOIS查询,域名查询,域名注册信息,域名WHOIS,IP WHOIS,域名到期时间,域名注册商,IP网段归属' },
    { property: 'og:title', content: '在线域名与 IP WHOIS 注册信息及网段归属查询工具 - Lolicon VPS' },
    { property: 'og:description', content: '在线查询域名注册商、到期时间、NS 服务器以及 IP 网段所属机构与组织信息。' },
    { property: 'og:type', content: 'website' }
  ]
});

const whoisFaqs = [
  {
    q: '域名 WHOIS 和 IP WHOIS 分别能查到哪些信息？',
    a: '域名 WHOIS 返回注册商、创建/更新/到期时间、域名状态码（如 clientTransferProhibited）与 DNS 服务器；IP WHOIS 返回该 IP 所属的 CIDR 网段、RIR 区域注册机构（ARIN、RIPE、APNIC 等）及网段持有组织。',
  },
  {
    q: '为什么查询 VPS 的 IP WHOIS 能帮助识别原生 IP 或广播 IP？',
    a: '通过比对 IP WHOIS 中的 NetName、OrgName、Country 字段与实际机房所在国家，如果注册国家与机房部署地一致，通常更接近原生 IP；若将欧洲或美洲段广播到亚洲机房，往往会在 WHOIS 组织信息中体现出来。',
  },
  {
    q: '为什么部分域名的联系人信息显示为隐私保护或隐藏？',
    a: '受 GDPR 及各注册局隐私政策影响，大多数域名注册商默认开启 WHOIS 隐私保护，隐藏注册人姓名与邮箱，仅公开注册商、状态码、到期时间及 NS 记录。',
  },
];

const { whois } = useTool();

const target = ref("");
const loading = ref(false);
const result = ref(null);
const errorMessage = ref("");

const handleQuery = async () => {
  if (!target.value) {
    errorMessage.value = "请输入域名或IP地址";
    return;
  }

  loading.value = true;
  errorMessage.value = "";
  result.value = null;

  const response = await whois(target.value);

  if (response.code === 0) {
    result.value = response.data;
  } else {
    errorMessage.value = response.message || "查询WHOIS信息失败";
  }

  loading.value = false;
};

const handleReset = () => {
  target.value = "";
  result.value = null;
  errorMessage.value = "";
};
</script>

<template>
  <div id="tool-root">
    <el-row>
      <el-col tag="h1" :span="24" id="tool-title"> WHOIS查询 </el-col>
      <el-col :span="17" :xs="24">
        <div class="tool-form-card">
          <el-form label-width="120px" label-position="left">
            <el-form-item label="查询目标">
              <el-input
                v-model="target"
                placeholder="输入域名或IP地址"
                clearable
                @keyup.enter="handleQuery"
              />
            </el-form-item>
            <el-form-item>
              <el-button type="primary" @click="handleQuery" :loading="loading">
                查询
              </el-button>
              <el-button @click="handleReset">重置</el-button>
            </el-form-item>
          </el-form>
        </div>

        <div v-if="errorMessage" class="error-message">
          <el-alert type="error" :closable="false">
            {{ errorMessage }}
          </el-alert>
        </div>

        <div v-if="result" class="result-section">
          <div class="result-header">WHOIS结果</div>
          <el-card shadow="never" class="result-card">
            <pre class="result-content">{{ result.raw }}</pre>
          </el-card>
        </div>
        <ToolGuide
          title="WHOIS 查询说明与常见问题"
          intro="支持输入任意顶级域名或公网 IPv4/IPv6 地址，快速检索权威 WHOIS 原始记录，用于核查域名注册商、到期续费状态、DNS 权威服务器以及 VPS IP 网段的实际归属组织。"
          :faqs="whoisFaqs"
        />
      </el-col>

      <el-col :span="6" :xs="0" :offset="1">
        <Profile>
          <div>
            <div style="font-weight: 600; color: #303133">关于WHOIS</div>
            <div class="hint-item">查询域名注册信息</div>
            <div class="hint-item">查看注册商详情</div>
            <div class="hint-item">检查域名过期日期</div>
            <div class="hint-item">获取域名服务器信息</div>
          </div>
        </Profile>
      </el-col>
    </el-row>
  </div>
</template>

<style scoped>
#tool-root {
  padding: 16px;
  box-sizing: border-box;
  overflow-x: hidden;
}

#tool-title {
  font-size: 28px;
  font-weight: 300;
  margin-bottom: 16px;
}

.tool-form-card {
  margin-bottom: 16px;
}

.error-message {
  margin-bottom: 16px;
}

.result-section {
  margin-top: 16px;
}

.result-header {
  font-size: 18px;
  font-weight: 600;
  color: #303133;
  margin-bottom: 16px;
}

.result-card {
  margin-bottom: 16px;
}

.result-content {
  margin: 0;
  white-space: pre-wrap;
  word-wrap: break-word;
  font-family: "Courier New", monospace;
  font-size: 13px;
  color: #303133;
}

.hint-item {
  margin-top: 8px;
  font-size: 14px;
  color: #606266;
}
</style>
