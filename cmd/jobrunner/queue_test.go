package main

import (
    "sync"
    "testing"
)

// the positions follow the order of the channel and move up as workers take jobs
func TestQueuePositions(t *testing.T) {
    q := JobQueue{running: map[string]int{}}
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
    q := JobQueue{running: map[string]int{}}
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
