package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/saschazesiger/SocratesApi/internal/store"
)

type fakeEngine struct {
	mu      sync.Mutex
	active  string
	parked  bool
	readyAt time.Time
	used    []string
}

func (f *fakeEngine) BaseURL() string                     { return "http://127.0.0.1:1" }
func (f *fakeEngine) WaitReady(ctx context.Context) error { return nil }
func (f *fakeEngine) WaitFor(ctx context.Context, id string) error {
	return nil
}
func (f *fakeEngine) ActiveID() string { f.mu.Lock(); defer f.mu.Unlock(); return f.active }
func (f *fakeEngine) Ready() bool      { return true }
func (f *fakeEngine) Use(id, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active, f.parked = id, false
	f.used = append(f.used, id)
	return nil
}
func (f *fakeEngine) Park() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	was := !f.parked
	f.parked = true
	return was
}
func (f *fakeEngine) Loaded() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.parked && f.active != ""
}
func (f *fakeEngine) ReadyAt() time.Time { return f.readyAt }

func testProxy(t *testing.T) (*Proxy, *fakeEngine) {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, m := range []store.Model{
		{ID: "qwen-27b-q4", Name: "Qwen 27B", Repo: "unsloth/Qwen3.8-27B-GGUF", State: "ready", Meta: json.RawMessage(`{"arch":"qwen35"}`)},
		{ID: "gemma-q4", Name: "Gemma", Repo: "google/gemma-GGUF", State: "ready", Meta: json.RawMessage(`{"arch":"gemma4"}`)},
		{ID: "cohere-transcribe-swiss-german-f16", Name: "Swiss German", Repo: "Flurin17/cohere-transcribe-swiss-german", State: "ready",
			Meta: json.RawMessage(`{"arch":"cohere-transcribe","kind":"transcription"}`)},
		{ID: "half-done", Name: "Downloading", State: "downloading"},
	} {
		if err := st.PutModel(m); err != nil {
			t.Fatal(err)
		}
	}
	e := &fakeEngine{active: "qwen-27b-q4"}
	return New(e, st), e
}

func TestResolve(t *testing.T) {
	p, e := testProxy(t)
	cases := []struct{ path, name, want string }{
		{"/v1/chat/completions", "gemma-q4", "gemma-q4"},
		{"/v1/chat/completions", "GEMMA", "gemma-q4"},                                   // by name
		{"/v1/chat/completions", "unsloth/qwen3.8-27b-gguf", "qwen-27b-q4"},             // by repository
		{"/v1/chat/completions", "gpt-4o", "qwen-27b-q4"},                               // unknown: the active one
		{"/v1/audio/transcriptions", "whisper-1", "cohere-transcribe-swiss-german-f16"}, // unknown: a speech model
		{"/v1/audio/transcriptions", "cohere-transcribe-swiss-german", "cohere-transcribe-swiss-german-f16"},
		{"/v1/chat/completions", "half-done", "qwen-27b-q4"}, // not ready: not a match
	}
	for _, c := range cases {
		m, ok := p.resolve(c.path, c.name)
		if !ok || m.ID != c.want {
			t.Errorf("%s %q: got %q (%v), want %q", c.path, c.name, m.ID, ok, c.want)
		}
	}
	// A chat request with an unknown name while the speech model is active
	// goes to the language model used last.
	e.active = "cohere-transcribe-swiss-german-f16"
	p.lastUsed["gemma-q4"] = time.Now()
	if m, _ := p.resolve("/v1/chat/completions", "local"); m.ID != "gemma-q4" {
		t.Errorf("unknown name with a speech model active: got %q", m.ID)
	}
}

