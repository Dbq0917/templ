package detailstream

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func mustOK(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func mustEqual[T comparable](t *testing.T, got, want T) {
	t.Helper()
	if got != want {
		t.Fatalf("expected %#v, got %#v", want, got)
	}
}

func mustContain(t *testing.T, body, wanted string) {
	t.Helper()
	if !strings.Contains(body, wanted) {
		t.Fatalf("body does not contain %q\nbody:\n%s", wanted, body)
	}
}

func mustNotContain(t *testing.T, body, unwanted string) {
	t.Helper()
	if strings.Contains(body, unwanted) {
		t.Fatalf("body unexpectedly contains %q\nbody:\n%s", unwanted, body)
	}
}

func eventually(t *testing.T, timeout, interval time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(interval)
	}
	t.Fatal("condition was not met before timeout")
}

func testService(t *testing.T, blocks []Block, store Store, timeout time.Duration) *Service {
	t.Helper()
	if store == nil {
		store = NewMemoryStore()
	}
	svc, err := New(Config{
		Blocks:      blocks,
		Store:       store,
		Pool:        NewPool(4),
		PageTimeout: timeout,
		InstanceID:  "test-instance",
	})
	mustOK(t, err)
	if closer, ok := store.(io.Closer); ok {
		t.Cleanup(func() { _ = closer.Close() })
	}
	return svc
}

func fastBlock(index int) Block {
	return NewBlock(
		fmt.Sprintf("block-%02d", index+1),
		fmt.Sprintf("内容块 %02d", index+1),
		func(_ context.Context, w io.Writer) error {
			_, err := fmt.Fprintf(w, `<p class="fast-content">block-%02d content</p>`, index+1)
			return err
		},
	)
}

func matchingFastBlocks() []Block {
	blocks := make([]Block, 11)
	for index := range blocks {
		index := index
		blocks[index] = NewBlock(
			fmt.Sprintf("b-%02d", index+1),
			fmt.Sprintf("断点块-%02d", index+1),
			func(_ context.Context, w io.Writer) error {
				_, err := fmt.Fprintf(w, `<p class="resume-content">resumed-block-%02d</p>`, index+1)
				return err
			},
		)
	}
	return blocks
}

func countSections(body string) int {
	return strings.Count(body, `<section class="detail-block"`)
}

func TestPoolReleasesHandlesAndRejectsWhenFull(t *testing.T) {
	pool := NewPool(1)
	handle, err := pool.Acquire(context.Background())
	mustOK(t, err)
	mustEqual(t, pool.Active(), 1)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = pool.Acquire(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected deadline error, got %v", err)
	}

	handle.Release()
	mustEqual(t, pool.Active(), 0)
	handle.Release()

	next, err := pool.Acquire(context.Background())
	mustOK(t, err)
	defer next.Release()
	mustEqual(t, pool.Active(), 1)
}

func TestFileStoreRoundTripAndReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoints")
	store, err := NewFileStore(path)
	mustOK(t, err)

	now := time.Unix(1700000000, 0).UTC()
	deadline := now.Add(time.Second)
	cp := &Checkpoint{
		SchemaVersion: SchemaVersion,
		ProductID:     "p-1001",
		TotalBlocks:   11,
		NextIndex:     4,
		State:         StateIncomplete,
		Reason:        ReasonDisconnect,
		Blocks: []BlockRecord{{
			Index:      0,
			ID:         "b-01",
			Title:      "主图",
			HTML:       "<p>image</p>",
			RenderedAt: now,
		}},
		Revision:   5,
		InstanceID: "instance-a",
		CreatedAt:  now,
		UpdatedAt:  now,
		DeadlineAt: &deadline,
	}
	mustOK(t, store.Save(context.Background(), cp))

	reopened, err := NewFileStore(path)
	mustOK(t, err)
	got, err := reopened.Load(context.Background(), "p-1001")
	mustOK(t, err)
	if !reflect.DeepEqual(cp, got) {
		t.Fatalf("checkpoint mismatch\nwant: %#v\ngot:  %#v", cp, got)
	}

	_, err = reopened.Load(context.Background(), "missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestRenderPageEscapesAndAlwaysClosesDocument(t *testing.T) {
	cp := &Checkpoint{
		ProductID:   `p-<unsafe>`,
		TotalBlocks: 1,
		NextIndex:   1,
		State:       StateIncomplete,
		Reason:      ReasonDisconnect,
		Blocks: []BlockRecord{{
			Index: 0,
			ID:    `b-"x"`,
			Title: `<strong>title</strong>`,
			HTML:  "<p>trusted block</p>",
		}},
	}
	body, err := RenderPageString(cp.ProductID, cp)
	mustOK(t, err)
	mustContain(t, body, "p-&lt;unsafe&gt;")
	mustContain(t, body, `data-block-id="b-&#34;x&#34;"`)
	mustContain(t, body, "&lt;strong&gt;title&lt;/strong&gt;")
	mustContain(t, body, "<p>trusted block</p>")
	if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
		t.Fatal("rendered page does not end with closing html tag")
	}
	mustEqual(t, countSections(body), 1)
}

