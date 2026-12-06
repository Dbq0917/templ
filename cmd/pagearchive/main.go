// Command pagearchive runs the two-layer full-page archive demo.
//
// Start two processes with the same -root directory (a shared volume in a
// real deployment) and different -addr/-instance-id values to simulate the two
// machines rotating over the same article catalog:
//
//	go run ./cmd/pagearchive -addr 127.0.0.1:18091 -instance machine-a -root /tmp/pagearchive-demo
//	go run ./cmd/pagearchive -addr 127.0.0.1:18092 -instance machine-b -root /tmp/pagearchive-demo
//
// Then probe http://127.0.0.1:18091/articles/1001 and
// http://127.0.0.1:18092/articles/1001; the response header X-Page-Source
// shows rendered/base/warm/merged.
package main

import (
	"context"
	"flag"
	"fmt"
	"html"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path"
	"strings"
	"syscall"
	"time"

	"github.com/a-h/templ/pagearchive"
)

const demoArticleHost = "https://content.example"

func main() {
	addr := flag.String("addr", "127.0.0.1:18091", "HTTP listen address")
	root := flag.String("root", "/tmp/pagearchive-demo-root", "Shared base-archive directory (same for all machines)")
	instanceID := flag.String("instance-id", "", "Machine instance identifier (default hostname-pid)")
	workers := flag.Int("workers", pagearchive.DefaultWorkers, "Bounded preheat worker count")
	maxPages := flag.Int("max-pages", pagearchive.DefaultMaxEntries, "Maximum canonical pages before oldest eviction")
	renderDelay := flag.Duration("render-delay", 40*time.Millisecond, "Simulated assembly time per page")
	importLegacy := flag.String("import-legacy", "", "Optional early monolithic archive file to import at startup")
	preheatIDs := flag.String("preheat", "", "Comma-separated article ids or URLs to preheat at startup")
	flag.Parse()

	if *workers <= 0 || *maxPages <= 0 || *renderDelay < 0 {
		log.Fatal("workers and max-pages must be positive; render-delay must be non-negative")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	archive, err := pagearchive.New(pagearchive.Config{
		Root:       *root,
		Renderer:   demoRenderer(*renderDelay),
		InstanceID: *instanceID,
		Workers:    *workers,
		MaxEntries: *maxPages,
		Logger:     slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})),
	})
	if err != nil {
		log.Fatalf("create pagearchive: %v", err)
	}
	defer func() { _ = archive.Close() }()

	if *importLegacy != "" {
		report, err := archive.ImportLegacyFile(ctx, *importLegacy)
		if err != nil {
			log.Fatalf("import legacy archive %s: %v", *importLegacy, err)
		}
		log.Printf("legacy import: total=%d new=%d updated=%d merged=%d skipped=%d truncated=%v evicted=%d",
			report.Total, report.New, report.Updated, report.Merged, report.Skipped, report.Truncated, report.Evicted)
	}

	if *preheatIDs != "" {
		urls := splitPreheatTokens(*preheatIDs)
		report, err := archive.Preheat(ctx, urls)
		if err != nil {
			log.Printf("startup preheat ended with error: %v", err)
		} else {
			log.Printf("startup preheat done: succeeded=%d failed=%d order=%v",
				report.Succeeded, report.Failed, archive.Queue().Order())
		}
	}

	mux := http.NewServeMux()
	archive.RegisterRoutes(mux)
	mux.HandleFunc("GET /articles/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rawURL := demoArticleURL(id)
		snapshot, source, ensureErr := archive.Ensure(r.Context(), rawURL)
		if ensureErr != nil {
			http.Error(w, "archive prepare failed: "+ensureErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("X-Page-Archive", "pagearchive")
		w.Header().Set("X-Page-Source", string(source))
		w.Header().Set("X-Page-Key", snapshot.Key)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(snapshot.HTML))
	})

	server := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	serverErrors := make(chan error, 1)
	go func() {
		log.Printf("pagearchive demo listening on http://%s (instance=%s root=%s workers=%d cap=%d)",
			*addr, archive.InstanceID(), *root, *workers, *maxPages)
		log.Printf("  article:  http://%s/articles/1001", *addr)
		log.Printf("  api:      http://%s/healthz  http://%s/stats  http://%s/queue", *addr, *addr, *addr)
		serverErrors <- server.ListenAndServe()
	}()

	select {
	case <-ctx.Done():
		log.Printf("shutdown signal received; draining")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			log.Printf("http shutdown: %v", err)
		}
	case err := <-serverErrors:
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}
}