func TestModelNameFromMultipart(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, _ := mw.CreateFormFile("file", "a.wav")
	_, _ = fw.Write([]byte("RIFF....WAVE"))
	_ = mw.WriteField("model", "cohere-transcribe-swiss-german-f16")
	_ = mw.WriteField("language", "de")
	mw.Close()
	r := httptest.NewRequest("POST", "/v1/audio/transcriptions", nil)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	if got := modelName(r, buf.Bytes()); got != "cohere-transcribe-swiss-german-f16" {
		t.Fatalf("got %q", got)
	}
	r = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	r.Header.Set("Content-Type", "application/json")
	if got := modelName(r, []byte(`{"model":"gemma-q4","messages":[]}`)); got != "gemma-q4" {
		t.Fatalf("json: got %q", got)
	}
}

// A request for another model waits until the running ones are done, and
// requests for the running model that come later wait behind it.
func TestLeaseWaitsForRunningModel(t *testing.T) {
	p, _ := testProxy(t)
	ctx := context.Background()
	relA, err := p.lease(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	gotB := make(chan func(), 1)
	go func() {
		rel, _ := p.lease(ctx, "b")
		gotB <- rel
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-gotB:
		t.Fatal("b got the engine while a request of a ran")
	default:
	}
	// A second request for a must not overtake b.
	gotA2 := make(chan func(), 1)
	go func() {
		rel, _ := p.lease(ctx, "a")
		gotA2 <- rel
	}()
	time.Sleep(50 * time.Millisecond)
	select {
	case <-gotA2:
		t.Fatal("a later request for a overtook the waiting b")
	default:
	}
	relA()
	relB := <-gotB
	select {
	case <-gotA2:
		t.Fatal("a ran while b held the engine")
	case <-time.After(50 * time.Millisecond):
	}
	relB()
	(<-gotA2)()

	// Waiting ends with the context.
	rel, _ := p.lease(ctx, "a")
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, err := p.lease(cctx, "b"); err == nil {
		t.Fatal("no error after the timeout")
	}
	rel()
}

func TestIdleUnload(t *testing.T) {
	p, e := testProxy(t)
	auto := AutoMode{On: true, Idle: 10 * time.Minute}
	p.Auto = func() AutoMode { return auto }
	now := time.Now()
	e.readyAt = now.Add(-time.Hour)
	p.lastActivity = now.Add(-5 * time.Minute)
	p.idleCheck(now)
	if e.parked {
		t.Fatal("unloaded after 5 of 10 minutes")
	}
	p.inflight["r1"] = &Req{ID: "r1"}
	p.idleCheck(now.Add(time.Hour))
	if e.parked {
		t.Fatal("unloaded with a request in flight")
	}
	delete(p.inflight, "r1")
	auto.On = false
	p.idleCheck(now.Add(time.Hour))
	if e.parked {
		t.Fatal("unloaded without auto mode")
	}
	auto.On = true
	p.idleCheck(now.Add(6 * time.Minute))
	if !e.parked {
		t.Fatal("not unloaded after 11 minutes")
	}
}

func TestModelsListsAllInAutoMode(t *testing.T) {
	p, _ := testProxy(t)
	list := func() []string {
		w := httptest.NewRecorder()
		p.models(w)
		var v struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &v)
		var ids []string
		for _, d := range v.Data {
			ids = append(ids, d.ID)
		}
		return ids
	}
	if ids := list(); len(ids) != 1 || ids[0] != "qwen-27b-q4" {
		t.Fatalf("manual mode: %v", ids)
	}
	p.Auto = func() AutoMode { return AutoMode{On: true} }
	if ids := list(); len(ids) != 3 {
		t.Fatalf("auto mode: %v", ids)
	}
}

// In manual mode a chat request to an active speech model gets a clear
// error instead of CrispASR's 404.
func TestChatToSpeechModelManual(t *testing.T) {
	p, e := testProxy(t)
	p.RequireKey = func(*http.Request) bool { return false }
	e.active = "cohere-transcribe-swiss-german-f16"
	r := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader([]byte(`{"model":"x","messages":[]}`)))
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest || !bytes.Contains(w.Body.Bytes(), []byte("speech recognition model")) {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
}
