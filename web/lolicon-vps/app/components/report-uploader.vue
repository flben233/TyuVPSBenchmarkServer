<script setup>
import { ref } from "vue";
import { ElMessageBox } from "element-plus";
import { requestWithAuth } from "~/composables/useAuth.js";

const props = defineProps({
  token: {
    type: String,
    required: true,
  },
  hosts: {
    type: Array,
    default: () => [],
  },
});

const { addReport, deleteReport, updateReport, getReportDetails } = useReport();
const { warn, err, success } = useMessage()

// Report data
const fileInput = useTemplateRef("report-selector");
const addReportDialogVisible = ref(false);
const reportFile = ref(null);
const selectedMonitorId = ref(null);
const otherInfo = ref("");
const reportFiles = ref([]);
const fileMonitorMapping = ref([]);
const uploadProgress = ref(0);
const uploadingBatch = ref(false);
const loading = ref(false);

// Update monitor data
const updateMonitorDialogVisible = ref(false);
const updateReportId = ref("");
const updateMonitorId = ref(null);
const updateOtherInfo = ref("");
const updateMerchant = ref();
const merchants = ref([]);
const matchedMerchant = ref("");
watch(updateReportId, () => {
  updateMerchant.value = undefined;
  matchedMerchant.value = "";
});
watch(updateMonitorDialogVisible, async visible => {
  if (!visible) return;
  try {
    const result = await requestWithAuth("/admin/deals", "GET");
    merchants.value = result?.data?.merchants || [];
  } catch {
    warn("商家列表加载失败");
  }
});
const fetchingReport = ref(false);

async function fetchOriginalValues() {
  if (!updateReportId.value) {
    warn("请先输入报告 ID");
    return;
  }

  fetchingReport.value = true;
  try {
    const id = updateReportId.value;
    const resp = await getReportDetails(id);
    if (id !== updateReportId.value) return;
    if (resp.data.value && resp.data.value.code === 0) {
      const report = resp.data.value.data;
      updateMonitorId.value = report.monitor_id || null;
      updateOtherInfo.value = report.other_info || "";
      updateMerchant.value = report.merchant_manual ? report.merchant_id : "";
      matchedMerchant.value = !report.merchant_manual && report.merchant ? `（${report.merchant.name}）` : "";
      success("已填充原值");
    } else {
      err("未找到该报告");
    }
  } catch (error) {
    err("获取报告信息失败");
  } finally {
    fetchingReport.value = false;
  }
}

// Report functions
async function handleFileSelect(event) {
  if (!event.target.files.length) {
    warn("请选择HTML文件");
    return;
  }

  const files = Array.from(event.target.files);

  if (files.length === 1) {
    // Single file upload
    reportFile.value = files[0];
    reportFiles.value = [];
    fileMonitorMapping.value = [];
  } else {
    // Multiple files upload
    reportFiles.value = files;
    reportFile.value = null;
    // Initialize monitor mapping for each file
    fileMonitorMapping.value = files.map((file) => ({
      file: file,
      monitorId: null,
      otherInfo: "",
    }));
  }

  // Reset file input
  event.target.value = "";
  // Open dialog to select monitor
  addReportDialogVisible.value = true;
}

