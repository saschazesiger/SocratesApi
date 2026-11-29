package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/saschazesiger/SocratesApi/internal/store"
)

// Auto mode: a request names its model, and Socrates loads that one (and
// unloads the one before: only one model is in memory at a time). After a
// while without requests the model is unloaded.

// AutoMode is the setting, read for every request.
type AutoMode struct {
	On   bool
	Idle time.Duration // 0: never unload
}

// kindTranscription is the kind of speech recognition models (as the
// engine writes it into a model's metadata).
const kindTranscription = "transcription"

// isTranscription reports whether a path wants a speech recognition model.
func isTranscription(p string) bool {
	return p == "/v1/audio/transcriptions" || p == "/v1/audio/translations"
}

type modelInfo struct {
	store.Model
	kind string
}

func kindOfMeta(meta json.RawMessage) string {
	var m struct {
		Kind string `json:"kind"`
	}
	_ = json.Unmarshal(meta, &m)
	return m.Kind
}

// readyModels lists the models that can be loaded.
func (p *Proxy) readyModels() []modelInfo {
	ms, err := p.Store.Models()
	if err != nil {
		return nil
	}
	var out []modelInfo
	for _, m := range ms {
		if m.State == "ready" {
			out = append(out, modelInfo{Model: m, kind: kindOfMeta(m.Meta)})
		}
	}
	return out
}

// modelName reads the model a request names: "model" of a JSON body or of a
// multipart form (transcriptions).
func modelName(r *http.Request, body []byte) string {
	if len(body) == 0 {
		return ""
	}
	ct, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if strings.HasPrefix(ct, "multipart/") {
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for {
			part, err := mr.NextPart()
			if err != nil {
				return ""
			}
			if part.FormName() == "model" && part.FileName() == "" {
				b, _ := io.ReadAll(io.LimitReader(part, 512))
				return strings.TrimSpace(string(b))
			}
		}
	}
	if body[0] == '{' {
		var v struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &v)
		return strings.TrimSpace(v.Model)
	}
	return ""
}

// resolve finds the model a request is for. A name matches a model's id,
// its name, or its Hugging Face repository (with or without the owner).
// Names that match nothing ("gpt-4o", "whisper-1", "local") get a model of
// the kind the endpoint needs: the active one if it fits, else the one used
// last of that kind.
func (p *Proxy) resolve(urlPath, name string) (modelInfo, bool) {
	ms := p.readyModels()
	active := p.Engine.ActiveID()
	pick := func(match func(m modelInfo) bool) (modelInfo, bool) {
		var found []modelInfo
		for _, m := range ms {
			if match(m) {
				found = append(found, m)
			}
		}
		if len(found) == 0 {
			return modelInfo{}, false
		}
		for _, m := range found {
			if m.ID == active {
				return m, true
			}
		}
		return p.latest(found), true
	}
	if name != "" {
		low := strings.ToLower(name)
		for _, match := range []func(m modelInfo) bool{
			func(m modelInfo) bool { return m.ID == name },
			func(m modelInfo) bool { return strings.ToLower(m.ID) == low || strings.ToLower(m.Name) == low },
			func(m modelInfo) bool {
				repo := strings.ToLower(m.Repo)
				return repo != "" && (repo == low || path.Base(repo) == low)
			},
		} {
			if m, ok := pick(match); ok {
				return m, true
			}
		}
	}
	want := ""
	if isTranscription(urlPath) {
		want = kindTranscription
	}
	return pick(func(m modelInfo) bool { return m.kind == want })
}

// latest is the model of a list that served a request last (the first one
// when none did since the start).
func (p *Proxy) latest(ms []modelInfo) modelInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	best := ms[0]
	for _, m := range ms[1:] {
		if p.lastUsed[m.ID].After(p.lastUsed[best.ID]) {
			best = m
		}
	}
	return best
}

// --- leases: a switch waits for the requests of the model before ----------------

// lease holds the engine on one model while a request runs. A request for
// another model waits until the running ones are done; requests are served
// in the order they came, all waiting requests of the next model together,
// and a request for the running model does not join it while another model
// waits (so neither side starves).
func (p *Proxy) lease(ctx context.Context, id string) (func(), error) {
	p.mu.Lock()
	if (p.leaseN == 0 && len(p.queue) == 0) || (p.leaseN > 0 && p.leaseID == id && len(p.queue) == 0) {
		p.leaseID = id
		p.leaseN++
		p.mu.Unlock()
		return p.releaser(id), nil
	}
	w := &leaseWaiter{id: id, granted: make(chan struct{})}
	p.queue = append(p.queue, w)
	p.mu.Unlock()
	select {
	case <-w.granted:
		return p.releaser(id), nil
	case <-ctx.Done():
		p.mu.Lock()
		select {
		case <-w.granted:
			// Granted meanwhile: give it back.
			p.mu.Unlock()
			p.releaser(id)()
		default:
			for k, x := range p.queue {
				if x == w {
					p.queue = append(p.queue[:k], p.queue[k+1:]...)
					break
				}
			}
			p.grantLocked()
			p.mu.Unlock()
		}
		return nil, ctx.Err()
	}
}

