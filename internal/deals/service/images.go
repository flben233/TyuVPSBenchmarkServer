package service

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"net/http"
	"slices"
	"strings"

	"VPSBenchmarkBackend/internal/deals/model"
	_ "golang.org/x/image/webp"
)

/*
images
@Description 将允许的图片地址转换为经过尺寸检查的快照，复用已经下载的附件。
@Create ShirakawaTyu 2026-12-13
@Param ctx context.Context 本轮采集或组批上下文
@Param s Source 图片所属来源及授权域名
@Param d *model.Document 原地替换 Images，仅保留可用的内联快照
*/
func (p *Pipeline) images(ctx context.Context, s Source, d *model.Document) {
	// 图片授权包含来源、商家和显式 CDN，不能直接信任正文里的任意外链。
	var data []string
	hosts := append(s.allowedHosts(), s.Images...)
	hosts = append(hosts, p.merchantByID[s.Merchant].Hosts...)
	if u, ok := publicURL(d.URL); ok {
		hosts = append(hosts, u.Hostname())
	}
	for _, raw := range d.Images {
		// MIME 附件或前一次采集已校验的快照无需再次下载，保留原引用顺序。
		if strings.HasPrefix(raw, "data:image/") {
			data = append(data, raw)
			continue
		}
		u, ok := publicURL(raw)
		if !ok {
			continue
		}
		// Telegram 海报使用动态 CDN 子域名，只对频道来源追加本次实际出现的主机。
		if s.Kind == "telegram" && (strings.HasSuffix(u.Hostname(), ".telegram-cdn.org") || strings.HasSuffix(u.Hostname(), ".cdn-telegram.org") || strings.HasSuffix(u.Hostname(), ".telesco.pe")) {
			hosts = append(hosts, u.Hostname())
		}
		b, _, err := p.collector.fetch(ctx, raw, hosts)
		if err != nil {
			continue
		}
		if img := imageData(b); img != "" {
			data = append(data, img)
		}
	}
	d.Images = data
}

/*
imageData
@Description 对邮件附件和网络图片使用相同的内容类型、字节数和像素限制。
@Create ShirakawaTyu 2026-12-13
@Param b []byte 原始图片字节
@Return data string 内联图片地址，校验失败返回空串
*/
func imageData(b []byte) string {
	// 以实际文件内容判断类型，不信任扩展名或邮件声明的 MIME。
	typ := http.DetectContentType(b)
	if len(b) > maxSourceBytes || !slices.Contains([]string{"image/png", "image/jpeg", "image/webp", "image/gif"}, typ) {
		return ""
	}
	// 只解码尺寸信息，避免为跟踪小图或超大画布分配完整像素缓冲区。
	size, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || size.Width < 32 || size.Height < 32 || size.Width > 8192 || size.Height > 8192 || size.Width*size.Height > 16000000 {
		return ""
	}
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(b)
}