func TestStreamBeforeFirstBlockFailureReturns500(t *testing.T) {
	store := NewMemoryStore()
	blocks := []Block{
		NewBlock("bad", "失败块", func(context.Context, io.Writer) error {
			return errors.New("block boom")
		}),
		fastBlock(1),
	}
	svc := testService(t, blocks, store, time.Second)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/products/p-error/stream", nil)
	svc.Handler().ServeHTTP(recorder, request)

	mustEqual(t, recorder.Code, http.StatusInternalServerError)
	mustEqual(t, recorder.Header().Get("Content-Type"), "text/plain; charset=utf-8")
	mustContain(t, recorder.Body.String(), "detail page rendering failed")
	mustNotContain(t, recorder.Body.String(), "<html")

	cp, err := store.Load(context.Background(), "p-error")
	mustOK(t, err)
	mustEqual(t, cp.State, StateIncomplete)
	mustEqual(t, cp.Reason, ReasonRenderError)
	mustEqual(t, cp.NextIndex, 0)
	mustEqual(t, svc.pool.Active(), 0)
}

func TestStreamDeadlineFinalizesIncompleteClosedPage(t *testing.T) {
	blocks := make([]Block, 11)
	for index := 0; index < 4; index++ {
		index := index
		blocks[index] = NewBlock(
			fmt.Sprintf("b-%02d", index+1),
			fmt.Sprintf("快速块-%02d", index+1),
			func(_ context.Context, w io.Writer) error {
				_, err := fmt.Fprintf(w, `<p>fast-%02d</p>`, index+1)
				return err
			},
		)
	}
	for index := 4; index < 11; index++ {
		index := index
		blocks[index] = NewBlock(
			fmt.Sprintf("b-%02d", index+1),
			fmt.Sprintf("慢速块-%02d", index+1),
			func(ctx context.Context, _ io.Writer) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(2 * time.Second):
					return nil
				}
			},
		)
	}
	svc := testService(t, blocks, NewMemoryStore(), 150*time.Millisecond)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/products/p-timeout/stream", nil)
	svc.Handler().ServeHTTP(recorder, request)

	mustEqual(t, recorder.Code, http.StatusOK)
	body := recorder.Body.String()
	for index := 0; index < 4; index++ {
		mustContain(t, body, fmt.Sprintf(`data-index="%d"`, index))
	}
	mustNotContain(t, body, `data-index="4"`)
	mustContain(t, body, `data-detail-state="incomplete"`)
	mustContain(t, body, "超过时间上限")
	if !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
		t.Fatal("timeout response is not a closed HTML page")
	}

	cp, err := svc.store.Load(context.Background(), "p-timeout")
	mustOK(t, err)
	mustEqual(t, cp.State, StateIncomplete)
	mustEqual(t, cp.Reason, ReasonTimeout)
	mustEqual(t, cp.NextIndex, 4)
	mustEqual(t, svc.pool.Active(), 0)
}