func splitPreheatTokens(value string) []string {
	parts := strings.Split(value, ",")
	urls := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "://") {
			urls = append(urls, part)
		} else {
			urls = append(urls, demoArticleURL(part))
		}
	}
	return urls
}

func demoArticleURL(id string) string {
	return demoArticleHost + "/articles/" + id
}

// articleIDFromURL extracts a stable article id from a demo/content URL.
func articleIDFromURL(rawURL string) string {
	normalized := strings.TrimSpace(rawURL)
	if idx := strings.Index(normalized, "://"); idx >= 0 {
		normalized = normalized[idx+3:]
	}
	normalized = strings.TrimPrefix(normalized, "/")
	segments := strings.Split(normalized, "/")
	for i, segment := range segments {
		if segment == "articles" && i+1 < len(segments) {
			return segments[i+1]
		}
	}
	if len(segments) > 0 {
		last := segments[len(segments)-1]
		if last != "" {
			return last
		}
	}
	return fmt.Sprintf("page-%x", len(rawURL))
}

// demoRenderer simulates the expensive full-page assembly of a content article.
// The returned HTML is deterministic for a given URL (no clock or instance id
// in the body), so two machines assembling the same article produce equal
// checksums and the base layer merges the duplicate.
func demoRenderer(delay time.Duration) pagearchive.RenderFunc {
	return func(ctx context.Context, rawURL string) (pagearchive.Page, error) {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-ctx.Done():
				return pagearchive.Page{}, ctx.Err()
			}
		}
		id := articleIDFromURL(rawURL)
		return pagearchive.Page{
			URL:   rawURL,
			Title: fmt.Sprintf("示例文章 %s", id),
			HTML:  renderDemoArticle(id, rawURL),
		}, nil
	}
}

func renderDemoArticle(id, rawURL string) string {
	id = html.EscapeString(id)
	rawURL = html.EscapeString(rawURL)
	slug := path.Base(rawURL)
	if slug == "/" || slug == "." {
		slug = id
	}
	var builder strings.Builder
	builder.WriteString(`<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>示例文章 `)
	builder.WriteString(id)
	builder.WriteString(`</title>
<style>
body{margin:0;background:#f5f6f8;color:#1f2329;font:16px/1.8 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif}
.article{max-width:760px;margin:0 auto;padding:32px 20px 64px;background:#fff;min-height:100vh}
.meta{color:#86909c;font-size:13px;margin-bottom:20px}
h1{font-size:28px;line-height:1.35;margin:0 0 12px}
p{margin:0 0 18px}
.tag{display:inline-block;background:#e8f3ff;color:#165dff;border-radius:999px;padding:2px 12px;font-size:12px;margin-right:8px}
footer{margin-top:36px;padding-top:16px;border-top:1px solid #e5e6eb;color:#86909c;font-size:12px}
</style>
</head>
<body>
<article class="article" data-article-id="`)
	builder.WriteString(id)
	builder.WriteString(`" data-source-url="`)
	builder.WriteString(rawURL)
	builder.WriteString(`">
  <div class="meta"><span class="tag">内容站</span>整页留份 · pagearchive 底本渲染</div>
  <h1>示例文章 `)
	builder.WriteString(id)
	builder.WriteString(`</h1>
  <p>这是文章 `)
	builder.WriteString(id)
	builder.WriteString(` 的完整页面正文。地址 `)
	builder.WriteString(rawURL)
	builder.WriteString(` 被规范化为归档键 `)
	builder.WriteString(pagearchive.MustCanonicalURL(rawURL))
	builder.WriteString(`，两台机器取到的是同一份归拢后的底本。</p>
  <p>预热批次按到达顺序进入 FIFO 队列，由有界 worker 拼页；拼好的整页经临时文件加原子改名写入持久底本，进程被掐也只会留下可清理的临时文件，半截内容永远不会被当成正文送出。</p>
  <p>重启之后，已经预热过的页面直接从底本读取，第一波请求不必重新拼页；归档份数超过上限时，到达最早的页面会先被剔出。早期单个档装全部页面的旧格式，可以通过导入器迁移进这套两层结构。</p>
  <p>文章标识：`)
	builder.WriteString(slug)
	builder.WriteString(`。本文档由 demo 渲染器确定性生成，同一地址在任意机器上拼出的正文校验和一致，重复提交会被归拢为同一条记录。</p>
  <footer>pagearchive demo · article id=`)
	builder.WriteString(id)
	builder.WriteString(`</footer>
</article>
</body>
</html>
`)
	return builder.String()
}
