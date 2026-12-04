/* sivann 2024 */

package main

import (
    "bytes"
    "encoding/json"
    "fmt"
    "log"
    "log/slog"
    "net/http"
    "os"
    "os/exec"
    "strconv"
    "sync"
    "sync/atomic"
    "time"
    "strings"

    "github.com/prometheus/client_golang/prometheus"
    "github.com/prometheus/client_golang/prometheus/promhttp"
)

type JobRequest struct {
    Data   []byte `json:"data"`
    Id     string `json:"id"`
}

type JobResult struct {
    Data       []byte  `json:"data"`
    Wid        int     `json:"worker_id"`
    ElapsedSec float64 `json:"elapsed_sec"`
    ExitStatus int     `json:"exit_status"`
    Output     []byte  `json:"output"`
    Error      []byte  `json:"error"`
}

type StatusResponse struct {
    QueuedJobs    int    `json:"queued_jobs"`
    RunningJobs   int64  `json:"running_jobs"`
    QueueCapacity int    `json:"queue_capacity"`
    TotalJobs     uint64 `json:"total_jobs"`
}

// the status of one job, for /status?id=: its place in the queue (1 = the next a worker takes), 0 when it runs or is
// unknown (done, or never sent); the totals as in StatusResponse
type JobStatusResponse struct {
    Id       string `json:"id"`
    Position int    `json:"position"`
    Running  bool   `json:"running"`
    StatusResponse
}

type metrics struct {
    QueuedJobs    prometheus.Gauge
    RunningJobs   prometheus.Gauge
    QueueCapacity prometheus.Gauge
    TotalJobs   *prometheus.CounterVec
    JobDuration *prometheus.SummaryVec
}

// job payload includes the input request, and a channel to wait for the worker to write the result to
type JobPayload struct {
    Request  JobRequest
    JobReady chan JobResult
    Queued   time.Time // when the payload handler put it in the queue
    Remote   string    // the client address, for the log
}

var (
    NumWorkers        = 3 //os.Getenv("JOBRUNNER_NUM_WORKERS")
    JobQueueCap       = 0 // jobs waiting for a worker: JOBRUNNER_QUEUE_CAPACITY, else 10 per worker (set in main)
    HttpListenAddress = "127.0.0.1"
    HttpListenPort    = "8080"
    TotalJobs         = uint64(0)
    RunningJobs       = int64(0) // jobs a worker is running now (atomic)
    JrPassword        = ""
    Version           = "dev" // set by the build: -ldflags "-X main.Version=$(git describe --tags)"
)


func exitCode(err error) int {
    if e, ok := err.(interface{ ExitCode() int }); ok {
        return e.ExitCode()
    }
    return 0
}

// rounds to 2 decimals, for the log
func round2(f float64) float64 {
    return float64(int64(f*100+0.5)) / 100
}

// removes a temp file of a job; a failure is logged (a file left behind holds the data of the job)
func removeTemp(fn string) {
    if err := os.Remove(fn); err != nil && !os.IsNotExist(err) {
        slog.Error("removeTemp: could not remove temp file", "file", fn, "error", err)
    }
}

func Infof(format string, args ...any) {
    slog.Default().Info(fmt.Sprintf(format, args...))
}

func PrometheusMetrics(reg prometheus.Registerer) *metrics {
    m := &metrics{
        QueuedJobs: prometheus.NewGauge(prometheus.GaugeOpts{
            Name: "queued_jobs",
            Help: "Jobs queued in worker queue.",
        }),
        RunningJobs: prometheus.NewGauge(prometheus.GaugeOpts{
            Name: "running_jobs",
            Help: "Jobs a worker is running now.",
        }),
        QueueCapacity: prometheus.NewGauge(prometheus.GaugeOpts{
            Name: "queue_capacity",
            Help: "Jobs the queue holds; a job beyond it is refused.",
        }),
        TotalJobs: prometheus.NewCounterVec(
            prometheus.CounterOpts{
                Name: "total_jobs",
                Help: "Number of jobs started, per worker.",
            },
            []string{"worker_id"}, //labels
        ),
        JobDuration: prometheus.NewSummaryVec(
            prometheus.SummaryOpts{
                Name: "job_duration",
                Help: "Job duration in float seconds, per worker.",
            },
            []string{"worker_id"}, //labels
        ),
    }
    reg.MustRegister(m.QueuedJobs)
    reg.MustRegister(m.RunningJobs)
    reg.MustRegister(m.QueueCapacity)
    reg.MustRegister(m.TotalJobs)
    reg.MustRegister(m.JobDuration)
    return m
}