func TestStreamLifecycleShutdownMarksRestart(t *testing.T) {
	lifecycle, cancelLifecycle := context.WithCancel(context.Background())
	store := NewMemoryStore()
	t.Cleanup(func() { _ = store.Close() })
	started := make(chan struct{}, 1)
	blocks := []Block{
		NewBlock("slow", "关停中的块", func(ctx context.Context, _ io.Writer) error {
			select {
			case started <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return ctx.Err()
		}),
		fastBlock(1),
	}
	svc, err := New(Config{
		Blocks:      blocks,
		Store:       store,
		Pool:        NewPool(1),
		PageTimeout: 5 * time.Second,
		Lifecycle:   lifecycle,
		InstanceID:  "restart-instance",
	})
	mustOK(t, err)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/products/p-restart/stream", nil).WithContext(lifecycle)
	done := make(chan struct{})
	go func() {
		svc.Handler().ServeHTTP(recorder, request)
		close(done)
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("slow block did not start")
	}
	cancelLifecycle()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("shutdown-canceled stream did not return")
	}

	cp, err := store.Load(context.Background(), "p-restart")
	mustOK(t, err)
	mustEqual(t, cp.State, StateIncomplete)
	mustEqual(t, cp.Reason, ReasonRestart)
	mustEqual(t, cp.NextIndex, 0)
	mustEqual(t, svc.pool.Active(), 0)
}

