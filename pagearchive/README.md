# pagearchive

内容站「每篇文章整页留份、按地址收进一份底本」的两层重搭实现（Go，仅依赖标准库）。

旧结构把所有问题叠在一层里：第一波请求全压现算、预热几十页一起 fan-out 把机器吃满；
进程重启后预热结果丢失，冷启动头一波又得拼一遍；写一半进程被掐，半截文件被当正文送出；
早期单个档装全部页面，换代后解不出；两份机器各拼一遍产生重复副本，份数无限涨到十几万、
老页面还留着五六份。`pagearchive` 把这块拆成**两层**：

- **Layer 1 · 预热队列与热层（`queue.go` / `warm.go` / `archive.go`）**：预热批次按到达顺序
  进 FIFO 队列（`Queue.EnqueueBatch` 分配单调序号），有界 worker 池排空（`Config.Workers`，
  默认 4），同一 URL 在进程内 singleflight 合并；拼好的整页交给 Layer 2，并放入按就绪顺序
  排列的 `WarmCache`。
- **Layer 2 · 持久底本（`store.go` / `atomic.go` / `key.go` / `legacy.go`）**：每个规范化地址
  一条完整、带 SHA-256 校验的记录，临时文件 + fsync + 原子 rename 提交；`index.json`
  记录到达序号；跨进程 `flock` 串行化提交；同地址同正文的第二次提交归拢为 `merged`，
  不再产生副本；`MaxEntries` 过顶时按到达序号淘汰最旧页面；`SweepTemp`/`Reconcile`
  清理半截临时文件并修复索引；`ImportLegacy` 导入早期单档。

门面 `Archive` 把两层接成一条读路径：`Ensure` = 热缓存 → 持久底本 → 合并现算 → 原子提交。
冷启动后热缓存为空，但底本里已有完整页面，所以第一波请求走 `base`，**不再重新拼页**。

## 需求与实现对照

| 题目里的要求 | 实现位置与行为 |
| --- | --- |
| 预热过的那批按到达排进队列 | `Queue`：`EnqueueBatch` 按切片顺序分配 `Seq`，`Pop` 永远取最旧 pending；`Preheat` 用有界 worker 按 FIFO 处理；测试 `TestPreheatProcessesBatchInArrivalOrder` 校验渲染顺序。 |
| 几十页一起预热半分钟、机器吃满 | worker 数可配且有上限（`DefaultWorkers=4`、`maxWorkers=64`），不再无界 fan-out；坏单条不拖垮整批（`TestPreheatFailureIsolatedToBadURL`）。 |
| 同一页两台机器各拼一遍得归拢 | 共享同一 `Root`；提交在 `archive.lock`（Unix `flock`）内重读索引与旧记录，SHA-256 相同即 `OutcomeMerged`，保留第一条规范记录、不写新文件；测试 `TestTwoMachinesConcurrentAssemblyIsConsolidated`、`TestStoreTwoMachinesSamePageMergesToOneCopy`、`TestStoreConcurrentDistinctAndDuplicateCommits`。 |
| 冷启动过后头一波不必再拼 | 记录与索引落盘；新建 `Archive` 自动 `SweepTemp`+`Reconcile`+`Prune`；`Ensure` 命中底本返回 `ServeBase` 且渲染器调用 0 次；测试 `TestEnsureReadPathWarmBaseRendered`。 |
| 写一半被掐、半截不当整页用 | 只写 `.tmp-*` 临时文件再原子 rename；读者只按确定性最终文件名读取，且校验 `complete=true`、schema、SHA-256；篡改/截断返回 `ErrCorrupt`；遗留临时文件由 `SweepTemp` 清除；测试 `TestStoreTempFilesAreNeverServedAndSwept`、`TestStoreLoadRejectsTamperedRecord`。 |
| 老的单档能导进来 | `ImportLegacy`/`ImportLegacyFile` 识别 magic 头 `PAGEARCHIVE-LEGACY-V1\n` + JSON 数组，也兼容裸 JSON 数组、`{pages:[...]}` 信封、JSONL、单记录；字段别名 `html/content/body`、`saved_at/savedAt/time`、`machine/instance_id`；截断数组抢救完整前缀；坏条跳过并逐条报告；重复导入幂等（全部 merged）。夹具 `testdata/legacy-v1.archive`，测试 `legacy_test.go`。 |
| 份数过顶就把最旧的剔出去 | `Config.MaxEntries`（默认 `DefaultMaxEntries=10000`）；每次提交后及 `Prune`/启动时按 `IndexEntry.Seq`（到达先后）升序删除最旧记录与文件，计数 `EvictedTotal`；测试 `TestStoreCapEvictsOldestArrivals`、`TestArchiveCapEvictsOldestAfterPreheat`。 |
| 结构拆成两层重搭 | `WarmQueue`/`WarmCache`（Layer 1）与 `BaseStore`（Layer 2）职责分离，`Archive` 门面编排；`doc.go` 有总览。 |

