# detailstream

`detailstream` is a resumable streaming renderer for server-rendered product
detail pages built with `templ`. It turns the failure modes in a long,
block-by-block page stream into explicit guarantees:

- A disconnected client cancels the render context, so later blocks are not
  computed.
- Every completed block is persisted as a complete HTML fragment before it is
  sent.
- An interrupted attempt is assembled into a valid, styled HTML recovery page
  that shows how many blocks were retained and why the page is incomplete.
- A shared `Store` lets multiple instances read the same checkpoint and resume
  from the next block.
- A bounded handle pool releases every render slot when the request ends,
  including cancellation, timeout, and panic paths.
- A render or checkpoint failure before the first response byte returns a real
  HTTP 500 instead of committing to a partial stream.
- A configurable whole-page deadline turns an overrun into an incomplete
  checkpoint.

## Routes

| Route | Purpose |
| --- | --- |
| `GET /products/{id}/stream` | Streams blocks for a fresh or resumable render. |
| `GET /products/{id}` | Serves the stored complete page or the incomplete recovery page. |
| `GET /products/{id}/checkpoint` | Returns the durable checkpoint as JSON. |
| `GET /healthz` | Returns instance ID and active handle count. |

Use `/products/{id}/stream?resume=1` after a recovery page. Use
`?restart=1` to discard the current checkpoint and render from block zero.

## Usage

```go
store, err := detailstream.NewFileStore("/var/lib/product-detail/checkpoints")
if err != nil {
    log.Fatal(err)
}

blocks := []detailstream.Block{
    detailstream.NewBlock("gallery", "Gallery", func(ctx context.Context, w io.Writer) error {
        return galleryComponent.Render(ctx, w)
    }),
    detailstream.NewBlock("price", "Price", priceComponent),
    // Add the remaining page blocks in display order.
}

service, err := detailstream.New(detailstream.Config{
    Blocks:      blocks,
    Store:       store,
    Pool:        detailstream.NewPool(8),
    PageTimeout: 10 * time.Second,
    InstanceID:  "product-web-1",
})
if err != nil {
    log.Fatal(err)
}

mux := http.NewServeMux()
service.RegisterRoutes(mux)
log.Fatal(http.ListenAndServe(":8080", mux))
```

Block render functions must respect `ctx`. The orchestrator checks the context
between blocks and cancels a derived context on timeout or write failure, but a
block that ignores its context cannot be interrupted mid-function in Go.

The built-in `FileStore` writes one JSON checkpoint per product with a
temp-file rename. Two local processes can share a directory. For separate
machines, implement `Store` with Redis, PostgreSQL, or another shared database;
the service only depends on `Load` and `Save`.

## Demo

Build the demo command:

```bash
go build -o /tmp/productdetail-demo ./cmd/productdetail
```

Start instance A with deliberately slow later blocks:

```bash
/tmp/productdetail-demo \
  --addr 127.0.0.1:18081 \
  --store-dir /tmp/product-detail-store \
  --instance-id instance-a \
  --first-delay 250ms \
  --remaining-delay 2s \
  --timeout 15s
```

In another terminal, connect and close after the fourth block marker:

```bash
python3 - <<'PY'
import socket

sock = socket.create_connection(("127.0.0.1", 18081))
sock.sendall(b"GET /products/p-1001/stream HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
body = b""
while b'data-index="3"' not in body:
    chunk = sock.recv(4096)
    if not chunk:
        break
    body += chunk
sock.close()
PY

Check the durable conclusion and released handle:

```bash
curl -s http://127.0.0.1:18081/products/p-1001/checkpoint | jq '{state, reason, next_index, total_blocks}'
curl -s http://127.0.0.1:18081/healthz
```

Start a second instance using the same checkpoint directory and fast blocks:

```bash
/tmp/productdetail-demo \
  --addr 127.0.0.1:18082 \
  --store-dir /tmp/product-detail-store \
  --instance-id instance-b \
  --first-delay 10ms \
  --remaining-delay 20ms \
  --timeout 5s
```

The second instance serves the same recovery page and can finish the remaining
blocks:

```bash
curl -s http://127.0.0.1:18082/products/p-1001 | grep -E 'data-detail-state|4/11|</html>'
curl -N 'http://127.0.0.1:18082/products/p-1001/stream?resume=1'
curl -s http://127.0.0.1:18082/products/p-1001/checkpoint | jq '{state, next_index}'
```

## Tests

```bash
go test ./detailstream -count=1
```

The tests cover handle release, atomic file checkpoint reopening, HTML closure
and escaping, pre-first-byte 500 behavior, deadline handling, real TCP
disconnect, SIGTERM/restart classification, cross-instance checkpoint sharing,
and resume to completion.
