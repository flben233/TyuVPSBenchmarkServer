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

// images 将允许的图片地址转换为经过尺寸检查的快照，复用已经下载的附件。
func (p *Pipeline) images(ctx context.Context, s Source, d *model.Document) {
	var data []string
	hosts := append(s.allowedHosts(), s.Images...)
	hosts = append(hosts, p.merchantByID[s.Merchant].Hosts...)
	if u, ok := publicURL(d.URL); ok {
		hosts = append(hosts, u.Hostname())
	}
	for _, raw := range d.Images {
		if strings.HasPrefix(raw, "data:image/") {
			data = append(data, raw)
			continue
		}
		u, ok := publicURL(raw)
		if !ok {
			continue
		}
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

// imageData 校验 MIME、字节数和像素上限后编码图片。
func imageData(b []byte) string {
	typ := http.DetectContentType(b)
	if len(b) > maxSourceBytes || !slices.Contains([]string{"image/png", "image/jpeg", "image/webp", "image/gif"}, typ) {
		return ""
	}
	size, _, err := image.DecodeConfig(bytes.NewReader(b))
	if err != nil || size.Width < 32 || size.Height < 32 || size.Width > 8192 || size.Height > 8192 || size.Width*size.Height > 16000000 {
		return ""
	}
	return "data:" + typ + ";base64," + base64.StdEncoding.EncodeToString(b)
}