type leaseWaiter struct {
	id      string
	granted chan struct{}
}

// grantLocked hands a free engine to the model that waited longest, with
// all of its waiting requests. p.mu is held.
func (p *Proxy) grantLocked() {
	if p.leaseN > 0 || len(p.queue) == 0 {
		return
	}
	next := p.queue[0].id
	rest := p.queue[:0]
	for _, w := range p.queue {
		if w.id == next {
			p.leaseN++
			close(w.granted)
		} else {
			rest = append(rest, w)
		}
	}
	p.queue = rest
	p.leaseID = next
}

func (p *Proxy) releaser(id string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.leaseN--
			p.lastUsed[id] = time.Now()
			p.lastActivity = time.Now()
			p.grantLocked()
		})
	}
}

// routeAuto picks the model of a request in auto mode, waits for the
// requests of another model to end, and makes the engine load it. The
// caller releases the lease when the request is done.
func (p *Proxy) routeAuto(ctx context.Context, r *http.Request, body []byte) (modelInfo, func(), error) {
	m, ok := p.resolve(r.URL.Path, modelName(r, body))
	if !ok {
		if isTranscription(r.URL.Path) {
			return m, nil, errors.New("no speech recognition model is installed: add one on the Models page of Socrates API (for example Flurin17/cohere-transcribe-swiss-german)")
		}
		return m, nil, errors.New("no model is installed: add one on the Models page of Socrates API")
	}
	release, err := p.lease(ctx, m.ID)
	if err != nil {
		return m, nil, err
	}
	if err := p.Engine.Use(m.ID, m.Name); err != nil {
		release()
		return m, nil, err
	}
	return m, release, nil
}

// --- unloading after a while without requests ----------------------------------

// Touch counts as activity: the idle time starts again (when auto mode is
// turned on).
func (p *Proxy) Touch() {
	p.mu.Lock()
	p.lastActivity = time.Now()
	p.mu.Unlock()
}

// RunIdle unloads the model in auto mode once it had no requests for the
// time set; it runs until ctx ends.
func (p *Proxy) RunIdle(ctx context.Context) {
	t := time.NewTicker(10 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		p.idleCheck(time.Now())
	}
}

func (p *Proxy) idleCheck(now time.Time) {
	if p.Auto == nil {
		return
	}
	a := p.Auto()
	if !a.On || a.Idle <= 0 || !p.Engine.Loaded() {
		return
	}
	readyAt := p.Engine.ReadyAt()
	if readyAt.IsZero() {
		return // loading: not idle
	}
	// Under the lock until the engine is parked: a request that comes now
	// either holds its lease before the check or loads the model again
	// after (Use clears the park). The engine never calls the proxy while
	// it holds its own lock, so this order is safe.
	p.mu.Lock()
	busy := len(p.inflight) > 0 || p.leaseN > 0 || len(p.queue) > 0
	since := p.lastActivity
	if readyAt.After(since) {
		since = readyAt
	}
	parked := false
	if !busy && now.Sub(since) >= a.Idle {
		parked = p.Engine.Park()
	}
	p.mu.Unlock()
	if parked {
		p.Logf("auto mode: %s unloaded after %s without requests", p.Engine.ActiveID(), a.Idle)
		p.changed()
	}
}

// models lists the models for GET /v1/models: in auto mode all that can be
// loaded (a request picks one by its id), else only the active one.
func (p *Proxy) models(w http.ResponseWriter) {
	data := []map[string]any{}
	add := func(id string, created int64, kind string) {
		m := map[string]any{"id": id, "object": "model", "created": created, "owned_by": "socrates-api"}
		if kind != "" {
			m["kind"] = kind
		}
		data = append(data, m)
	}
	if p.Auto != nil && p.Auto().On {
		for _, m := range p.readyModels() {
			add(m.ID, m.CreatedAt/1000, m.kind)
		}
	} else if id := p.Engine.ActiveID(); id != "" {
		kind := ""
		if m, err := p.Store.Model(id); err == nil {
			kind = kindOfMeta(m.Meta)
		}
		add(id, time.Now().Unix(), kind)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}
