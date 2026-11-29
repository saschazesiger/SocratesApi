package engine

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/saschazesiger/SocratesApi/internal/store"
)

// Speech recognition models (GGUF architectures llama.cpp does not run, such
// as Cohere Transcribe) run in CrispASR's server, which answers OpenAI's
// /v1/audio/transcriptions. It loads the whole model onto the GPU; there is
// nothing to plan.

// speechPlan is the "plan" of a speech model: all of it on the GPU.
func speechPlan(paths []string, meta Meta) Plan {
	var size int64
	for _, p := range paths {
		size += fileSize(p)
	}
	pl := &Placement{Source: "estimated", FileBytes: size}
	pl.Layers.Total = meta.Layers
	pl.Layers.GPU = meta.Layers
	pl.GPU.Weights = size
	pl.Notes = []string{"Speech recognition runs in CrispASR: the whole model goes to the GPU, plus a few hundred MB for the audio being transcribed."}
	return Plan{OK: true, Fits: "gpu", Placement: pl,
		Summary: fmt.Sprintf("Speech recognition: the whole model on the GPU (%s)", fmtGB(size))}
}

// speechLanguage is the language a speech model gets when a request names
// none: the setting, else German or English if the model knows them, else
// the first it knows.
func speechLanguage(s Settings, meta Meta) string {
	if s.Language != "" {
		return s.Language
	}
	for _, l := range []string{"en", "de"} {
		for _, k := range meta.Languages {
			if k == l {
				return l
			}
		}
	}
	if len(meta.Languages) > 0 {
		return meta.Languages[0]
	}
	return "en"
}

// gpuUsed is the memory used on all GPUs now, -1 if unknown.
func (e *Engine) gpuUsed() int64 {
	snap := e.sys.Read(0)
	if len(snap.GPUs) == 0 {
		return -1
	}
	var used int64
	for _, g := range snap.GPUs {
		used += g.Used
	}
	return used
}

