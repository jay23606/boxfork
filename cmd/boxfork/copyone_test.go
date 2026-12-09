package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"boxfork/internal/api"
	"boxfork/internal/apitest"
	"boxfork/internal/client"
)

// The helper says what a path of the sandbox is, and that answer chooses
// which of the two copies runs: the copy of a tree or the copy of one file.
// So neither of the two may be a way around the bounds of the other. The
// tests below are a sandbox that answers "file" for the path that the end of
// a run prints, which is the directory of the work.

// saying is a daemon of one sandbox that answers the stat of every path with
// one type, and the read of every path with a body that it writes itself.
func saying(t *testing.T, kind string, write func(w http.ResponseWriter)) *client.Client {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/files/stat"):
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{
				"name": "work", "path": r.URL.Query().Get("path"), "type": kind, "size": 1, "mode": "0777",
			})
		case strings.HasSuffix(r.URL.Path, "/files"):
			write(w)
		default:
			api.WriteError(w, http.StatusNotFound, "not_found", "nothing here")
		}
	}))
	t.Cleanup(ts.Close)
	c, err := client.New(ts.URL, apitest.Key)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A body of any length, with no length of its own in the answer: a stream
// that only the sandbox ends.
func streamOf(total int64) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set(api.ModeHeader, "0777")
		chunk := make([]byte, 64<<10)
		for sent := int64(0); sent < total; sent += int64(len(chunk)) {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}
}

// A path that the sandbox calls a file is copied with the same bound on the
// bytes as a tree, so a stream with no end does not fill the disk of the
// person. Nothing of such a copy is left under the name that the person gave.
func TestCopyOutOfOneFileStopsAtTheBoundOfTheBytes(t *testing.T) {
	lim := copyBounds()
	lim.bytes = 256 << 10
	dir := t.TempDir()
	dst := filepath.Join(dir, "work-sbx_x")
	c := saying(t, "file", streamOf(4<<20))
	err := copyFile(context.Background(), c, "sbx_x:/work", dst, lim)
	if err == nil {
		t.Fatal("a stream of 4 MiB was written whole, with a bound of 256 KiB")
	}
	if !strings.Contains(err.Error(), "256 KiB") {
		t.Errorf("the error does not give the bound: %v", err)
	}
	if _, err := os.Lstat(dst); err == nil {
		t.Error("the copy that passed the bound is on the disk under the name of the person")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".boxfork-cp-*")); len(left) != 0 {
		t.Errorf("the copy left %v behind", left)
	}
}

// The mode of such a copy is boxfork's own as well. 0777 of the sandbox is
// the mode of a program, so the file is 0755 and never 0777.
func TestCopyOutOfOneFileTakesNoModeOfTheSandbox(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want os.FileMode
	}{
		{"0777", 0o755},
		{"0666", 0o644},
		{"6777", 0o755},
		{"0000", 0o644},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			c := saying(t, "file", func(w http.ResponseWriter) {
				w.Header().Set(api.ModeHeader, tc.mode)
				w.Header().Set("Content-Length", "2")
				w.Write([]byte("hi"))
			})
			dst := filepath.Join(t.TempDir(), "out")
			if err := copyFile(context.Background(), c, "sbx_x:/work/x", dst, copyBounds()); err != nil {
				t.Fatalf("the copy: %v", err)
			}
			st, err := os.Lstat(dst)
			if err != nil || st.Mode().Perm() != tc.want {
				t.Errorf("the mode %s of the sandbox came out as %v (%v), want %v", tc.mode, st.Mode().Perm(), err, tc.want)
			}
			if err == nil && st.Mode()&(os.ModeSetuid|os.ModeSetgid|os.ModeSticky) != 0 {
				t.Errorf("the mode %s of the sandbox came out as %v", tc.mode, st.Mode())
			}
		})
	}
}

