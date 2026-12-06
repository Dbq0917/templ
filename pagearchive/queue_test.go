package pagearchive

import (
	"context"
	"testing"
	"time"
)

func TestQueueEnqueueBatchPreservesArrivalOrder(t *testing.T) {
	q := NewQueue()
	urls := []string{"https://x/a", "https://x/b", "https://x/c", "https://x/d"}
	jobs := q.EnqueueBatch(urls)
	if len(jobs) != 4 {
		t.Fatalf("expected 4 jobs, got %d", len(jobs))
	}
	for i, job := range jobs {
		if job.Seq != int64(i+1) {
			t.Fatalf("job %d seq = %d, want %d", i, job.Seq, i+1)
		}
	}
	if got := q.Order(); len(got) != len(urls) {
		t.Fatalf("order length = %d", len(got))
	} else {
		for i, want := range urls {
			if got[i] != want {
				t.Fatalf("Order()[%d] = %q, want %q (arrival order)", i, got[i], want)
			}
		}
	}
}

func TestQueuePopIsFIFOAndLifecycle(t *testing.T) {
	q := NewQueue()
	q.Enqueue("https://x/1")
	q.Enqueue("https://x/2")

	first := q.Pop()
	if first == nil || first.URL != "https://x/1" {
		t.Fatalf("first Pop = %+v, want oldest", first)
	}
	if first.Status != JobRunning || first.Attempts != 1 {
		t.Fatalf("popped job status = %s attempts=%d", first.Status, first.Attempts)
	}
	second := q.Pop()
	if second == nil || second.URL != "https://x/2" {
		t.Fatalf("second Pop = %+v, want second", second)
	}
	if job := q.Pop(); job != nil {
		t.Fatalf("Pop on empty queue = %+v, want nil", job)
	}

	q.Finish(first, ServeRendered, nil)
	select {
	case <-first.Done():
	case <-time.After(time.Second):
		t.Fatal("finished job did not close Done channel")
	}
	if first.Status != JobDone || first.Outcome != string(ServeRendered) {
		t.Fatalf("first job not done correctly: %+v", first)
	}

	q.Finish(second, "", assertErr("boom"))
	if second.Status != JobFailed || second.Error != "boom" {
		t.Fatalf("second job not failed correctly: %+v", second)
	}
	pending, running, done, failed := q.Counts()
	if pending != 0 || running != 0 || done != 1 || failed != 1 {
		t.Fatalf("counts = pending %d running %d done %d failed %d", pending, running, done, failed)
	}
}

func TestQueueCoalescesActiveDuplicateURL(t *testing.T) {
	q := NewQueue()
	first, createdFirst := q.Enqueue("https://x/same")
	if !createdFirst {
		t.Fatal("first enqueue should create")
	}
	second, createdSecond := q.Enqueue("https://x/same")
	if createdSecond {
		t.Fatal("duplicate active URL should not create a second job")
	}
	if first != second {
		t.Fatal("duplicate enqueue must return the existing job")
	}
	if len(q.Snapshot()) != 1 {
		t.Fatalf("queue should hold one job, got %d", len(q.Snapshot()))
	}

	job := q.Pop()
	q.Finish(job, ServeBase, nil)
	// After completion the slot is released; a new enqueue creates a fresh job.
	again, created := q.Enqueue("https://x/same")
	if !created || again == first {
		t.Fatal("a completed URL can be enqueued again as a new job")
	}
}

func TestQueueWaitIdle(t *testing.T) {
	q := NewQueue()
	q.Enqueue("https://x/1")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		job := q.Pop()
		time.Sleep(20 * time.Millisecond)
		q.Finish(job, ServeWarm, nil)
	}()
	if err := q.WaitIdle(ctx); err != nil {
		t.Fatalf("WaitIdle: %v", err)
	}
}

type assertErr string

func (e assertErr) Error() string { return string(e) }