## 目录布局

```
<Root>/
  archive.lock                 # 跨进程排他锁（flock）
  index.json                   # 规范页索引：key -> 元数据、NextSeq、各项计数（原子写）
  pages/
    p-<sha256(key) 前24位>.json   # 一条 Snapshot（完整 HTML + 校验和 + 到达序号 + 版本）
    .tmp-*                     # 写入中的临时文件（崩溃残留，SweepTemp 清理，永不被读取）
```

同一个 `Root` 挂在两台机器共同挂载的共享卷上，即可让两个实例看到同一份底本；
没有共享存储时，把 `BaseStore` 换成 Redis/PostgreSQL 等实现同样的 `Load`/`Commit` 语义即可，
`Archive` 只依赖具体的 `*BaseStore` 入口（本包内直接组合）。

## Go API 快速使用

```go
package main

import (
    "context"
    "log"
    "time"

    "github.com/a-h/templ/pagearchive"
)

func main() {
    arch, err := pagearchive.New(pagearchive.Config{
        Root:       "/var/lib/content/pagearchive", // 两台机器共享目录
        InstanceID: "web-1",
        Workers:    4,            // 预热并发上限
        MaxEntries: 200000,       // 份数天花板，超过按到达最旧淘汰
        Renderer: func(ctx context.Context, rawURL string) (pagearchive.Page, error) {
            html, err := assembleFullArticle(ctx, rawURL) // 你现有的整页拼装
            if err != nil { return pagearchive.Page{}, err }
            return pagearchive.Page{URL: rawURL, Title: titleOf(rawURL), HTML: html}, nil
        },
    })
    if err != nil { log.Fatal(err) }
    defer arch.Close()

    // 同步预热一批（按切片顺序入队、按到达顺序处理）。
    report, _ := arch.Preheat(context.Background(), []string{
        "https://content.example/articles/1001",
        "https://content.example/articles/1002",
    })
    log.Printf("preheated ok=%d failed=%d", report.Succeeded, report.Failed)

    // 请求路径：warm -> base -> 现算。
    snap, source, err := arch.Ensure(context.Background(), "https://content.example/articles/1001")
    _ = snap.HTML // source: warm | base | rendered | merged

    // 迁移早期单档。
    imp, err := arch.ImportLegacyFile(context.Background(), "/data/legacy-all-pages.archive")
    log.Printf("import new=%d merged=%d skipped=%d", imp.New, imp.Merged, imp.Skipped)

    // 可选 HTTP API。
    mux := http.NewServeMux()
    arch.RegisterRoutes(mux)
    log.Fatal(http.ListenAndServe(":8080", mux))
}
```

### HTTP 接口

| 方法与路径 | 说明 |
| --- | --- |
| `GET /page?url=<地址>` | 返回完整 HTML；响应头 `X-Page-Source`（warm/base/rendered/merged）、`X-Page-Key`、`X-Arrival-Seq`、`X-Page-Revision`。 |
| `POST /preheat` | JSON `{"urls":[...],"wait":true}` 或表单 `urls=...`；不带 `wait` 返回 `202` 并由后台 worker 按队列处理。 |
| `GET /queue` | 队列作业（到达顺序、状态、结果）与热层顺序。 |
| `GET /stats` | 两层计数（渲染次数、warm/base 命中、合并数、淘汰数、底本页数与上限）。 |
| `POST /import` | 请求体直接放早期单档字节，返回 `ImportReport`。 |
| `GET /healthz` | 实例 id、worker、队列计数。 |
| `GET /` | 带表单的中文状态页。 |

