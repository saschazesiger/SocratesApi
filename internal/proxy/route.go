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
// another model waits until the running ones are done; while it waits, new
// requests for the running model wait too, so it is not starved.
func (p *Proxy) lease(ctx context.Context, id string) (func(), error) {
	p.mu.Lock()
	p.wanting[id]++
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		if p.wanting[id]--; p.wanting[id] <= 0 {
			delete(p.wanting, id)
		}
		p.mu.Unlock()
	}()
	for {
		p.mu.Lock()
		othersWait := false
		for k := range p.wanting {
			if k != id {
				othersWait = true
			}
		}
		if p.leaseN == 0 || (p.leaseID == id && !othersWait) {
			p.leaseID = id
			p.leaseN++
			p.mu.Unlock()
			var once bool
			return func() {
				p.mu.Lock()
				defer p.mu.Unlock()
				if once {
					return
				}
				once = true
				p.leaseN--
				p.lastUsed[id] = time.Now()
				p.lastActivity = time.Now()
				if p.leaseN == 0 {
					close(p.leaseFree)
					p.leaseFree = make(chan struct{})
				}
			}, nil
		}
		free := p.leaseFree
		p.mu.Unlock()
		select {
		case <-free:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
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
	p.mu.Lock()
	busy := len(p.inflight) > 0 || p.leaseN > 0
	since := p.lastActivity
	p.mu.Unlock()
	if readyAt.After(since) {
		since = readyAt
	}
	if busy || now.Sub(since) < a.Idle {
		return
	}
	if p.Engine.Park() {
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