async function handleAddReport() {
  if (!reportFile.value && reportFiles.value.length === 0) {
    warn("请选择HTML文件");
    return;
  }

  loading.value = true;
  uploadingBatch.value = reportFiles.value.length > 0;

  try {
    if (reportFiles.value.length > 0) {
      // Batch upload
      const totalFiles = reportFiles.value.length;
      let successCount = 0;
      let failedCount = 0;

      for (let i = 0; i < totalFiles; i++) {
        uploadProgress.value = Math.round(((i + 1) / totalFiles) * 100);

        try {
          const htmlContent = await reportFiles.value[i].text();
          const monitorId = fileMonitorMapping.value[i].monitorId;
          const fileOtherInfo = fileMonitorMapping.value[i].otherInfo;
          const result = await addReport(
            htmlContent,
            monitorId || undefined,
            fileOtherInfo || undefined
          );

          if (result.success) {
            successCount++;
          } else {
            failedCount++;
            console.error(
              `Failed to upload ${reportFiles.value[i].name}:`,
              result.message
            );
          }
        } catch (error) {
          failedCount++;
          console.error(`Error uploading ${reportFiles.value[i].name}:`, error);
        }
      }

      if (successCount > 0) {
        success(
          `成功上传 ${successCount} 个报告${failedCount > 0 ? `，失败 ${failedCount} 个` : ""}`
        );
      } else {
        err("所有报告上传失败");
      }

      addReportDialogVisible.value = false;
      reportFiles.value = [];
      fileMonitorMapping.value = [];
      uploadProgress.value = 0;
    } else {
      // Single file upload
      const htmlContent = await reportFile.value.text();
      const result = await addReport(
        htmlContent,
        selectedMonitorId.value || undefined,
        otherInfo.value || undefined
      );
      if (result.success) {
        success("报告添加成功");
        addReportDialogVisible.value = false;
        reportFile.value = null;
        selectedMonitorId.value = null;
        otherInfo.value = "";
      } else {
        err(result.message || "添加报告失败");
      }
    }
  } catch (error) {
    err("添加报告失败");
  } finally {
    loading.value = false;
    uploadingBatch.value = false;
  }
}

async function handleDeleteReport() {
  try {
    const { value: reportId } = await ElMessageBox.prompt(
      "请输入报告 ID",
      "删除报告",
      {
        confirmButtonText: "确定",
        cancelButtonText: "取消",
        inputPattern: /.+/,
        inputErrorMessage: "报告 ID 是必填项",
      }
    );

    loading.value = true;
    const result = await deleteReport(reportId);
    if (result.success) {
      success("报告删除成功");
    } else {
      err(result.message || "删除报告失败");
    }
  } catch (error) {
    if (error !== "cancel") {
      err("删除报告失败");
    }
  } finally {
    loading.value = false;
  }
}

function showFileSelector() {
  if (fileInput) {
    fileInput.value.click();
  }
}

async function handleUpdateMonitor() {
  if (!updateReportId.value) {
    warn("请输入报告 ID");
    return;
  }

  loading.value = true;
  try {
    const result = await updateReport(
      updateReportId.value,
      updateMonitorId.value,
      updateOtherInfo.value || undefined,
      updateMerchant.value
    );
    if (result.success) {
      success("报告更新成功");
      updateMonitorDialogVisible.value = false;
      updateReportId.value = "";
      updateMonitorId.value = null;
      updateOtherInfo.value = "";
    } else {
      err(result.message || "更新报告失败");
    }
  } catch (error) {
    err("更新报告失败");
  } finally {
    loading.value = false;
  }
}
</script>

