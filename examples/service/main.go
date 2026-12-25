// Command service hosts WAYNE behind a small HTTP API, the way an agent runs
// in a company: each task is a run with its own journal and trace on disk, a
// risky tool waits for a person to approve it over the API, and a run that was
// cut off by a restart carries on when the service starts again.
//
//	POST /tasks                  {"task": "..."}      start a run, 202 {"id": "..."}
//	GET  /tasks/{id}                                  its status, answer and pending approval
//	POST /tasks/{id}/approval    {"allow": true}      answer the approval it waits on
//	GET  /healthz
//
// The model is scripted so the example runs offline. To use a real one, return
// anthropic.New(anthropic.Config{}) or openai.New(...) from model(), and your
// own tools from tools().
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/Vasant18/wayne"
	"github.com/Vasant18/wayne/journal"
	"github.com/Vasant18/wayne/llm"
	"github.com/Vasant18/wayne/llm/scripted"
	"github.com/Vasant18/wayne/tool"
)

type customerInput struct {
	Email string `json:"email" desc:"The customer's email address"`
}

type mailInput struct {
	To   string `json:"to" desc:"Recipient"`
	Body string `json:"body" desc:"Message text"`
}

func tools() (*tool.Registry, error) {
	return tool.NewRegistry(
		tool.New("lookup_customer", "Look up a customer by email.",
			func(_ context.Context, in customerInput) (string, error) {
				return in.Email + ": plan Pro, 2 open tickets", nil
			}, tool.ReadOnly()),
		tool.New("send_email", "Send an email. A person approves each one.",
			func(_ context.Context, in mailInput) (string, error) {
				return "sent to " + in.To, nil
			}, tool.NeedsApproval()),
	)
}

func model() llm.Model {
	return scripted.New(
		scripted.Call(scripted.Use("c1", "lookup_customer", customerInput{Email: "ana@example.com"})),
		scripted.Call(scripted.Use("c2", "send_email", mailInput{To: "ana@example.com", Body: "Both tickets are closed."})),
		scripted.Say("I looked up Ana and, once approved, emailed her that both tickets are closed."),
	)
}

type pending struct {
	Tool  string          `json:"tool"`
	Input json.RawMessage `json:"input"`
	ch    chan wayne.Decision
}

type task struct {
	ID     string `json:"id"`
	Task   string `json:"task"`
	Status string `json:"status"`
	Output string `json:"output,omitempty"`
	Steps  int    `json:"steps"`
	Error  string `json:"error,omitempty"`

	mu      sync.Mutex
	pending *pending
}

type server struct {
	dir          string
	maxSteps     int
	approvalWait time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.Mutex
	tasks map[string]*task
}

func newServer(dir string, maxSteps int, approvalWait time.Duration) (*server, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &server{dir: dir, maxSteps: maxSteps, approvalWait: approvalWait, ctx: ctx, cancel: cancel, tasks: map[string]*task{}}, nil
}

// close stops the runs where they are. Their journals stay, so the next
// service started on the same directory resumes them.
func (s *server) close() {
	s.cancel()
	s.wg.Wait()
}

// resumeUnfinished starts every run whose journal has no end record.
func (s *server) resumeUnfinished() error {
	paths, err := filepath.Glob(filepath.Join(s.dir, "*.wal"))
	if err != nil {
		return err
	}
	for _, p := range paths {
		j, err := journal.Open(p)
		if err != nil {
			return err
		}
		recs, err := j.Records()
		j.Close()
		if err != nil {
			return err
		}
		if len(recs) == 0 || recs[len(recs)-1].Type == wayne.RecordEnd {
			continue
		}
		id := strings.TrimSuffix(filepath.Base(p), ".wal")
		s.start(&task{ID: id, Task: recs[0].Task}, true)
	}
	return nil
}

func (s *server) start(t *task, resume bool) {
	t.Status = "running"
	s.mu.Lock()
	s.tasks[t.ID] = t
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		err := s.run(t, resume)
		t.mu.Lock()
		defer t.mu.Unlock()
		if err != nil {
			t.Status, t.Error = "failed", err.Error()
		}
	}()
}

