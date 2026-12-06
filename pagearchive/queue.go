package pagearchive

import (
	"context"
	"sort"
	"sync"
	"time"
)

// JobStatus is the lifecycle state of one queued preheat/request job.
type JobStatus string

const (
	// JobPending is waiting in arrival order.
	JobPending JobStatus = "pending"
	// JobRunning is being assembled by a worker.
	JobRunning JobStatus = "running"
	// JobDone completed and its page was committed to the base layer.
	JobDone JobStatus = "done"
	// JobFailed ended with an error; the queue keeps draining other jobs.
	JobFailed JobStatus = "failed"
)

// Job is one unit of warming work for one article address.
type Job struct {
	Seq        int64     `json:"seq"`
	URL        string    `json:"url"`
	Key        string    `json:"key,omitempty"`
	EnqueuedAt time.Time `json:"enqueued_at"`
	Status     JobStatus `json:"status"`
	Attempts   int       `json:"attempts"`
	Outcome    string    `json:"outcome,omitempty"`
	Error      string    `json:"error,omitempty"`

	done chan struct{}
}

// Done returns a channel closed when the job reaches a terminal state.
func (j *Job) Done() <-chan struct{} { return j.done }

// JobView is a concurrency-safe value copy of a job for HTTP/statistics.
type JobView struct {
	Seq        int64     `json:"seq"`
	URL        string    `json:"url"`
	Key        string    `json:"key,omitempty"`
	EnqueuedAt time.Time `json:"enqueued_at"`
	Status     JobStatus `json:"status"`
	Attempts   int       `json:"attempts"`
	Outcome    string    `json:"outcome,omitempty"`
	Error      string    `json:"error,omitempty"`
}

func (j *Job) view() JobView {
	return JobView{
		Seq:        j.Seq,
		URL:        j.URL,
		Key:        j.Key,
		EnqueuedAt: j.EnqueuedAt,
		Status:     j.Status,
		Attempts:   j.Attempts,
		Outcome:    j.Outcome,
		Error:      j.Error,
	}
}

// Queue is the layer-one arrival-ordered FIFO. Jobs are assigned a monotonic
// sequence at enqueue time; Pop always returns the oldest pending job.
// Duplicate URLs that are still pending or running are coalesced onto the
// existing job so a batch never queues the same article twice concurrently.
type Queue struct {
	mu      sync.Mutex
	now     func() time.Time
	nextSeq int64
	jobs    []*Job
	active  map[string]*Job
}

// NewQueue creates an empty arrival-ordered queue.
func NewQueue() *Queue {
	return &Queue{
		now:    time.Now,
		active: map[string]*Job{},
	}
}

// Enqueue adds one URL unless an identical job is still pending or running,
// in which case the existing job is returned and created is false.
func (q *Queue) Enqueue(rawURL string) (job *Job, created bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if existing, ok := q.active[rawURL]; ok {
		return existing, false
	}
	q.nextSeq++
	job = &Job{
		Seq:        q.nextSeq,
		URL:        rawURL,
		EnqueuedAt: q.now(),
		Status:     JobPending,
		done:       make(chan struct{}),
	}
	q.jobs = append(q.jobs, job)
	q.active[rawURL] = job
	return job, true
}

// EnqueueBatch enqueues URLs in slice order; sequence numbers follow the
// arrival order of the batch. Duplicates inside or against active jobs are
// coalesced.
func (q *Queue) EnqueueBatch(urls []string) []*Job {
	jobs := make([]*Job, 0, len(urls))
	for _, rawURL := range urls {
		job, _ := q.Enqueue(rawURL)
		jobs = append(jobs, job)
	}
	return jobs
}

// Pop removes and returns the oldest pending job, marking it running. It
// returns nil when no pending job exists.
func (q *Queue) Pop() *Job {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, job := range q.jobs {
		if job.Status == JobPending {
			job.Status = JobRunning
			job.Attempts++
			return job
		}
	}
	return nil
}

// Finish marks a job terminal and releases its coalescing slot.
func (q *Queue) Finish(job *Job, outcome ServeSource, renderErr error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if job == nil {
		return
	}
	if renderErr != nil {
		job.Status = JobFailed
		job.Error = renderErr.Error()
	} else {
		job.Status = JobDone
		job.Outcome = string(outcome)
		job.Error = ""
	}
	if current, ok := q.active[job.URL]; ok && current == job {
		delete(q.active, job.URL)
	}
	close(job.done)
}

// Pending returns the currently pending jobs in arrival order.
func (q *Queue) Pending() []JobView {
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []JobView
	for _, job := range q.jobs {
		if job.Status == JobPending {
			out = append(out, job.view())
		}
	}
	return out
}

// Snapshot returns every job ever enqueued in arrival order.
func (q *Queue) Snapshot() []JobView {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]JobView, 0, len(q.jobs))
	for _, job := range q.jobs {
		out = append(out, job.view())
	}
	return out
}

// Order returns job URLs in arrival sequence order, including finished jobs.
func (q *Queue) Order() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]string, 0, len(q.jobs))
	for _, job := range q.jobs {
		out = append(out, job.URL)
	}
	return out
}

// Counts returns pending, running, done and failed job counts.
func (q *Queue) Counts() (pending, running, done, failed int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, job := range q.jobs {
		switch job.Status {
		case JobPending:
			pending++
		case JobRunning:
			running++
		case JobDone:
			done++
		case JobFailed:
			failed++
		}
	}
	return
}

// ActiveCount returns jobs still pending or running.
func (q *Queue) ActiveCount() int {
	pending, running, _, _ := q.Counts()
	return pending + running
}

// WaitIdle blocks until no job is pending or running, or ctx is canceled.
func (q *Queue) WaitIdle(ctx context.Context) error {
	// Polling keeps the queue free of condition-variable lifetime issues and
	// the check is cheap at this scale.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for q.ActiveCount() > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

// SortViews is a test/helper that sorts job views by sequence.
func SortViews(jobs []JobView) []JobView {
	sorted := append([]JobView(nil), jobs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Seq < sorted[j].Seq })
	return sorted
}
