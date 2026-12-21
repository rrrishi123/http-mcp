package main

// reexec.go — THE WIRE RECONCILES ITSELF (kickoff #11371 order 4; the gap in
// #11361: v0.0.5 was built, released and on disk while 49 running wires still
// executed the previous image, each needing a manual /mcp reconnect).
//
// The wire watches its OWN executable (os.Executable: size, mtime, inode,
// device, exec bit). When the file changes and then holds STILL for two ticks
// (a copy in progress changes size tick to tick), the process re-executes the
// new image with the SAME argv, the SAME environment plus EIGHT_MCP_RESUMED=1,
// and the SAME stdio file descriptors — the MCP client keeps its pipes and
// never sees a disconnect. The resumed image announces
// notifications/tools/list_changed so the client refreshes its tool list.
//
// WHERE the exec happens (repos-0b #11419): the watcher goroutine only DECIDES
// (sets a pending image); the READER LOOP — the one goroutine that owns stdin —
// performs the exec BETWEEN requests, after the response to the last line was
// written and flushed and before the next read is issued. At that point no
// request bytes can be in flight into our buffer (the last line was consumed
// whole, the next read has not started), so nothing is lost: anything unread
// stays in the pipe for the new image. No cross-goroutine bufio access, no
// Buffered() heuristic. The cost: an idle wire re-executes at its next request
// (a ping or a tool call), not within 5s of the file change.
//
// If exec fails the old image keeps serving, says so on stderr, and adopts the
// new signature so it does not retry every tick. EIGHT_MCP_REEXEC=0 disables.
//
// Pure core (sigChanged, reexecWatch.observe, resumeEnv, reexecState) — tested
// without a process; the goroutine and the exec call are thin.

import (
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	reexecEvery       = 5 * time.Second
	reexecStableTicks = 2 // the new file must be unchanged for this many ticks
	reexecResumedEnv  = "EIGHT_MCP_RESUMED"
	reexecEnableEnv   = "EIGHT_MCP_REEXEC"
)

// fileSig — what identifies one on-disk image: a rebuilt binary changes size
// and/or mtime; an atomic replace (rename over) changes the inode.
type fileSig struct {
	Size    int64
	ModTime int64 // unix nanos
	Inode   uint64
	Dev     uint64
	Exec    bool // some execute bit set
}

func sigOf(path string) (fileSig, bool) {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return fileSig{}, false
	}
	s := fileSig{Size: st.Size(), ModTime: st.ModTime().UnixNano(), Exec: st.Mode().Perm()&0o111 != 0}
	if sys, ok := st.Sys().(*syscall.Stat_t); ok && sys != nil {
		s.Inode = uint64(sys.Ino)
		s.Dev = uint64(sys.Dev)
	}
	return s, true
}

// sigChanged — PURE: is b a different image than a?
func sigChanged(a, b fileSig) bool { return a != b }

// reexecWatch — PURE state machine over successive signatures of the binary.
// observe returns true exactly when a CHANGED image has been stable for
// reexecStableTicks consecutive observations and is executable.
type reexecWatch struct {
	base    fileSig  // the image this process is running (or has adopted after a failed exec)
	pending *fileSig // a changed image seen but not yet stable
	stable  int
}

func (w *reexecWatch) observe(cur fileSig, ok bool) bool {
	if !ok { // the file vanished mid-replace: wait for it to come back
		w.pending, w.stable = nil, 0
		return false
	}
	if !sigChanged(cur, w.base) {
		w.pending, w.stable = nil, 0
		return false
	}
	if w.pending == nil || sigChanged(cur, *w.pending) {
		c := cur
		w.pending, w.stable = &c, 1
		return false
	}
	w.stable++
	return w.stable >= reexecStableTicks && cur.Exec
}

// reexecState — the hand-off between the watcher (decides) and the reader loop
// (acts). PURE over its own fields; one mutex, no channels, no goroutine
// identity assumed.
type reexecState struct {
	mu    sync.Mutex
	path  string
	due   *fileSig // a stable new image the reader loop should exec into
	adopt *fileSig // an image the exec FAILED on; the watcher adopts it as base
}

// set — the watcher found a stable new image. Idempotent per image.
func (r *reexecState) set(path string, sig fileSig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.path = path
	s := sig
	r.due = &s
}

// take — the reader loop asks: is an exec due? The due image is consumed.
func (r *reexecState) take() (string, fileSig, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.due == nil {
		return "", fileSig{}, false
	}
	s := *r.due
	r.due = nil
	return r.path, s, true
}

// failed — the exec did not happen; the watcher should stop proposing this image.
func (r *reexecState) failed(sig fileSig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := sig
	r.adopt = &s
}

// takeAdopt — the watcher collects a failed image to adopt as its base.
func (r *reexecState) takeAdopt() (fileSig, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.adopt == nil {
		return fileSig{}, false
	}
	s := *r.adopt
	r.adopt = nil
	return s, true
}

// resumeEnv — PURE: the environment the new image starts with: the current
// one, minus any prior resumed flag, plus EIGHT_MCP_RESUMED=1.
func resumeEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, reexecResumedEnv+"=") {
			continue
		}
		out = append(out, kv)
	}
	return append(out, reexecResumedEnv+"=1")
}

// reexecEnabled — on unless EIGHT_MCP_REEXEC=0. PURE over the getter.
func reexecEnabled(getenv func(string) string) bool {
	return strings.TrimSpace(getenv(reexecEnableEnv)) != "0"
}

// resumedAfterReexec — did this process start as the second image?
func resumedAfterReexec(getenv func(string) string) bool { return getenv(reexecResumedEnv) == "1" }

// watchSelf — the thin goroutine: observe the binary every tick; when a stable
// new image is there, hand it to the reader loop. Never touches stdin/stdout.
func (s *server) watchSelf(every time.Duration) {
	path, err := os.Executable()
	if err != nil || path == "" {
		logf("self-reexec: cannot resolve own executable (%v); watch off", err)
		return
	}
	base, ok := sigOf(path)
	if !ok {
		logf("self-reexec: cannot stat %s; watch off", path)
		return
	}
	w := &reexecWatch{base: base}
	t := time.NewTicker(every)
	defer t.Stop()
	for range t.C {
		if a, ok := s.rx.takeAdopt(); ok { // a failed exec: that image is now "ours", stop proposing it
			w.base, w.pending, w.stable = a, nil, 0
		}
		cur, ok := sigOf(path)
		if w.observe(cur, ok) {
			logf("self-reexec: %s changed (inode %d→%d, %dB→%dB); will re-exec between requests", path, w.base.Inode, cur.Inode, w.base.Size, cur.Size)
			s.rx.set(path, cur)
			w.base, w.pending, w.stable = cur, nil, 0 // proposed once; a later change proposes again
		}
	}
}

// execIfDue — called by the READER LOOP between requests. Performs the exec in
// the goroutine that owns stdin, under the stdout mutex, after a flush. Only
// returns when there was nothing due or the exec failed.
func (s *server) execIfDue() {
	path, sig, ok := s.rx.take()
	if !ok {
		return
	}
	s.mu.Lock()
	_ = s.out.Flush()
	logf("self-reexec: re-executing %s (inode %d, %dB) with the same stdio and argv", path, sig.Inode, sig.Size)
	err := syscall.Exec(path, os.Args, resumeEnv(os.Environ()))
	// only reached when exec FAILED — the old image is still here
	logf("self-reexec: exec failed: %v — continuing on the old image", err)
	s.mu.Unlock()
	s.rx.failed(sig)
}