func (s *server) run(t *task, resume bool) error {
	j, err := journal.Open(filepath.Join(s.dir, t.ID+".wal"))
	if err != nil {
		return err
	}
	defer j.Close()
	trace, err := os.OpenFile(filepath.Join(s.dir, t.ID+".trace.jsonl"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer trace.Close()
	reg, err := tools()
	if err != nil {
		return err
	}
	engine, err := wayne.New(wayne.Config{
		Model:    model(),
		Tools:    reg,
		Approver: s.approver(t),
		Observer: wayne.JSONL(trace),
		Budget:   wayne.Budget{MaxSteps: s.maxSteps, MaxDuration: 30 * time.Minute},
	})
	if err != nil {
		return err
	}
	var res *wayne.Result
	if resume {
		res, err = engine.Resume(s.ctx, j)
	} else {
		res, err = engine.Run(s.ctx, t.Task, wayne.WithJournal(j))
	}
	if res != nil {
		t.mu.Lock()
		t.Status, t.Output, t.Steps = string(res.Status), res.Output, res.Steps
		t.mu.Unlock()
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// approver parks the run until a person answers over the API. No answer in
// time, or a stopped service, is a denial the model is told about.
func (s *server) approver(t *task) wayne.Approver {
	return wayne.ApproverFunc(func(ctx context.Context, c wayne.Call) wayne.Decision {
		p := &pending{Tool: c.Tool, Input: c.Input, ch: make(chan wayne.Decision, 1)}
		t.mu.Lock()
		t.pending, t.Status = p, "waiting_for_approval"
		t.mu.Unlock()
		defer func() {
			t.mu.Lock()
			t.pending, t.Status = nil, "running"
			t.mu.Unlock()
		}()
		select {
		case d := <-p.ch:
			return d
		case <-ctx.Done():
			return wayne.Decision{Reason: "the service stopped before anyone answered"}
		case <-time.After(s.approvalWait):
			return wayne.Decision{Reason: "no one answered within " + s.approvalWait.String()}
		}
	})
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "ok") })
	mux.HandleFunc("POST /tasks", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Task string `json:"task"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || strings.TrimSpace(in.Task) == "" {
			http.Error(w, `{"error":"send {\"task\": \"...\"}"}`, http.StatusBadRequest)
			return
		}
		b := make([]byte, 6)
		rand.Read(b)
		t := &task{ID: hex.EncodeToString(b), Task: in.Task}
		s.start(t, false)
		w.WriteHeader(http.StatusAccepted)
		json.NewEncoder(w).Encode(map[string]string{"id": t.ID})
	})
	mux.HandleFunc("GET /tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		t := s.find(r.PathValue("id"))
		if t == nil {
			http.Error(w, `{"error":"no such task"}`, http.StatusNotFound)
			return
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		json.NewEncoder(w).Encode(struct {
			*task
			Approval *pending `json:"approval,omitempty"`
		}{t, t.pending})
	})
	mux.HandleFunc("POST /tasks/{id}/approval", func(w http.ResponseWriter, r *http.Request) {
		t := s.find(r.PathValue("id"))
		if t == nil {
			http.Error(w, `{"error":"no such task"}`, http.StatusNotFound)
			return
		}
		var in struct {
			Allow  bool   `json:"allow"`
			Reason string `json:"reason"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in); err != nil {
			http.Error(w, `{"error":"send {\"allow\": true}"}`, http.StatusBadRequest)
			return
		}
		t.mu.Lock()
		p := t.pending
		t.mu.Unlock()
		if p == nil {
			http.Error(w, `{"error":"nothing is waiting for approval"}`, http.StatusConflict)
			return
		}
		select {
		case p.ch <- wayne.Decision{Allow: in.Allow, Reason: in.Reason}:
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, `{"error":"already answered"}`, http.StatusConflict)
		}
	})
	return mux
}

func (s *server) find(id string) *task {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tasks[id]
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18100", "listen address")
	dir := flag.String("data", "wayne-data", "directory for journals and traces")
	maxSteps := flag.Int("max-steps", 25, "model calls per task")
	wait := flag.Duration("approval-wait", 10*time.Minute, "how long a risky call waits for a person")
	flag.Parse()

	s, err := newServer(*dir, *maxSteps, *wait)
	if err != nil {
		log.Fatal(err)
	}
	if err := s.resumeUnfinished(); err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: *addr, Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	go func() {
		<-stop
		s.close()
		srv.Shutdown(context.Background())
	}()
	log.Printf("service listening on %s, data in %s", *addr, *dir)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
