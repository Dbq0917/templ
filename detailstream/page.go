package detailstream

import (
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/a-h/templ"
)

const pageStyles = `
* { box-sizing: border-box; }
body {
  margin: 0;
  background: #f5f6f8;
  color: #1f2329;
  font: 15px/1.7 -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", sans-serif;
}
.page { max-width: 960px; margin: 0 auto; padding: 20px 16px 48px; }
.site-header { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 16px; }
.site-header h1 { margin: 0; font-size: 20px; }
.badge { display: inline-block; padding: 2px 10px; border: 1px solid #e5e6eb; border-radius: 999px; background: #fff; color: #646a73; font-size: 12px; }
.status-banner { border: 1px solid; border-radius: 12px; padding: 14px 16px; margin: 0 0 16px; }
.status-banner[data-detail-state="complete"] { background: #e8ffea; border-color: #34c759; }
.status-banner[data-detail-state="incomplete"] { background: #fff7e8; border-color: #ff9a2e; }
.status-banner[data-detail-state="idle"] { background: #eef3ff; border-color: #165dff; }
.status-title { margin: 0 0 4px; font-weight: 700; }
.status-body { margin: 0; color: #4e5969; }
.actions { display: flex; flex-wrap: wrap; gap: 8px; margin-top: 10px; }
.button { display: inline-block; padding: 8px 16px; border: 0; border-radius: 8px; background: #165dff; color: #fff; font-size: 14px; text-decoration: none; cursor: pointer; }
.button.secondary { background: #fff; color: #165dff; border: 1px solid #165dff; }
.detail-block { background: #fff; border: 1px solid #e5e6eb; border-radius: 12px; padding: 18px; margin: 0 0 14px; box-shadow: 0 1px 2px rgba(31, 35, 41, 0.04); }
.detail-block h2 { margin: 0 0 10px; font-size: 17px; }
.block-body p { margin: 8px 0; }
.block-body .product-grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(180px, 1fr)); gap: 10px; }
.block-body .metric { background: #f7f8fa; border-radius: 8px; padding: 10px 12px; }
.block-body .metric strong { display: block; font-size: 18px; }
.footer-note { color: #86909c; font-size: 12px; text-align: center; margin: 24px 0 0; }
@media (max-width: 640px) { .page { padding: 12px 10px 32px; } .detail-block { padding: 14px; } .site-header { align-items: flex-start; } }
`

const pageFooter = `</main>
<p class="footer-note">detailstream · 分块渲染、断点结论与共享检查点</p>
</div>
</body>
</html>
`