// the order of the jobs in the jobs channel, which a channel does not show: the ids waiting, in the order they went in,
// and the ids a worker runs; a job enters the list and the channel under the same lock, so the order is the same
type JobQueue struct {
    mu      sync.Mutex
    waiting []string
    running map[string]int // id -> workers running a job with this id (ids come from the clients and may repeat)
    changed chan struct{}  // closed (and replaced) when the order changes: wakes the streams of /payload
}

var Queue = NewJobQueue()

// makes an empty queue; takes nothing, returns it
func NewJobQueue() *JobQueue {
    return &JobQueue{running: map[string]int{}, changed: make(chan struct{})}
}

// wakes everyone waiting on Changed(); called under the lock
func (q *JobQueue) notify() {
    close(q.changed)
    q.changed = make(chan struct{})
}

// a channel that closes at the next change of the order; takes nothing, returns it
func (q *JobQueue) Changed() <-chan struct{} {
    q.mu.Lock()
    defer q.mu.Unlock()
    return q.changed
}

// puts a job in the channel and its id in the list, if the channel has room; takes the channel and the job, returns
// false when the queue is full. Under the lock the send does not block: only this function sends, and it checked the room
func (q *JobQueue) Enqueue(jobs chan JobPayload, jp JobPayload) bool {
    q.mu.Lock()
    defer q.mu.Unlock()

    if len(jobs) >= cap(jobs) {
        return false
    }

    q.waiting = append(q.waiting, jp.Request.Id)
    jobs <- jp
    q.notify()
    return true
}

// a worker took the job with this id from the channel: it leaves the waiting list and counts as running; takes the id
func (q *JobQueue) Started(id string) {
    q.mu.Lock()
    defer q.mu.Unlock()

    for i, w := range q.waiting {
        if w == id {
            q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
            break
        }
    }
    q.running[id]++
    q.notify()
}

// the worker finished the job with this id; takes the id
func (q *JobQueue) Done(id string) {
    q.mu.Lock()
    defer q.mu.Unlock()

    q.running[id]--
    if q.running[id] <= 0 {
        delete(q.running, id)
    }
}

// where the job with this id is: its place in the waiting list (1 = next, 0 = not waiting), and whether it runs;
// takes the id, returns both
func (q *JobQueue) Position(id string) (int, bool) {
    q.mu.Lock()
    defer q.mu.Unlock()

    for i, w := range q.waiting {
        if w == id {
            return i + 1, false
        }
    }
    return 0, q.running[id] > 0
}

// writes one server-sent event and sends it at once; takes the writer, the event name and its data (one line), returns
// the write error (e.g. the client left)
func writeEvent(w http.ResponseWriter, event string, data []byte) error {
    if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data); err != nil {
        return err
    }
    if fl, ok := w.(http.Flusher); ok {
        fl.Flush()
    }
    return nil
}