## 早期单档格式（Legacy V1）

文件首行为 magic `PAGEARCHIVE-LEGACY-V1\n`，其后是一个 JSON 数组，每个元素一篇旧页面：

```json
[
  {
    "url": "https://news.example.com/articles/1",
    "title": "文章标题",
    "html": "<!doctype html>...完整页面...</html>",
    "saved_at": "2025-03-01T08:00:00Z",
    "machine": "old-web-1"
  }
]
```

导入器同时接受 `content`/`body` 作为正文字段、`savedAt`/`time` 作为时间、
`instance_id`/`host` 作为机器字段，也接受没有 magic 的裸数组、`{"pages":[...]}` 信封和 JSONL。
文件尾部被截断时，数组中已经完整的记录会照常导入，`ImportReport.Truncated=true`。

仓库自带一份样例夹具：`pagearchive/testdata/legacy-v1.archive`。

## 可运行双机 Demo

```bash
# 构建（本包与 demo 只依赖标准库）
go build -o /tmp/pagearchive-demo ./cmd/pagearchive

# 机器 A（端口 18091），共享底本目录 /tmp/pagearchive-demo-root
/tmp/pagearchive-demo -addr 127.0.0.1:18091 -instance machine-a \
  -root /tmp/pagearchive-demo-root -workers 4 -render-delay 40ms \
  -import-legacy pagearchive/testdata/legacy-v1.archive &
A_PID=$!

# 机器 B（端口 18092），同一个 -root
/tmp/pagearchive-demo -addr 127.0.0.1:18092 -instance machine-b \
  -root /tmp/pagearchive-demo-root -workers 4 -render-delay 40ms &
B_PID=$!

# A 首次拼页：X-Page-Source: rendered
curl -sS -D - -o /tmp/a1.html --max-time 5 http://127.0.0.1:18091/articles/1001 | grep -i 'X-Page-Source'
# A 再取：warm
curl -sS -D - -o /dev/null --max-time 5 http://127.0.0.1:18091/articles/1001 | grep -i 'X-Page-Source'
# B 直接读到 A 已提交的底本：base（冷启动/另一台机器不必再拼）
curl -sS -D - -o /tmp/b1.html --max-time 5 http://127.0.0.1:18092/articles/1001 | grep -i 'X-Page-Source'

# 按到达顺序预热一批（同步等待）
curl -sS --max-time 10 -X POST http://127.0.0.1:18091/preheat \
  -H 'Content-Type: application/json' \
  -d '{"wait":true,"urls":["https://content.example/articles/2001","https://content.example/articles/2002","https://content.example/articles/2003"]}'

# 队列顺序与统计
curl -sS --max-time 5 http://127.0.0.1:18091/queue
curl -sS --max-time 5 http://127.0.0.1:18091/stats

# 导入早期单档（也可启动时 -import-legacy）
curl -sS --max-time 5 -X POST http://127.0.0.1:18091/import \
  --data-binary @pagearchive/testdata/legacy-v1.archive

kill $A_PID $B_PID
```

验证上限淘汰时，给任一实例加 `-max-pages 3` 后预热超过 3 个地址，`/stats` 中
`base.pages` 恒为 3、`base.evicted_total` 等于被淘汰数，且 `/queue`/`/stats` 可核对留下的是最新到达的页面。

## 测试

```bash
go test ./pagearchive/... -count=1
go test ./pagearchive/... -race -count=1
go vet ./pagearchive/... ./cmd/pagearchive/...
go build ./...
```

测试覆盖：地址规范化、队列 FIFO/合并/等待、原子提交与半截文件、校验和防篡改、
磁盘重启恢复、双机同页归拢、40 路不同键 + 20 路同键并发提交的索引一致性（race 干净）、
上限 FIFO 淘汰、对账修复、legacy 四种格式与截断抢救/幂等导入、冷启动零渲染、
进程内 singleflight、双机并发屏障归拢、预热顺序与失败隔离、HTTP 端到端。