<template>
  <div>
    <el-card shadow="never">
      <template #header>
        <span>报告管理（仅管理员）</span>
      </template>

      <el-space direction="vertical" style="width: 100%" :size="16">
        <input
          type="file"
          ref="report-selector"
          style="display: none"
          accept=".html"
          multiple
          @change="handleFileSelect"
        />
        <el-button
          type="primary"
          @click="showFileSelector"
          :loading="loading"
        >
          添加报告
        </el-button>
        <el-button type="danger" @click="handleDeleteReport">
          删除报告
        </el-button>
        <el-button type="warning" @click="updateMonitorDialogVisible = true">
          更新报告
        </el-button>
      </el-space>
    </el-card>

    <!-- Add Report Dialog -->
    <el-dialog v-model="addReportDialogVisible" title="添加报告" width="600px">
      <el-form label-width="120px">
        <!-- Single file upload -->
        <template v-if="reportFile">
          <el-form-item label="文件">
            <span>{{ reportFile.name }}</span>
          </el-form-item>
          <el-form-item label="关联监控主机">
            <el-select
              v-model="selectedMonitorId"
              placeholder="选择监控主机（可选）"
              clearable
              style="width: 100%"
            >
              <el-option
                v-for="host in hosts"
                :key="host.id"
                :label="host.name"
                :value="host.id"
              />
            </el-select>
          </el-form-item>
          <el-form-item label="其他信息">
            <el-input
              v-model="otherInfo"
              type="textarea"
              :rows="3"
              placeholder="输入其他信息（可选）"
            />
          </el-form-item>
        </template>

        <!-- Batch upload -->
        <template v-else-if="fileMonitorMapping.length > 0">
          <el-form-item label="文件列表">
            <div style="width: 100%">
              <div style="margin-bottom: 8px; color: #606266">
                已选择 {{ fileMonitorMapping.length }} 个文件
              </div>
              <div
                style="
                  max-height: 400px;
                  overflow-y: auto;
                  border: 1px solid #dcdfe6;
                  border-radius: 4px;
                  padding: 12px;
                "
              >
                <div
                  v-for="(mapping, index) in fileMonitorMapping"
                  :key="index"
                  style="
                    margin-bottom: 16px;
                    padding-bottom: 16px;
                    border-bottom: 1px solid #f0f0f0;
                  "
                  :style="
                    index === fileMonitorMapping.length - 1
                      ? 'border-bottom: none; margin-bottom: 0; padding-bottom: 0;'
                      : ''
                  "
                >
                  <div
                    style="
                      font-size: 13px;
                      color: #303133;
                      margin-bottom: 8px;
                      font-weight: 500;
                    "
                  >
                    {{ index + 1 }}. {{ mapping.file.name }}
                  </div>
                  <el-select
                    v-model="mapping.monitorId"
                    placeholder="选择监控主机（可选）"
                    clearable
                    size="small"
                    style="width: 100%"
                  >
                    <el-option
                      v-for="host in hosts"
                      :key="host.id"
                      :label="host.name"
                      :value="host.id"
                    />
                  </el-select>
                  <el-input
                    v-model="mapping.otherInfo"
                    type="textarea"
                    :rows="2"
                    placeholder="其他信息（可选）"
                    size="small"
                    style="margin-top: 8px"
                  />
                </div>
              </div>
            </div>
          </el-form-item>
        </template>

        <template v-else>
          <el-form-item label="文件">
            <span>未选择文件</span>
          </el-form-item>
        </template>

        <el-form-item v-if="uploadingBatch" label="上传进度">
          <el-progress :percentage="uploadProgress" />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="addReportDialogVisible = false" :disabled="loading"
          >取消</el-button
        >
        <el-button type="primary" @click="handleAddReport" :loading="loading">
          {{
            reportFiles.length > 1
              ? `批量上传 (${reportFiles.length} 个文件)`
              : "添加"
          }}
        </el-button>
      </template>
    </el-dialog>

    <!-- Update Report Dialog -->
    <el-dialog v-model="updateMonitorDialogVisible" title="更新报告" width="500px">
      <el-form label-width="120px">
        <el-form-item label="报告 ID">
          <div style="display: flex; gap: 8px; width: 100%">
            <el-input v-model="updateReportId" placeholder="请输入报告 ID" />
            <el-button @click="fetchOriginalValues" :loading="fetchingReport">
              填充原值
            </el-button>
          </div>
        </el-form-item>
        <el-form-item label="关联商家">
          <el-select v-model="updateMerchant" filterable :empty-values="[null, undefined]" placeholder="保持原关联">
            <el-option :label="`自动匹配商家链接${matchedMerchant}`" value="" />
            <el-option v-for="m in merchants" :key="m.ID" :label="`${m.Name} · ${m.Host}`" :value="m.ID" />
          </el-select>
        </el-form-item>
        <el-form-item label="监控主机">
          <el-select
            v-model="updateMonitorId"
            placeholder="选择监控主机（可选）"
            clearable
            style="width: 100%"
          >
            <el-option
              v-for="host in hosts"
              :key="host.id"
              :label="host.name"
              :value="host.id"
            />
          </el-select>
        </el-form-item>
        <el-form-item label="其他信息">
          <el-input
            v-model="updateOtherInfo"
            type="textarea"
            :rows="3"
            placeholder="输入其他信息（可选）"
          />
        </el-form-item>
      </el-form>
      <template #footer>
        <el-button @click="updateMonitorDialogVisible = false" :disabled="loading"
          >取消</el-button
        >
        <el-button type="primary" @click="handleUpdateMonitor" :loading="loading">
          更新
        </el-button>
      </template>
    </el-dialog>
  </div>
</template>

<style scoped>
</style>