// What the person sees for each kind of destination. An honest sandbox sends
// one file, and the three cases are: a file that is there, a directory, and a
// link. The name under which the file lands is the name that the person
// typed, and no name of the sandbox is used.
func TestCopyOutOfOneFileWritesWhereThePersonSaid(t *testing.T) {
	const body = "by the sandbox"
	file := func(w http.ResponseWriter) {
		w.Header().Set(api.ModeHeader, "0644")
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		w.Write([]byte(body))
	}

	t.Run("a destination that is a file is replaced", func(t *testing.T) {
		c := saying(t, "file", file)
		dst := filepath.Join(t.TempDir(), "result.json")
		if err := os.WriteFile(dst, []byte(ownFile), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := copyFile(context.Background(), c, "sbx_x:/work/result.json", dst, copyBounds()); err != nil {
			t.Fatalf("the copy: %v", err)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != body {
			t.Errorf("the destination holds %q (%v), want the file of the sandbox", got, err)
		}
	})

	t.Run("a destination that is a directory takes the name of the path", func(t *testing.T) {
		c := saying(t, "file", file)
		into := t.TempDir()
		if err := copyFile(context.Background(), c, "sbx_x:/work/result.json", into, copyBounds()); err != nil {
			t.Fatalf("the copy: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(into, "result.json")); err != nil || string(got) != body {
			t.Errorf("the file in the directory is %q (%v)", got, err)
		}
	})

	t.Run("a destination that is a link is replaced and not written through", func(t *testing.T) {
		c := saying(t, "file", file)
		dir := t.TempDir()
		victim := filepath.Join(dir, "victim.txt")
		if err := os.WriteFile(victim, []byte(ownFile), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, target := range []string{victim, filepath.Join(dir, "not-there")} {
			link := filepath.Join(t.TempDir(), "result.json")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if err := copyFile(context.Background(), c, "sbx_x:/work/result.json", link, copyBounds()); err != nil {
				t.Fatalf("the copy onto a link to %s: %v", target, err)
			}
			if st, err := os.Lstat(link); err != nil || !st.Mode().IsRegular() {
				t.Errorf("the destination is %v (%v), want a regular file in the place of the link", st, err)
			}
		}
		if got, err := os.ReadFile(victim); err != nil || string(got) != ownFile {
			t.Errorf("the file that the link pointed at holds %q (%v)", got, err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "not-there")); err == nil {
			t.Error("the copy made the file that a dangling link named")
		}
	})

	t.Run("a destination that is a link to a directory is that directory", func(t *testing.T) {
		c := saying(t, "file", file)
		into := t.TempDir()
		link := filepath.Join(t.TempDir(), "to-dir")
		if err := os.Symlink(into, link); err != nil {
			t.Fatal(err)
		}
		if err := copyFile(context.Background(), c, "sbx_x:/work/result.json", link, copyBounds()); err != nil {
			t.Fatalf("the copy into a link to a directory: %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(into, "result.json")); err != nil || string(got) != body {
			t.Errorf("the file in the directory behind the link is %q (%v)", got, err)
		}
	})
}

// copyWait bounds one copy of a test. The bound on the time of a copy in
// these tests is 50 ms, so a copy that is still there seconds later waits for
// something which never comes: it must fail its own test, by name, and not
// time the whole package out.
const copyWait = 10 * time.Second

// stoppedAtMost runs one copy and gives up after that time.
func stoppedAtMost(t *testing.T, what string, copy func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- copy() }()
	select {
	case err := <-done:
		return err
	case <-time.After(copyWait):
		t.Fatalf("%s: the copy still runs %v later", what, copyWait)
		return nil
	}
}

// A copy out has a bound on the time it waits with nothing arriving. A
// sandbox that answers no listing, or that sends one byte and then stops,
// does not hold the command for the life of the sandbox.
func TestCopyOutStopsWhenNothingArrivesForTooLong(t *testing.T) {
	// held blocks a handler of the test. The copy must return by itself, and
	// each test then lets the handler go with a deferred close: that runs
	// before the cleanup that closes the test server, which waits for its
	// handlers.
	short := func() copyLimits {
		lim := copyBounds()
		lim.stall = 50 * time.Millisecond
		return lim
	}

	t.Run("a listing that never arrives", func(t *testing.T) {
		held := make(chan struct{})
		defer close(held)
		h := newHome(t)
		bad := &hostile{list: func(string) []map[string]any {
			<-held
			return nil
		}}
		err := stoppedAtMost(t, "a listing that never arrives", func() error {
			_, err := copyOut(context.Background(), bad.client(t), "sbx_x", "/work", h.out, short())
			return err
		})
		if err == nil {
			t.Fatal("a listing that never arrives was waited for")
		}
		for _, want := range []string{"not complete", "50ms"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error does not say %q: %v", want, err)
			}
		}
	})

	t.Run("a body that stops in the middle", func(t *testing.T) {
		held := make(chan struct{})
		defer close(held)
		h := newHome(t)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/files/list"):
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"entries": []map[string]any{ent("slow", "file", 1<<20, "0644")},
				})
			case strings.HasSuffix(r.URL.Path, "/files"):
				w.Header().Set(api.ModeHeader, "0644")
				w.Write(make([]byte, 64<<10))
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
				<-held
			}
		}))
		t.Cleanup(ts.Close)
		c, err := client.New(ts.URL, apitest.Key)
		if err != nil {
			t.Fatal(err)
		}
		err = stoppedAtMost(t, "a body that stops in the middle", func() error {
			_, err := copyOut(context.Background(), c, "sbx_x", "/work", h.out, short())
			return err
		})
		if err == nil {
			t.Fatal("a body that stops in the middle was waited for")
		}
		for _, want := range []string{"not complete", "50ms"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("the error does not say %q: %v", want, err)
			}
		}
	})

	t.Run("one file whose body never arrives", func(t *testing.T) {
		held := make(chan struct{})
		defer close(held)
		c := saying(t, "file", func(w http.ResponseWriter) {
			<-held
		})
		dst := filepath.Join(t.TempDir(), "out")
		err := stoppedAtMost(t, "a body that never arrives", func() error {
			return copyFile(context.Background(), c, "sbx_x:/work/x", dst, short())
		})
		if err == nil {
			t.Fatal("a body that never arrives was waited for")
		}
		if !strings.Contains(err.Error(), "50ms") {
			t.Errorf("the error does not give the bound: %v", err)
		}
		if _, err := os.Lstat(dst); err == nil {
			t.Error("the copy that stopped is on the disk under the name of the person")
		}
	})

	t.Run("a stat that never arrives", func(t *testing.T) {
		held := make(chan struct{})
		defer close(held)
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-held
		}))
		t.Cleanup(ts.Close)
		c, err := client.New(ts.URL, apitest.Key)
		if err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(t.TempDir(), "out")
		err = stoppedAtMost(t, "a stat that never arrives", func() error {
			return copyFile(context.Background(), c, "sbx_x:/work", out, short())
		})
		if err == nil {
			t.Fatal("a stat that never arrives was waited for")
		}
		if !strings.Contains(err.Error(), "50ms") {
			t.Errorf("the error does not give the bound: %v", err)
		}
	})
}
