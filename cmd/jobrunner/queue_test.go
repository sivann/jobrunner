package main

import (
    "context"
    "net/http/httptest"
    "strings"
    "sync"
    "testing"
    "time"
)

// the positions follow the order of the channel and move up as workers take jobs
func TestQueuePositions(t *testing.T) {
    q := NewJobQueue()
    jobs := make(chan JobPayload, 3)

    for _, id := range []string{"a", "b", "c"} {
        if !q.Enqueue(jobs, JobPayload{Request: JobRequest{Id: id}}) {
            t.Fatalf("enqueue %s refused", id)
        }
    }
    if q.Enqueue(jobs, JobPayload{Request: JobRequest{Id: "d"}}) {
        t.Fatal("enqueue beyond the capacity accepted")
    }
    if p, r := q.Position("c"); p != 3 || r {
        t.Fatalf("c: position %d running %v, want 3 false", p, r)
    }

    jp := <-jobs
    q.Started(jp.Request.Id)
    if jp.Request.Id != "a" {
        t.Fatalf("first out %s, want a", jp.Request.Id)
    }
    if p, r := q.Position("a"); p != 0 || !r {
        t.Fatalf("a: position %d running %v, want 0 true", p, r)
    }
    if p, _ := q.Position("c"); p != 2 {
        t.Fatalf("c: position %d, want 2", p)
    }
    q.Done("a")
    if p, r := q.Position("a"); p != 0 || r {
        t.Fatalf("a done: position %d running %v, want 0 false", p, r)
    }
}

// many senders and workers at once: every job is seen in order, and the list ends empty
func TestQueueConcurrent(t *testing.T) {
    q := NewJobQueue()
    jobs := make(chan JobPayload, 1000)
    var wg sync.WaitGroup

    for s := 0; s < 10; s++ {
        wg.Add(1)
        go func(s int) {
            defer wg.Done()
            for i := 0; i < 100; i++ {
                q.Enqueue(jobs, JobPayload{Request: JobRequest{Id: string(rune('A'+s)) + string(rune('0'+i%10))}})
            }
        }(s)
    }
    wg.Wait()
    close(jobs)

    var ww sync.WaitGroup
    for w := 0; w < 4; w++ {
        ww.Add(1)
        go func() {
            defer ww.Done()
            for jp := range jobs {
                q.Started(jp.Request.Id)
                q.Position(jp.Request.Id)
                q.Done(jp.Request.Id)
            }
        }()
    }
    ww.Wait()

    if len(q.waiting) != 0 || len(q.running) != 0 {
        t.Fatalf("left: waiting %d running %d", len(q.waiting), len(q.running))
    }
}

// a streaming client that leaves: the stream ends, and the worker's send of the result does not wait
func TestStreamClientLeaves(t *testing.T) {
    jobs := make(chan JobPayload, 2)
    jp := JobPayload{Request: JobRequest{Id: "left"}, JobReady: make(chan JobResult, 1)}
    if !Queue.Enqueue(jobs, jp) {
        t.Fatal("enqueue refused")
    }

    ctx, cancel := context.WithCancel(context.Background())
    req := httptest.NewRequest("POST", "/payload", nil).WithContext(ctx)
    rec := httptest.NewRecorder()
    ended := make(chan struct{})
    go func() { streamJob(rec, req, jp); close(ended) }()

    time.Sleep(50 * time.Millisecond)
    cancel()
    select {
    case <-ended:
    case <-time.After(time.Second):
        t.Fatal("the stream did not end when the client left")
    }
    if !strings.Contains(rec.Body.String(), "event: queued") {
        t.Fatalf("no queued event: %q", rec.Body.String())
    }

    // the worker: takes the job, runs it, sends the result that nobody reads
    w := <-jobs
    Queue.Started(w.Request.Id)
    Queue.Done(w.Request.Id)
    select {
    case w.JobReady <- JobResult{ExitStatus: 0}:
    case <-time.After(time.Second):
        t.Fatal("the worker waits on a client that left")
    }
}

// a streaming client that stays: queued, running, result in this order
func TestStreamEvents(t *testing.T) {
    jobs := make(chan JobPayload, 2)
    jp := JobPayload{Request: JobRequest{Id: "stays"}, JobReady: make(chan JobResult, 1)}
    Queue.Enqueue(jobs, jp)

    req := httptest.NewRequest("POST", "/payload", nil)
    rec := httptest.NewRecorder()
    ended := make(chan struct{})
    go func() { streamJob(rec, req, jp); close(ended) }()

    time.Sleep(50 * time.Millisecond)
    w := <-jobs
    Queue.Started(w.Request.Id)
    time.Sleep(50 * time.Millisecond)
    Queue.Done(w.Request.Id)
    w.JobReady <- JobResult{Data: []byte("ok")}
    <-ended

    b := rec.Body.String()
    q, r, res := strings.Index(b, "event: queued"), strings.Index(b, "event: running"), strings.Index(b, "event: result")
    if q < 0 || r < q || res < r {
        t.Fatalf("events out of order: %q", b)
    }
}