// the answer of /payload as a stream (Accept: text/event-stream): "queued" with the position whenever it changes,
// "running" when a worker takes the job, "result" with the same JSON as the plain answer, and a comment every 15 s so
// that proxies keep the connection; takes the writer, the request and the queued job, returns when the result is sent
// or the client leaves (the job then still runs, and its result is dropped)
func streamJob(w http.ResponseWriter, r *http.Request, jp JobPayload) {
    id := jp.Request.Id
    w.Header().Set("Content-Type", "text/event-stream")
    w.Header().Set("Cache-Control", "no-cache")
    w.Header().Set("X-Accel-Buffering", "no")
    w.WriteHeader(http.StatusOK)

    ping := time.NewTicker(15 * time.Second)
    defer ping.Stop()
    lastPos, sentRunning := -1, false

    for {
        changed := Queue.Changed() // before reading the position: a change in between closes it, and the loop reads again
        pos, running := Queue.Position(id)
        var err error

        if running && !sentRunning {
            sentRunning = true
            err = writeEvent(w, "running", []byte(fmt.Sprintf(`{"id":%q}`, id)))
        } else if pos > 0 && pos != lastPos {
            lastPos = pos
            err = writeEvent(w, "queued", []byte(fmt.Sprintf(`{"id":%q,"position":%d}`, id, pos)))
        }

        if err != nil {
            slog.Error("streamJob: could not send an event, the client left", "request.Id", id, "client", r.RemoteAddr, "error", err)
            return
        }

        select {
        case jr := <-jp.JobReady:
            jr_j, _ := json.Marshal(jr)
            if err := writeEvent(w, "result", jr_j); err != nil {
                slog.Error("streamJob: could not send the result to the client", "request.Id", id, "client", r.RemoteAddr, "error", err)
            }
            return
        case <-changed:
        case <-ping.C:
            if _, err := fmt.Fprint(w, ": ping\n\n"); err == nil {
                if fl, ok := w.(http.Flusher); ok {
                    fl.Flush()
                }
            }
        case <-r.Context().Done():
            slog.Warn("streamJob: the client left before the result", "request.Id", id, "client", r.RemoteAddr)
            return
        }
    }
}

func ExecuteCommand(wid int, request JobRequest) ([]byte, int, []byte, []byte) {
    var outb, errb bytes.Buffer

    wid_s := strconv.Itoa(wid)
    jr_cmd := os.Getenv("JOBRUNNER_CMD")
    slog.Info("worker", "JOBRUNNER_CMD", jr_cmd)

    slog.Info("ExecuteCommand", "workerId", wid, "command", jr_cmd)

    //create input file
    fnprefix := fmt.Sprintf("jobdata_w_%s_id_%s_",wid_s,request.Id)

    fReq, err := os.CreateTemp("", fnprefix+"req_")
    if err != nil {
        slog.Error("ExecuteCommand: failed to create request temp file", "error", err)
        return []byte{}, -1, []byte(err.Error()), []byte{}
    }

    // closed at once: the command writes and reads them by name, and on Windows a file still open cannot be removed
    // (os.Remove failed silently and every job left its two files in the temp folder, e.g. C:\Windows\SystemTemp)
    fReq.Close()
    defer removeTemp(fReq.Name())

    fRes, err := os.CreateTemp("", fnprefix+"res_")
    if err != nil {
        slog.Error("ExecuteCommand: failed to create response temp file", "error", err)
        return []byte{}, -1, []byte(err.Error()), []byte{}
    }
    fRes.Close()
    defer removeTemp(fRes.Name())

    slog.Info("ExecuteCommand: created temp files", "worker", wid_s,
        "request.Id", request.Id,
        "request_fn", fReq.Name(),
        "response_fn",fRes.Name())

    err = os.WriteFile(fReq.Name(), request.Data,  0666)
    if err != nil {
        slog.Error("ExecuteCommand: failed to write request data into temp file", "error", err)
        return []byte{}, -1, []byte(err.Error()), []byte{}
    }

    //prepare cmd
    cmd := exec.Command(jr_cmd)
    cmd.Env = os.Environ()
    cmd.Env = append(cmd.Env, "JOBRUNNER_WORKER_ID="+strconv.Itoa(wid))
    cmd.Env = append(cmd.Env, "JOBRUNNER_REQUEST_DATA_FN="+fReq.Name())
    cmd.Env = append(cmd.Env, "JOBRUNNER_RESPONSE_DATA_FN="+fRes.Name())
    cmd.Env = append(cmd.Env, "JOBRUNNER_REQUEST_ID="+request.Id)
    cmd.Stdout = &outb
    cmd.Stderr = &errb

    // a job that does not end (e.g. a dialog of the program waiting for a click) is logged every minute
    started := time.Now()
    done := make(chan struct{})
    defer close(done) // the watcher ends with this function, however it returns (even on a panic)
    go func() {
        t := time.NewTicker(60 * time.Second)
        defer t.Stop()
        for {
            select {
            case <-done:
                return
            case <-t.C:
                slog.Warn("ExecuteCommand: job still running", "worker", wid, "request.Id", request.Id,
                    "running_sec", int(time.Since(started).Seconds()))
            }
        }
    }()

    err = cmd.Run()
    if err != nil {
        slog.Error("ExecuteCommand: ignoring cmd.Run() error.", "error", err)
        //return []byte{}, -1, []byte(err.Error())
    }

    exitStatus := exitCode(err)

    output_txt := outb.Bytes()
    error_txt := errb.Bytes()
    Infof("ExecuteCommand: stdout:[%s]\nstderr:[%s]\nexitStatus:[%d]", output_txt, error_txt, exitStatus)
    data, err := os.ReadFile(fRes.Name())
    if err != nil {
        slog.Error("ExecuteCommand: could not read the result file", "worker", wid, "request.Id", request.Id, "file", fRes.Name(), "error", err)
    } else if len(data) == 0 {
        slog.Warn("ExecuteCommand: the command left an empty result", "worker", wid, "request.Id", request.Id, "exit_status", exitStatus)
    }

    Infof("ExecuteCommand: work done, worker=%v request data_length=%d, result data_length=%d res_file=%s\n", wid, len(request.Data), len(data), fRes.Name())

    return data, exitStatus, output_txt, error_txt
}