// runSpeech starts CrispASR's server for a speech model and follows it until
// it exits, as runModel does for llama-server.
func (e *Engine) runSpeech(ctx context.Context, r *run, m store.Model) {
	paths, _ := e.files(m)
	settings := ParseSettings(m.Settings)
	e.setFor(r, func(s *Status) {
		restarts := s.Restarts
		*s = Status{State: Starting, Message: "Starting CrispASR", Since: store.Now(),
			ModelID: m.ID, ModelName: m.Name, Kind: KindTranscription, Restarts: restarts}
	})
	if e.cfg.CrispASR == "" {
		e.failFor(r, "This image has no CrispASR, which runs speech recognition models. Update Socrates API.")
		return
	}
	if _, err := os.Stat(e.cfg.CrispASR); err != nil {
		e.failFor(r, "CrispASR, which runs speech recognition models, is missing ("+e.cfg.CrispASR+"). Update Socrates API.")
		return
	}
	if len(paths) == 0 {
		e.failFor(r, "The model has no file. Delete it and add it again.")
		return
	}
	e.dropOtherModels(m.ID)
	meta, _, err := ReadMeta(paths, false)
	if err != nil {
		e.failFor(r, fmt.Sprintf("The model file cannot be read (%v). Delete the model and add it again.", err))
		return
	}
	plan := speechPlan(paths, meta)
	lang := speechLanguage(settings, meta)
	args := []string{"--server", "-m", paths[0], "--host", "127.0.0.1", "--port", strconv.Itoa(e.pickPort()), "-l", lang}
	extra, _ := SplitArgs(settings.ExtraArgs)
	args = append(args, extra...)

	before := e.gpuUsed()
	e.mu.Lock()
	e.placement = plan.Placement
	e.paths = nil // nothing is used from RAM: no residency to measure
	e.mu.Unlock()
	e.setFor(r, func(st *Status) {
		st.Args = append([]string{e.cfg.CrispASR}, args...)
		st.Fits = plan.Fits
		st.Summary = plan.Summary
		st.Error = ""
	})
	e.appendLog([]string{"── socrates: " + e.cfg.CrispASR + " " + quoteArgs(args)})

	cmd := exec.Command(e.cfg.CrispASR, args...)
	// CrispASR brings its own ggml libraries next to the binary; they must
	// not mix with llama.cpp's.
	dir := filepath.Dir(e.cfg.CrispASR)
	libs := dir
	if old := os.Getenv("LD_LIBRARY_PATH"); old != "" {
		libs += ":" + old
	}
	cmd.Env = append(os.Environ(), "LD_LIBRARY_PATH="+libs)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		e.failFor(r, "CrispASR could not be started: "+err.Error())
		return
	}
	e.mu.Lock()
	e.pid = cmd.Process.Pid
	e.mu.Unlock()
	e.setFor(r, func(st *Status) {
		st.State = Loading
		st.Stage = "speech"
		st.Message = "Loading the speech model onto the GPU"
		st.Since = store.Now()
	})

	var wg sync.WaitGroup
	wg.Add(2)
	tail := &lineTail{max: 60}
	go func() { defer wg.Done(); e.readLog(stdout, tail) }()
	go func() { defer wg.Done(); e.readLog(stderr, tail) }()
	exited := make(chan error, 1)
	go func() { wg.Wait(); exited <- cmd.Wait() }()

	readyCtx, stopWatch := context.WithCancel(ctx)
	watched := make(chan struct{})
	go func() { defer close(watched); e.watchSpeechReady(readyCtx, r, before) }()
	defer func() { stopWatch(); <-watched }()

	select {
	case err := <-exited:
		e.mu.Lock()
		e.pid = 0
		e.mu.Unlock()
		reason := knownSpeechError(tail.lines())
		if reason == "" {
			reason = "CrispASR stopped unexpectedly (" + exitText(err) + ")"
		}
		e.setFor(r, func(st *Status) {
			st.State = Crashed
			st.Error = reason
			st.Message = "Crashed: " + reason
			st.Progress = nil
			st.Since = store.Now()
		})
		e.appendLog([]string{"── socrates: CrispASR exited (" + exitText(err) + ")"})
	case <-ctx.Done():
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-exited
		}
		e.mu.Lock()
		e.pid = 0
		e.mu.Unlock()
		e.appendLog([]string{"── socrates: CrispASR stopped"})
	}
}

// watchSpeechReady asks CrispASR's /health until it answers, then marks the
// engine ready and measures what the model took on the GPU.
func (e *Engine) watchSpeechReady(ctx context.Context, r *run, gpuBefore int64) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(300 * time.Millisecond):
		}
		hctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		ok := e.Health(hctx)
		cancel()
		if !ok {
			continue
		}
		after := int64(-1)
		if gpuBefore >= 0 {
			after = e.gpuUsed()
		}
		e.mu.Lock()
		if e.run != r || r.stopping || ctx.Err() != nil {
			e.mu.Unlock()
			return
		}
		if gpuBefore >= 0 {
			if after > gpuBefore {
				if pl := e.placement; pl != nil {
					pl.Source = "measured"
					if d := after - gpuBefore - pl.GPU.Weights; d > 0 {
						pl.GPU.Compute = d
					} else {
						pl.GPU.Weights = after - gpuBefore
					}
				}
			}
		}
		e.readyAt = time.Now()
		e.mu.Unlock()
		e.setFor(r, func(s *Status) {
			s.State = Ready
			s.Stage = ""
			s.Progress = nil
			s.Since = store.Now()
			s.Message = "Ready"
		})
		return
	}
}

var speechErrRe = regexp.MustCompile(`(?i)(out of memory|failed to load|error: .*|cannot open .*|unknown architecture.*)`)

// knownSpeechError picks the line of CrispASR's output that says why it
// stopped.
func knownSpeechError(lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if strings.Contains(strings.ToLower(l), "out of memory") {
			return "the GPU ran out of memory while loading the speech model; unload other programs from the GPU"
		}
		if m := speechErrRe.FindString(l); m != "" {
			if len(m) > 200 {
				m = m[:200]
			}
			return "CrispASR: " + m
		}
	}
	return ""
}