func writePageHead(w io.Writer, productID string) error {
	_, err := fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>商品详情 · %s</title>
<style>%s</style>
</head>
<body>
<div class="page">
<header class="site-header">
  <h1>商品详情</h1>
  <span class="badge" data-product-id="%s">商品 %s</span>
</header>
<main id="detail-blocks">
`, templ.EscapeString(productID), pageStyles, templ.EscapeString(productID), templ.EscapeString(productID))
	return err
}

func writePageFooter(w io.Writer) error {
	_, err := io.WriteString(w, pageFooter)
	return err
}

func writeBlock(w io.Writer, record BlockRecord) error {
	_, err := fmt.Fprintf(w, `<section class="detail-block" data-index="%d" data-block-id="%s">
<h2>%s</h2>
<div class="block-body">%s</div>
</section>
`, record.Index, templ.EscapeString(record.ID), templ.EscapeString(record.Title), record.HTML)
	return err
}

func writeBlocks(w io.Writer, cp *Checkpoint) error {
	for _, record := range cp.Blocks {
		if err := writeBlock(w, record); err != nil {
			return err
		}
	}
	return nil
}

func interruptionCopy(cp *Checkpoint) (title, body string) {
	completed := cp.CompletedBlocks()
	total := cp.TotalBlocks
	switch cp.Reason {
	case ReasonTimeout:
		return "整页超过时间上限", fmt.Sprintf("本次渲染超过时间上限，已按未完成处理。已保留 %d/%d 个完整内容块。", completed, total)
	case ReasonDisconnect:
		return "连接断开，渲染已经停止", fmt.Sprintf("服务端已立即停止计算后续块。已发出的内容已收成完整页面，并保留 %d/%d 个块的结论。", completed, total)
	case ReasonRenderError:
		return "渲染中断，已保留已完成内容", fmt.Sprintf("某个内容块渲染失败。已保留 %d/%d 个完整块，页面结构仍然完整。", completed, total)
	case ReasonRestart:
		return "实例重启前没有写完", fmt.Sprintf("上一个实例退出时只完成 %d/%d 个块。两台实例共用同一份结论，当前实例可以继续。", completed, total)
	case ReasonStoreError:
		return "共享结论写入失败", fmt.Sprintf("进度未能可靠写入共享存储。本次已完成 %d/%d 个块，请稍后重试。", completed, total)
	default:
		return "上次页面没有写完", fmt.Sprintf("已保留 %d/%d 个完整内容块，下一次打开会从断点继续。", completed, total)
	}
}

func writeStatusPanel(w io.Writer, cp *Checkpoint) error {
	productPath := url.PathEscape(cp.ProductID)
	if cp.State == StateComplete {
		_, err := fmt.Fprintf(w, `<aside class="status-banner" data-detail-state="complete" data-completed="%d" data-total="%d">
  <p class="status-title">页面已完整生成</p>
  <p class="status-body">已收齐 %d/%d 个内容块，最终页面结论已保存，其他实例刷新会读到同一份结果。</p>
  <div class="actions">
    <a class="button secondary" href="/products/%s/stream?restart=1">重新渲染</a>
  </div>
</aside>
`, cp.NextIndex, cp.TotalBlocks, cp.NextIndex, cp.TotalBlocks, productPath)
		return err
	}

	title, body := interruptionCopy(cp)
	_, err := fmt.Fprintf(w, `<aside class="status-banner" data-detail-state="incomplete" data-reason="%s" data-completed="%d" data-total="%d">
  <p class="status-title">%s</p>
  <p class="status-body">%s</p>
  <div class="actions">
    <a class="button" href="/products/%s/stream?resume=1">继续加载剩余块</a>
    <a class="button secondary" href="/products/%s/checkpoint">查看断点结论</a>
  </div>
</aside>
`, cp.Reason, cp.CompletedBlocks(), cp.TotalBlocks, templ.EscapeString(title), templ.EscapeString(body), productPath, productPath)
	return err
}

// RenderPage writes a complete, always-closed HTML page for a checkpoint.
func RenderPage(w io.Writer, productID string, cp *Checkpoint) error {
	if cp == nil {
		return RenderLanding(w, productID)
	}
	if err := writePageHead(w, productID); err != nil {
		return err
	}
	if err := writeStatusPanel(w, cp); err != nil {
		return err
	}
	if err := writeBlocks(w, cp); err != nil {
		return err
	}
	return writePageFooter(w)
}

// RenderPageString returns the complete HTML document for a checkpoint.
func RenderPageString(productID string, cp *Checkpoint) (string, error) {
	var builder strings.Builder
	if err := RenderPage(&builder, productID, cp); err != nil {
		return "", err
	}
	return builder.String(), nil
}

// RenderLanding writes the initial page shown before a product has a checkpoint.
func RenderLanding(w io.Writer, productID string) error {
	if err := writePageHead(w, productID); err != nil {
		return err
	}
	productPath := url.PathEscape(productID)
	if _, err := fmt.Fprintf(w, `<aside class="status-banner" data-detail-state="idle">
  <p class="status-title">商品详情尚未开始渲染</p>
  <p class="status-body">页面按内容块逐块计算和发送；断开、超时或重启都会保留已经完成的结论。</p>
  <div class="actions">
    <a class="button" href="/products/%s/stream">开始分块渲染</a>
  </div>
</aside>
`, productPath); err != nil {
		return err
	}
	return writePageFooter(w)
}