func worker(wid int, jobs chan JobPayload, m metrics) {
    for {
        jpl := <-jobs
        Queue.Started(jpl.Request.Id)
        slog.Info("worker: received job", "JobPayload.Request.Id", jpl.Request.Id)
        atomic.AddUint64(&TotalJobs, 1)

        start := time.Now()
        m.RunningJobs.Set(float64(atomic.AddInt64(&RunningJobs, 1)))
        result_data, result_status, output_txt, error_txt := ExecuteCommand(wid, jpl.Request)
        m.RunningJobs.Set(float64(atomic.AddInt64(&RunningJobs, -1)))
        Queue.Done(jpl.Request.Id)
        elapsed := time.Since(start)
        m.JobDuration.WithLabelValues(strconv.Itoa(wid)).Observe(float64(elapsed.Seconds()))
        m.TotalJobs.WithLabelValues(strconv.Itoa(wid)).Inc()

        jres := JobResult{Data: result_data, ExitStatus: result_status, Output: output_txt, Error: error_txt, ElapsedSec: elapsed.Seconds(), Wid: wid}

        slog.Info("worker returning data to Jobready channel.", "wid", wid, "result_length", len(result_data))
        // one line per job, for troubleshooting
        slog.Info("job done", "request.Id", jpl.Request.Id, "worker", wid, "client", jpl.Remote,
            "queue_wait_sec", round2(start.Sub(jpl.Queued).Seconds()), "run_sec", round2(elapsed.Seconds()), "queue_length", len(jobs),
            "exit_status", result_status, "request_length", len(jpl.Request.Data), "result_length", len(result_data))
        jpl.JobReady <- jres // return result to payload handler
    }
}

