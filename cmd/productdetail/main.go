package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/a-h/templ/detailstream"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:18081", "HTTP listen address")
	storeDir := flag.String("store-dir", defaultStoreDir(), "Shared checkpoint directory; use the same path for multiple instances")
	instanceID := flag.String("instance-id", "", "Instance identifier used in checkpoints")
	productID := flag.String("product", "p-1001", "Demo product identifier")
	pageTimeout := flag.Duration("timeout", 12*time.Second, "Whole-page rendering deadline")
	firstDelay := flag.Duration("first-delay", 20*time.Millisecond, "Delay for blocks one through four")
	remainingDelay := flag.Duration("remaining-delay", 120*time.Millisecond, "Delay for blocks five through eleven")
	maxActive := flag.Int("max-active", 8, "Maximum concurrent streaming handles")
	flag.Parse()

	if !detailstream.ValidProductID(*productID) {
		log.Fatalf("invalid product ID %q", *productID)
	}
	if *remainingDelay < 0 || *firstDelay < 0 || *pageTimeout <= 0 || *maxActive <= 0 {
		log.Fatal("timeout and delay values must be non-negative and limits must be positive")
	}

	appContext, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	store, err := detailstream.NewFileStore(*storeDir)
	if err != nil {
		log.Fatal(err)
	}
	svc, err := detailstream.New(detailstream.Config{
		Blocks:      demoBlocks(*productID, *firstDelay, *remainingDelay),
		Store:       store,
		Pool:        detailstream.NewPool(*maxActive),
		PageTimeout: *pageTimeout,
		InstanceID:  *instanceID,
		Lifecycle:   appContext,
	})
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	svc.RegisterRoutes(mux)
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		writeIndex(w, *productID, *addr, *storeDir)
	})

	server := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context {
			return appContext
		},
	}

	serverErrors := make(chan error, 1)
	go func() {
		log.Printf("product detail instance starting: addr=http://%s product=%s store=%s", *addr, *productID, *storeDir)
		log.Printf("stream: http://%s/products/%s/stream", *addr, *productID)
		log.Printf("recovery: http://%s/products/%s", *addr, *productID)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErrors <- err
		}
	}()

	select {
	case err := <-serverErrors:
		log.Fatal(err)
	case <-appContext.Done():
		log.Printf("shutdown signal received; canceling active render requests")
	}

	shutdownContext, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownContext); err != nil {
		log.Printf("graceful shutdown failed: %v; closing connections", err)
		_ = server.Close()
	}
}

func defaultStoreDir() string {
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "templ-product-detail")
	}
	return filepath.Join(os.TempDir(), "templ-product-detail")
}

func demoBlocks(productID string, firstDelay, remainingDelay time.Duration) []detailstream.Block {
	titles := []string{
		"商品主图",
		"价格与优惠",
		"库存与配送",
		"规格选择",
		"商品参数",
		"图文详情",
		"用户评价",
		"售后保障",
		"配送说明",
		"推荐商品",
		"购买须知",
	}
	blocks := make([]detailstream.Block, 0, len(titles))
	for index, title := range titles {
		delay := remainingDelay
		if index < 4 {
			delay = firstDelay
		}
		blockIndex := index
		blocks = append(blocks, detailstream.NewBlock(
			fmt.Sprintf("block-%02d", index+1),
			title,
			func(ctx context.Context, w io.Writer) error {
				if delay > 0 {
					select {
					case <-time.After(delay):
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				_, err := io.WriteString(w, demoBlockHTML(productID, blockIndex, title))
				return err
			},
		))
	}
	return blocks
}

func demoBlockHTML(productID string, index int, title string) string {
	now := time.Now().Format("15:04:05.000")
	return fmt.Sprintf(`<p>商品 <strong>%s</strong> 的第 %d/11 块「%s」已计算完成，时间 %s。</p>
<div class="product-grid">
  <div class="metric"><strong>%d</strong><span>块序号</span></div>
  <div class="metric"><strong>11</strong><span>页面总块数</span></div>
  <div class="metric"><strong>%s</strong><span>商品编号</span></div>
</div>`, productID, index+1, title, now, index+1, productID)
}

func writeIndex(w http.ResponseWriter, productID, addr, storeDir string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>detailstream demo</title>
<style>body{margin:0;background:#f5f6f8;color:#1f2329;font:15px/1.7 system-ui,"PingFang SC","Microsoft YaHei",sans-serif}.wrap{max-width:760px;margin:48px auto;padding:0 16px}.card{background:#fff;border:1px solid #e5e6eb;border-radius:12px;padding:20px;margin-bottom:14px}a{color:#165dff}code{background:#f2f3f5;padding:2px 6px;border-radius:6px}</style>
</head>
<body>
<main class="wrap">
  <h1>可恢复商品详情流</h1>
  <section class="card">
    <p>当前实例：<code>%s</code><br>共享检查点目录：<code>%s</code></p>
    <ul>
      <li><a href="/products/%s/stream">打开流式详情页</a>（11 块，逐块发送并刷新）</li>
      <li><a href="/products/%s">查看当前结论/恢复页</a></li>
      <li><a href="/products/%s/checkpoint">查看共享断点 JSON</a></li>
      <li><a href="/healthz">查看句柄占用</a></li>
    </ul>
  </section>
  <section class="card">
    <p>复现断连：流式请求读到第 4 块后中断 curl，再打开恢复页或启动第二个实例并使用同一 <code>--store-dir</code>。</p>
  </section>
</main>
</body>
</html>`, addr, storeDir, productID, productID, productID)
}