func TestEndToEndDisconnectSharedStoreAndSecondInstanceResume(t *testing.T) {
	storeDir := t.TempDir()
	storeA, err := NewFileStore(storeDir)
	mustOK(t, err)

	var starts [11]atomic.Int32
	enteredFifth := make(chan struct{}, 1)
	gateBlocks := make([]Block, 0, 11)
	for index := 0; index < 11; index++ {
		index := index
		title := fmt.Sprintf("断点块-%02d", index+1)
		gateBlocks = append(gateBlocks, NewBlock(
			fmt.Sprintf("b-%02d", index+1),
			title,
			func(ctx context.Context, w io.Writer) error {
				starts[index].Add(1)
				if index == 4 {
					select {
					case enteredFifth <- struct{}{}:
					default:
					}
				}
				if index >= 4 {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(5 * time.Second):
						return nil
					}
				}
				_, err := fmt.Fprintf(w, `<p>%s content</p>`, title)
				return err
			},
		))
	}

	svcA := testService(t, gateBlocks, storeA, 5*time.Second)
	serverA := httptest.NewServer(svcA.Handler())
	defer serverA.Close()

	serverURL, err := url.Parse(serverA.URL)
	mustOK(t, err)
	conn, err := net.Dial("tcp", serverURL.Host)
	mustOK(t, err)
	defer conn.Close()

	request := fmt.Sprintf("GET /products/p-1001/stream HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", serverURL.Host)
	_, err = conn.Write([]byte(request))
	mustOK(t, err)

	var received bytes.Buffer
	readBuffer := make([]byte, 4096)
	sawFourthBlock := false
	readDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(readDeadline) {
		_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		n, readErr := conn.Read(readBuffer)
		_, _ = received.Write(readBuffer[:n])
		if bytes.Contains(received.Bytes(), []byte(`data-index="3"`)) {
			sawFourthBlock = true
			break
		}
		if readErr != nil {
			var networkErr net.Error
			if errors.As(readErr, &networkErr) && networkErr.Timeout() {
				continue
			}
			break
		}
	}
	if !sawFourthBlock {
		t.Fatalf("fourth block was not streamed: %s", received.String())
	}
	mustOK(t, conn.Close())

	select {
	case <-enteredFifth:
	case <-time.After(time.Second):
		t.Fatal("the fifth block did not start before cancellation")
	}

	var interrupted *Checkpoint
	eventually(t, 3*time.Second, 10*time.Millisecond, func() bool {
		interrupted, err = storeA.Load(context.Background(), "p-1001")
		return err == nil &&
			interrupted.State == StateIncomplete &&
			interrupted.Reason == ReasonDisconnect &&
			interrupted.NextIndex == 4
	})
	mustEqual(t, starts[4].Load(), int32(1))
	for index := 5; index < 11; index++ {
		mustEqual(t, starts[index].Load(), int32(0))
	}
	eventually(t, time.Second, 5*time.Millisecond, func() bool { return svcA.pool.Active() == 0 })
	serverA.Close()

	storeB, err := NewFileStore(storeDir)
	mustOK(t, err)
	svcB := testService(t, matchingFastBlocks(), storeB, 2*time.Second)
	serverB := httptest.NewServer(svcB.Handler())
	defer serverB.Close()

	snapshotResponse, err := http.Get(serverB.URL + "/products/p-1001")
	mustOK(t, err)
	snapshotBody, err := io.ReadAll(snapshotResponse.Body)
	mustOK(t, err)
	mustOK(t, snapshotResponse.Body.Close())
	mustEqual(t, snapshotResponse.StatusCode, http.StatusOK)
	snapshotText := string(snapshotBody)
	for index := 0; index < 4; index++ {
		mustContain(t, snapshotText, fmt.Sprintf(`data-index="%d"`, index))
		mustContain(t, snapshotText, fmt.Sprintf("断点块-%02d", index+1))
	}
	mustContain(t, snapshotText, `data-detail-state="incomplete"`)
	mustContain(t, snapshotText, "4/11")
	if !strings.HasSuffix(strings.TrimSpace(snapshotText), "</html>") {
		t.Fatal("recovery snapshot is not a closed HTML page")
	}
	mustEqual(t, countSections(snapshotText), 4)

	checkpointResponse, err := http.Get(serverB.URL + "/products/p-1001/checkpoint")
	mustOK(t, err)
	var checkpointJSON Checkpoint
	mustOK(t, json.NewDecoder(checkpointResponse.Body).Decode(&checkpointJSON))
	mustOK(t, checkpointResponse.Body.Close())
	mustEqual(t, checkpointJSON.State, StateIncomplete)
	mustEqual(t, checkpointJSON.NextIndex, 4)

	resumeResponse, err := http.Get(serverB.URL + "/products/p-1001/stream?resume=1")
	mustOK(t, err)
	resumeBody, err := io.ReadAll(resumeResponse.Body)
	mustOK(t, err)
	mustOK(t, resumeResponse.Body.Close())
	mustEqual(t, resumeResponse.StatusCode, http.StatusOK)
	resumeText := string(resumeBody)
	for index := 0; index < 11; index++ {
		mustContain(t, resumeText, fmt.Sprintf(`data-index="%d"`, index))
	}
	mustContain(t, resumeText, `data-detail-state="complete"`)
	mustContain(t, resumeText, "页面已完整生成")
	if !strings.HasSuffix(strings.TrimSpace(resumeText), "</html>") {
		t.Fatal("resume stream is not a closed HTML page")
	}
	mustEqual(t, countSections(resumeText), 11)

	finalCheckpoint, err := storeB.Load(context.Background(), "p-1001")
	mustOK(t, err)
	mustEqual(t, finalCheckpoint.State, StateComplete)
	mustEqual(t, finalCheckpoint.NextIndex, 11)
	mustEqual(t, len(finalCheckpoint.Blocks), 11)
	if finalCheckpoint.CompleteHTML == "" {
		t.Fatal("complete checkpoint has no final HTML document")
	}

	storeC, err := NewFileStore(storeDir)
	mustOK(t, err)
	svcC := testService(t, matchingFastBlocks(), storeC, time.Second)
	recorder := httptest.NewRecorder()
	finalRequest := httptest.NewRequest(http.MethodGet, "/products/p-1001", nil)
	svcC.Handler().ServeHTTP(recorder, finalRequest)
	mustEqual(t, recorder.Code, http.StatusOK)
	mustEqual(t, recorder.Body.String(), finalCheckpoint.CompleteHTML)
}