// we wrap the handler in order to pass arguments (jobs)
func payloadHandler(jobs chan JobPayload) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        var jobreq JobRequest

        if r.Method != "POST" {
            w.WriteHeader(http.StatusMethodNotAllowed)
            return
        }

        decoder := json.NewDecoder(r.Body)
        err := decoder.Decode(&jobreq)

        if err != nil {
            slog.Error("payloadHandler: error decoding json", "client", r.RemoteAddr, "error", err)
            w.WriteHeader(http.StatusBadRequest)
            return
        }

        request_jrpass := r.Header.Get("X-JR-PASSWORD")
        if strings.Trim(request_jrpass,"\r\n") != strings.Trim(JrPassword, "\r\n") {
            slog.Warn("payloadHandler: invalid password supplied in X-JR-PASSWORD header", "client", r.RemoteAddr)
            w.WriteHeader(http.StatusUnauthorized)
            w.Write([]byte("Invalid password supplied in X-JR-PASSWORD header\n"))
            return
        }

        //payload is valid even if json keys were missing
        log.Println("payloadHandler: a valid json POST request received")

        // some json validation
        if len(jobreq.Id) == 0 {
            slog.Warn("payloadHandler: json key 'id' missing or empty", "client", r.RemoteAddr)
            w.WriteHeader(http.StatusBadRequest)
            w.Write([]byte("Json key 'id' missing or empty\n"))
            return
        }


        if len(jobreq.Data) == 0 {
            slog.Warn("payloadHandler: json key 'data' missing or empty", "client", r.RemoteAddr, "request.Id", jobreq.Id)
            w.WriteHeader(http.StatusBadRequest)
            w.Write([]byte("Json key 'data' missing or empty\n"))
            return
        }

        /*
        jobid, err := strconv.Atoi(jobreq.Id)
        if err != nil {
            slog.Error("payloadHandler: Job ID not numeric", "error", err)
            w.WriteHeader(http.StatusBadRequest)
            w.Write([]byte("Job ID not numeric\n"))
            return
        }
        */
        jobid := jobreq.Id

        //data seems valid
        // JobReady holds one result: the worker never waits on it, also when a streaming client left
        jp := JobPayload{Request: jobreq, JobReady: make(chan JobResult, 1), Queued: time.Now(), Remote: r.RemoteAddr}

        Infof("payloadHandler: sending job [%v] with request.data length:%d to jobs channel (queue length %d), a worker will pick it up\n", jobid, len(jobreq.Data), len(jobs))

        //send to worker; the capacity (JobQueueCap) is the cap of the channel
        if !Queue.Enqueue(jobs, jp) {
            slog.Error("payloadHandler: denying request, job queue too large.", "queue_length", len(jobs), "jobid", jobid, "client", r.RemoteAddr)
            w.WriteHeader(http.StatusServiceUnavailable)
            fmt.Fprintf(w, "job queue too large (%d)\n", len(jobs))
            return
        }

        if strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
            streamJob(w, r, jp)
            return
        }

        Infof("payloadHandler: waiting worker result on JobReady[%v]\n", jobid)

        //wait for worker
        jr := <-jp.JobReady

        //send the result to client
        jr_j, err := json.Marshal(jr)

        Infof("payloadHandler: returning to client JobReady received from worker, length: %v", len(string(jr_j[:])))
        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(http.StatusOK)
        if _, err := w.Write(jr_j); err != nil {
            // e.g. the client gave up waiting (its timeout) before the job ended
            slog.Error("payloadHandler: could not send the result to the client", "request.Id", jobid, "client", r.RemoteAddr, "error", err)
        }
        fmt.Fprintf(w, "\n")
    }
}
func statusHandler(jobs chan JobPayload) http.HandlerFunc {
    return func(w http.ResponseWriter, r *http.Request) {
        sr := StatusResponse{QueuedJobs: len(jobs), RunningJobs: atomic.LoadInt64(&RunningJobs), QueueCapacity: cap(jobs),
            TotalJobs: atomic.LoadUint64(&TotalJobs)}
        sr_j, _ := json.Marshal(sr)

        // /status?id=<id>: where this job is, with the totals
        if id := r.URL.Query().Get("id"); id != "" {
            pos, running := Queue.Position(id)
            sr_j, _ = json.Marshal(JobStatusResponse{Id: id, Position: pos, Running: running, StatusResponse: sr})
        }

        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(http.StatusOK)
        w.Write(sr_j)
        fmt.Fprintf(w, "\n")
    }
}

