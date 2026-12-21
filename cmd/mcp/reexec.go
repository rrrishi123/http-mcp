package main

// reexec.go — THE WIRE RECONCILES ITSELF (kickoff #11371 order 4; the gap in
// #11361: v0.0.5 was built, released and on disk while 49 running wires still
// executed the previous image, each needing a manual /mcp reconnect).
//
// The wire watches its OWN executable (os.Executable: size, mtime, inode,
// device). When the file changes and then holds STILL for two ticks (a copy in
// progress changes size tick to tick), the process re-executes the new image
// with the SAME argv, the SAME environment plus EIGHT_MCP_RESUMED=1, and the
// SAME stdio file descriptors — the MCP client keeps its pipes and never sees
// a disconnect. The resumed process skips nothing it needs: JSON-RPC is
// stateless per request; it announces notifications/tools/list_changed so the
// client refreshes its tool list (pane_send appears). Unread bytes stay in the
// stdin pipe for the new image; the exec fires only when the reader holds no
// partial line and no response is mid-write. If exec fails the old image keeps
// serving and says so on stderr. EIGHT_MCP_REEXEC=0 disables the watch.
//
// Pure core (sigChanged, reexecWatch.observe, resumeEnv) — tested without a
// process; the goroutine around it is thin.

import (
	"bufio"
	"os"
	"strings"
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
	base    fileSig  // the image this process is running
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
// new image is there, exec it under the write lock (no response mid-flight) and
// only when the stdin reader holds no partial line. On exec failure the old
// image continues and adopts the new signature as its base so it does not retry
// every tick.
func (s *server) watchSelf(r *bufio.Reader, every time.Duration) {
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
		cur, ok := sigOf(path)
		if !w.observe(cur, ok) {
			continue
		}
		if r.Buffered() > 0 { // a partial request line is in our buffer — exec would lose it; try next tick
			continue
		}
		s.mu.Lock()
		_ = s.out.Flush()
		logf("self-reexec: %s changed (inode %d→%d, %dB→%dB); re-executing the new image with the same stdio", path, w.base.Inode, cur.Inode, w.base.Size, cur.Size)
		err := syscall.Exec(path, os.Args, resumeEnv(os.Environ()))
		// only reached when exec FAILED — the old image is still here
		logf("self-reexec: exec failed: %v — continuing on the old image", err)
		s.mu.Unlock()
		w.base, w.pending, w.stable = cur, nil, 0
	}
}
