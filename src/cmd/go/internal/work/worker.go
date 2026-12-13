// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package work

import (
	"bufio"
	"bytes"
	"cmd/go/internal/cfg"
	"cmd/internal/pathcache"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"
)

type toolWorkerPool struct {
	mu     sync.Mutex
	closed bool
	limit  int
	sem    chan struct{}
	idle   map[string][]*toolWorker
}

type toolWorker struct {
	key    string
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	bw     *bufio.Writer
	br     *bufio.Reader
	stderr bytes.Buffer
}

type compileWorkerReq struct {
	Dir  string   `json:"d"`
	Args []string `json:"a"`
}

type compileWorkerResp struct {
	ExitCode int    `json:"e"`
	Output   []byte `json:"o,omitempty"`
}

func (b *Builder) useCompileWorker() bool {
	if cfg.BuildN || cfg.BuildX || len(cfg.BuildToolexec) > 0 {
		return false
	}
	if b.compileBuildCount > 0 && b.compileBuildCount <= 2 {
		return false
	}
	return os.Getenv("GO_DISABLE_COMPILE_WORKER") == ""
}

func (b *Builder) getToolWorkerPool() *toolWorkerPool {
	b.id.Lock()
	defer b.id.Unlock()
	if b.compileWorkers == nil {
		cpus := max(runtime.NumCPU(), 1)
		limit := max(min(cfg.BuildP, cpus), 2)
		b.compileWorkers = &toolWorkerPool{
			limit: limit,
			sem:   make(chan struct{}, limit),
			idle:  make(map[string][]*toolWorker),
		}
	}
	return b.compileWorkers
}

func (b *Builder) closeCompileWorkers() {
	b.id.Lock()
	p := b.compileWorkers
	b.id.Unlock()
	if p == nil {
		return
	}
	p.mu.Lock()
	p.closed = true
	idle := p.idle
	p.idle = nil
	p.mu.Unlock()

	for _, list := range idle {
		for _, w := range list {
			w.close()
		}
	}
}

func (w *toolWorker) close() {
	if w.stdin != nil {
		_ = w.stdin.Close()
	}
	if w.cmd != nil {
		_ = w.cmd.Wait()
	}
}

func (p *toolWorkerPool) acquire(toolPath string, env []string) (*toolWorker, error) {
	resolved, err := pathcache.LookPath(toolPath)
	if err != nil {
		return nil, err
	}
	envKey := strings.Join(env, "\x00")
	key := resolved + "\x01" + envKey

	if p.sem != nil {
		p.sem <- struct{}{}
	}
	releaseSem := func() {
		if p.sem != nil {
			<-p.sem
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		releaseSem()
		return nil, fmt.Errorf("worker pool closed")
	}
	if list := p.idle[key]; len(list) > 0 {
		w := list[len(list)-1]
		p.idle[key] = list[:len(list)-1]
		p.mu.Unlock()
		return w, nil
	}
	p.mu.Unlock()

	cmd := exec.Command(resolved, "-worker")
	cmd.Env = append(cmd.Environ(), env...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		releaseSem()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		releaseSem()
		return nil, err
	}
	w := &toolWorker{
		key:   key,
		cmd:   cmd,
		stdin: stdin,
		bw:    bufio.NewWriterSize(stdin, 4096),
		br:    bufio.NewReaderSize(stdout, 4096),
	}
	cmd.Stderr = &w.stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		releaseSem()
		return nil, fmt.Errorf("%s -worker: %w", toolPath, err)
	}
	return w, nil
}

func (p *toolWorkerPool) release(w *toolWorker, healthy bool) {
	if !healthy {
		w.close()
		if p.sem != nil {
			<-p.sem
		}
		return
	}
	var evicted *toolWorker
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		w.close()
		if p.sem != nil {
			<-p.sem
		}
		return
	}
	totalIdle := 0
	for _, list := range p.idle {
		totalIdle += len(list)
	}
	if p.limit > 0 && totalIdle >= p.limit {
		for k, list := range p.idle {
			if len(list) > 0 {
				evicted = list[0]
				if len(list) == 1 {
					delete(p.idle, k)
				} else {
					p.idle[k] = list[1:]
				}
				break
			}
		}
	}
	p.idle[w.key] = append(p.idle[w.key], w)
	p.mu.Unlock()
	if evicted != nil {
		evicted.close()
	}
	if p.sem != nil {
		<-p.sem
	}
}

func (w *toolWorker) call(dir string, args []string) ([]byte, error, bool) {
	reqBytes, err := json.Marshal(compileWorkerReq{Dir: dir, Args: args})
	if err != nil {
		return nil, err, false
	}
	if _, err := w.bw.Write(reqBytes); err != nil {
		return nil, err, false
	}
	if err := w.bw.WriteByte('\n'); err != nil {
		return nil, err, false
	}
	if err := w.bw.Flush(); err != nil {
		return nil, err, false
	}

	line, err := w.br.ReadBytes('\n')
	if err != nil {
		if w.stderr.Len() > 0 {
			return w.stderr.Bytes(), err, false
		}
		return nil, err, false
	}
	var resp compileWorkerResp
	if err := json.Unmarshal(line, &resp); err != nil {
		return nil, err, false
	}
	if resp.ExitCode != 0 {
		return resp.Output, fmt.Errorf("exit status %d", resp.ExitCode), true
	}
	return resp.Output, nil, true
}

func (b *Builder) runCompileWorker(sh *Shell, dir string, env []string, cmdline []string) ([]byte, error) {
	pool := b.getToolWorkerPool()
	w, err := pool.acquire(cmdline[0], env)
	if err != nil {
		return nil, err
	}
	out, callErr, healthy := w.call(dir, cmdline[1:])
	pool.release(w, healthy)
	if callErr != nil {
		callErr = fmt.Errorf("%s: %w", cmdline[0], callErr)
	}
	return out, callErr
}

func (b *Builder) startCompileWorker(sh *Shell, dir string, env []string, done func(), cmdline []string) (*shellCmd, error) {
	pool := b.getToolWorkerPool()
	w, err := pool.acquire(cmdline[0], env)
	if err != nil {
		return nil, err
	}
	sc := &shellCmd{
		sh:      sh,
		cmdline: cmdline,
		start:   time.Now(),
		cleanup: func() {},
		waitCh:  make(chan struct{}),
	}
	go func() {
		out, callErr, healthy := w.call(dir, cmdline[1:])
		sc.elapsed = time.Since(sc.start)
		if len(out) > 0 {
			sc.buf.Write(out)
		}
		sc.cmdErr = callErr
		pool.release(w, healthy)
		if done != nil {
			done()
		}
		close(sc.waitCh)
	}()
	return sc, nil
}