func EnvConf(env_varname string, default_value string) string {
    env_value, isset := os.LookupEnv(env_varname)
    if isset {
        shown := env_value
        if strings.Contains(env_varname, "PASSWORD") {
            shown = "(set, not shown)"
        }
        Infof("EnvConf: using  %s=%s env variable.", env_varname, shown)
        return env_value
    } else {
        Infof("EnvConf: %s not set, using default (%s).", env_varname, default_value)
        return default_value
    }
}


func main() {

    //prometheus registry
    preg := prometheus.NewRegistry()
    //register metrics
    m := PrometheusMetrics(preg)

    //jobs channel to send jobs requests from http handlers to workers


    NumWorkers,_ = strconv.Atoi(EnvConf("JOBRUNNER_NUM_WORKERS", strconv.Itoa(NumWorkers)))
    HttpListenPort = EnvConf("JOBRUNNER_HTTP_LISTEN_PORT", HttpListenPort)
    HttpListenAddress = EnvConf("JOBRUNNER_HTTP_LISTEN_ADDRESS", HttpListenAddress)
    JrPassword = EnvConf("JOBRUNNER_PASSWORD", JrPassword)
    JobQueueCap, _ = strconv.Atoi(EnvConf("JOBRUNNER_QUEUE_CAPACITY", strconv.Itoa(NumWorkers*10)))

    //jobs channel to send jobs requests from http handlers to workers; its length is the queue (after the workers
    //count is known: before, the capacity was always 10 x the default 3 workers)
    jobs := make(chan JobPayload, JobQueueCap)
    m.QueueCapacity.Set(float64(cap(jobs)))


    //validate JOBRUNNER_CMD
    jc := os.Getenv("JOBRUNNER_CMD")
    if len(jc) == 0 {
        fmt.Fprintf(os.Stderr, "JOBRUNNER_CMD is empty\n")
        os.Exit(1)
    }
    path, err := exec.LookPath(jc)
    if err != nil {
        log.Fatal("Cannot find command specified in JOBRUNNER_CMD env var:", jc)
    }
    Infof("path for JOBRUNNER_CMD: %s\n", path)

    slog.Info("main: jobrunner", "version", Version, "workers", NumWorkers, "listen", HttpListenAddress+":"+HttpListenPort,
        "queue_capacity", JobQueueCap, "temp_dir", os.TempDir())

    //start worker
    for w := 1; w <= NumWorkers; w++ {
        slog.Info("main: starting worker", "workerID", w)
        go worker(w, jobs, *m)
    }

    go func() {
        http.HandleFunc("/payload", payloadHandler(jobs))
        http.HandleFunc("/status", statusHandler(jobs))
        http.Handle("/metrics", promhttp.HandlerFor(preg, promhttp.HandlerOpts{Registry: preg}))

        slog.Info("Starting listening for payload messages.", "address", HttpListenAddress, "port", HttpListenPort)
        err := http.ListenAndServe(HttpListenAddress+":"+HttpListenPort, nil)
        // it returns only on an error (e.g. the port is taken): exit, so the service manager restarts it instead of
        // a jobrunner that runs without listening
        slog.Error("An error occured while starting payload server, exiting", "error", err)
        os.Exit(1)
    }()

    //loop: the queue length to the metrics every 2 s, and to the log every 30 s while jobs wait (nothing when empty)
    for n := 0; ; n++ {
        time.Sleep(time.Duration(2000) * time.Millisecond)
        q := len(jobs)
        m.QueuedJobs.Set(float64(q))
        if q > 0 && n%15 == 0 {
            slog.Info("main: jobs waiting for a worker", "queue_length", q, "queue_capacity", JobQueueCap)
        }
    }

}
