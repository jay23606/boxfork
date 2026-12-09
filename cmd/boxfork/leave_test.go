package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// gone waits until the daemon has no sandboxes left.
func (c *cli) gone(what string) {
	c.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); len(c.d.Manager.List()) != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			c.t.Fatalf("%s: %d sandboxes are left", what, len(c.d.Manager.List()))
		}
	}
}

// mcp starts "boxfork mcp" with its streams in the test's hands.
func (c *cli) mcp(args ...string) (*exec.Cmd, io.WriteCloser, io.ReadCloser) {
	c.t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"mcp"}, args...)...)
	cmd.Env = c.env
	in, err := cmd.StdinPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		c.t.Fatal(err)
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		c.t.Fatal(err)
	}
	c.t.Cleanup(func() { cmd.Process.Kill() })
	return cmd, in, out
}

func exited(t *testing.T, cmd *exec.Cmd) *os.ProcessState {
	t.Helper()
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("boxfork mcp did not exit")
	}
	return cmd.ProcessState
}

const firstCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"command":"true"}}}` + "\n"

// However the agent goes, the sandboxes its session started go with it.
// These are the ways that used to end the process before it cleaned up.
func TestMCPCleansUpHoweverTheAgentLeaves(t *testing.T) {
	t.Run("the agent closes both streams while a call is finishing", func(t *testing.T) {
		c := newCLI(t)
		cmd, in, out := c.mcp()
		io.WriteString(in, firstCall)
		if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		// A sandbox with no timeout: left behind, it would never go.
		io.WriteString(in, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sandbox_create","arguments":{"timeout_seconds":0}}}`+"\n")
		io.WriteString(in, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"sandbox_exec","arguments":{"command":"sleep 1; echo late"}}}`+"\n")
		time.Sleep(300 * time.Millisecond)
		// The answer to the call still running will be written to a pipe
		// nobody reads.
		out.Close()
		in.Close()
		if st := exited(t, cmd); !st.Success() {
			t.Fatalf("boxfork mcp ended with %v", st)
		}
		c.gone("after both streams closed")
	})

	t.Run("the agent stops reading and keeps its end of the input open", func(t *testing.T) {
		c := newCLI(t)
		cmd, in, out := c.mcp()
		defer in.Close()
		io.WriteString(in, firstCall)
		if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
			t.Fatal(err)
		}
		out.Close()
		io.WriteString(in, `{"jsonrpc":"2.0","id":2,"method":"ping"}`+"\n")
		if st := exited(t, cmd); !st.Success() {
			t.Fatalf("boxfork mcp ended with %v", st)
		}
		c.gone("after the agent stopped reading")
	})

	for name, sig := range map[string]syscall.Signal{"its terminal is closed": syscall.SIGHUP, "it is asked to stop": syscall.SIGTERM, "it is interrupted": syscall.SIGINT} {
		t.Run(name, func(t *testing.T) {
			c := newCLI(t)
			cmd, in, out := c.mcp()
			defer in.Close()
			io.WriteString(in, firstCall)
			if _, err := bufio.NewReader(out).ReadString('\n'); err != nil {
				t.Fatal(err)
			}
			if len(c.d.Manager.List()) != 1 {
				t.Fatal("no sandbox to clean up")
			}
			cmd.Process.Signal(sig)
			exited(t, cmd)
			c.gone("after " + sig.String())
		})
	}
}

// One file that comes out of a sandbox has a mode of boxfork's own, as each
// file of a directory that comes out has: 0755 where the sandbox says the
// file is a program, and 0644 for every other file. The sandbox chooses that
// one bit and nothing else, so no set-uid bit, set-gid bit or sticky bit of
// the sandbox arrives.
func TestCopyOutOfOneFileGivesItAModeOfBoxforksOwn(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	for name, mode := range map[string]os.FileMode{
		"run.sh":  0o755,
		"private": 0o600,
		"shared":  0o666,
		"setuid":  os.ModeSetuid | 0o777,
	} {
		src := filepath.Join(c.dir, "in-"+name)
		if err := os.WriteFile(src, []byte("#!/bin/sh\necho ran\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(src, mode); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(c.dir, "out-"+name)
		c.ok("cp", id+":"+src, dst)
		want := os.FileMode(0o644)
		if mode.Perm()&0o111 != 0 {
			want = 0o755
		}
		st, err := os.Stat(dst)
		if err != nil || st.Mode().Perm() != want {
			t.Errorf("%s (%v) was copied out as %v (%v), want %v", name, mode, st.Mode().Perm(), err, want)
		}
		if err == nil && st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
			t.Errorf("%s came out with the mode %v", name, st.Mode())
		}
	}
	if out, err := exec.Command(filepath.Join(c.dir, "out-run.sh")).Output(); err != nil || string(out) != "ran\n" {
		t.Fatalf("the copied script: %q, %v", out, err)
	}
	// Over a file that is there, the mode is boxfork's own as well: the file
	// that was there is replaced and nothing of its mode stays.
	c.ok("cp", id+":"+filepath.Join(c.dir, "in-private"), filepath.Join(c.dir, "out-run.sh"))
	if st, _ := os.Stat(filepath.Join(c.dir, "out-run.sh")); st.Mode().Perm() != 0o644 {
		t.Fatalf("copied over a runnable file, a file that is no program is %v, want 0644", st.Mode().Perm())
	}
	if left, _ := filepath.Glob(filepath.Join(c.dir, ".boxfork-cp-*")); len(left) != 0 {
		t.Fatalf("copies left %v", left)
	}
}

// exec --stdin hands the command this program's input byte for byte.
func TestExecStdinIsNotOnlyText(t *testing.T) {
	c := newCLI(t)
	id := c.ok("create")
	raw := make([]byte, 1024)
	for i := range raw {
		raw[i] = byte(i)
	}
	got := filepath.Join(c.dir, "got.bin")
	if o := c.runWith(string(raw), "exec", "--stdin", id, "cat > "+got); o.status != 0 {
		t.Fatalf("exec --stdin: %+v", o)
	}
	if b, err := os.ReadFile(got); err != nil || !bytes.Equal(b, raw) {
		t.Fatalf("%d bytes arrived of %d (%v)", len(b), len(raw), err)
	}
	// No input at all is the end of input, not a command left waiting.
	if o := c.runWith("", "exec", "--stdin", "--timeout", "20s", id, "cat; echo done"); o.status != 0 || o.stdout != "done\n" {
		t.Fatalf("exec --stdin with nothing to send: %+v", o)
	}
}

// A proxy named in the environment is for the world outside. A daemon on
// this machine is talked to directly, so its key is not handed to the proxy.
func TestALocalDaemonIsNotReachedThroughAProxy(t *testing.T) {
	c := newCLI(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var heard atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			heard.Add(1)
			conn.Close()
		}
	}()
	proxy := "http://" + l.Addr().String()
	c.env = append(c.env, "http_proxy="+proxy, "HTTP_PROXY="+proxy, "https_proxy="+proxy, "all_proxy="+proxy, "no_proxy=", "NO_PROXY=")
	id := c.ok("create")
	var list []map[string]any
	if err := json.Unmarshal([]byte(c.ok("ls", "--json")), &list); err != nil || len(list) != 1 || list[0]["id"] != id {
		t.Fatalf("ls with a proxy in the environment: %v %v", list, err)
	}
	if !strings.Contains(c.ok("exec", id, "echo direct"), "direct") {
		t.Fatal("exec with a proxy in the environment")
	}
	if n := heard.Load(); n != 0 {
		t.Fatalf("the proxy was sent %d requests meant for the local daemon", n)
	}
}
