package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReexecWatch_FiresOnlyOnStableChangedExecutable(t *testing.T) {
	base := fileSig{Size: 10, ModTime: 1, Inode: 100, Dev: 1, Exec: true}
	w := &reexecWatch{base: base}

	// unchanged image: never fires
	for i := 0; i < 5; i++ {
		if w.observe(base, true) {
			t.Fatalf("fired on an unchanged image (tick %d)", i)
		}
	}
	// a copy in progress: size changes every tick → never stable → never fires
	for i := 1; i <= 4; i++ {
		cur := fileSig{Size: int64(10 + i), ModTime: 2, Inode: 101, Dev: 1, Exec: true}
		if w.observe(cur, true) {
			t.Fatalf("fired while the file was still changing (tick %d)", i)
		}
	}
	// the new image holds still: first tick arms, second fires
	nu := fileSig{Size: 20, ModTime: 3, Inode: 101, Dev: 1, Exec: true}
	if w.observe(nu, true) {
		t.Fatal("fired on the FIRST stable observation; must wait for reexecStableTicks")
	}
	if !w.observe(nu, true) {
		t.Fatal("did not fire on the second stable observation of a changed executable")
	}
}

func TestReexecWatch_NotExecutableNeverFires(t *testing.T) {
	base := fileSig{Size: 10, ModTime: 1, Inode: 100, Exec: true}
	w := &reexecWatch{base: base}
	nu := fileSig{Size: 20, ModTime: 3, Inode: 101, Exec: false} // mode bits not yet set (e.g. mid-install)
	for i := 0; i < 4; i++ {
		if w.observe(nu, true) {
			t.Fatal("fired on a non-executable file")
		}
	}
}

func TestReexecWatch_VanishedResetsThenRecovers(t *testing.T) {
	base := fileSig{Size: 10, ModTime: 1, Inode: 100, Exec: true}
	w := &reexecWatch{base: base}
	nu := fileSig{Size: 20, ModTime: 3, Inode: 101, Exec: true}
	_ = w.observe(nu, true)         // armed
	_ = w.observe(fileSig{}, false) // file gone mid-replace (rename window)
	if w.observe(nu, true) {
		t.Fatal("fired right after the file reappeared; stability must be re-earned")
	}
	if !w.observe(nu, true) {
		t.Fatal("did not fire once the reappeared image was stable")
	}
}

// The hand-off: the watcher DECIDES (set), the reader loop ACTS (take) exactly
// once per proposed image; a failed exec is handed back (failed/takeAdopt) so
// the watcher adopts it and stops proposing it.
func TestReexecState_SetTakeOnce_FailedAdopt(t *testing.T) {
	var rx reexecState
	if _, _, ok := rx.take(); ok {
		t.Fatal("take with nothing due must report false")
	}
	sig := fileSig{Size: 20, ModTime: 3, Inode: 101, Exec: true}
	rx.set("/x/wire", sig)
	rx.set("/x/wire", sig) // idempotent: the same image proposed twice is one due
	p, got, ok := rx.take()
	if !ok || p != "/x/wire" || got != sig {
		t.Fatalf("take: ok=%v path=%q sig=%+v", ok, p, got)
	}
	if _, _, ok := rx.take(); ok {
		t.Fatal("a due image must be consumed by one take")
	}
	if _, ok := rx.takeAdopt(); ok {
		t.Fatal("nothing failed yet, nothing to adopt")
	}
	rx.failed(sig)
	a, ok := rx.takeAdopt()
	if !ok || a != sig {
		t.Fatalf("takeAdopt after failed: ok=%v sig=%+v", ok, a)
	}
	if _, ok := rx.takeAdopt(); ok {
		t.Fatal("adopt must be consumed once")
	}
}

func TestResumeEnv_SetsFlagOnceAndKeepsTheRest(t *testing.T) {
	in := []string{"PATH=/usr/bin", "EIGHT_MCP_RESUMED=1", "HTTP_MCP_HUB=http://127.0.0.1:7070", "EIGHT_MCP_RESUMED=0"}
	out := resumeEnv(in)
	n := 0
	for _, kv := range out {
		switch kv {
		case "EIGHT_MCP_RESUMED=1":
			n++
		case "EIGHT_MCP_RESUMED=0":
			t.Fatal("stale resumed flag survived")
		}
	}
	if n != 1 {
		t.Fatalf("resumed flag set %d times, want exactly 1: %v", n, out)
	}
	if out[0] != "PATH=/usr/bin" || out[1] != "HTTP_MCP_HUB=http://127.0.0.1:7070" {
		t.Fatalf("other vars not preserved in order: %v", out)
	}
}

func TestReexecEnabled_DefaultOnOffByZero(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if !reexecEnabled(env(map[string]string{})) {
		t.Fatal("default must be ON")
	}
	if reexecEnabled(env(map[string]string{"EIGHT_MCP_REEXEC": "0"})) {
		t.Fatal("EIGHT_MCP_REEXEC=0 must disable")
	}
	if !reexecEnabled(env(map[string]string{"EIGHT_MCP_REEXEC": "1"})) {
		t.Fatal("EIGHT_MCP_REEXEC=1 must stay on")
	}
	if !resumedAfterReexec(env(map[string]string{"EIGHT_MCP_RESUMED": "1"})) || resumedAfterReexec(env(map[string]string{})) {
		t.Fatal("resumedAfterReexec reads the flag")
	}
}

func TestSigOf_RealFileChangesAreSeen(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "wire")
	if err := os.WriteFile(p, []byte("one"), 0o755); err != nil {
		t.Fatal(err)
	}
	a, ok := sigOf(p)
	if !ok || !a.Exec || a.Size != 3 {
		t.Fatalf("sigOf: ok=%v sig=%+v", ok, a)
	}
	// an atomic replace: write a sibling, rename over → new inode, new size
	q := filepath.Join(dir, "wire.new")
	if err := os.WriteFile(q, []byte("two-two"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(q, p); err != nil {
		t.Fatal(err)
	}
	b, ok := sigOf(p)
	if !ok || !sigChanged(a, b) || b.Size != 7 {
		t.Fatalf("replace not seen: a=%+v b=%+v ok=%v", a, b, ok)
	}
	if _, ok := sigOf(filepath.Join(dir, "missing")); ok {
		t.Fatal("missing file must report !ok")
	}
	if _, ok := sigOf(dir); ok {
		t.Fatal("a directory must report !ok")
	}
}
