package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// startFakePinentry serves a unix socket that optionally sends an Assuan greeting
// and then echoes the dialogue (so the relay can be observed end-to-end).
func startFakePinentry(t *testing.T, greeting string, echo bool) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "pe.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				if greeting != "" {
					io.WriteString(c, greeting)
				}
				if echo {
					io.Copy(c, c) // echo gpg-agent's commands back until EOF
				}
			}(c)
		}
	}()
	return sock
}

func TestForwardLiveRemote(t *testing.T) {
	sock := startFakePinentry(t, "OK Pleased to meet you\n", true)
	// gpg-agent's side ends at once: the relay must half-close the socket so the
	// far end finishes, rather than wait out the grace.
	orig := hangupGrace
	t.Cleanup(func() { hangupGrace = orig })
	hangupGrace = time.Hour
	out := &syncBuffer{}
	if got := within(t, 2*time.Second, func() outcome { return forward(strings.NewReader("GETPIN\n"), out, sock) }); got != answered {
		t.Fatalf("live remote: %v, want answered", got)
	}
	got := out.String()
	if !strings.HasPrefix(got, "OK ") {
		t.Errorf("greeting not relayed first: %q", got)
	}
	if !strings.Contains(got, "GETPIN") {
		t.Errorf("dialogue not piped through: %q", got)
	}
}

func TestForwardDeadResponder(t *testing.T) {
	// socket present, but the responder sends no greeting and closes — must fail
	// closed (return false) so the caller falls back, WITHOUT having consumed in.
	sock := startFakePinentry(t, "", false)
	in := strings.NewReader("SHOULD-NOT-BE-READ\n")
	if got := forward(in, &bytes.Buffer{}, sock); got != notForwarded {
		t.Errorf("dead responder: %v, want notForwarded", got)
	}
	if n, _ := io.Copy(io.Discard, in); n == 0 {
		t.Error("input was consumed on the fail-closed path; fallback would get a truncated dialogue")
	}
}

func TestForwardNonOKGreeting(t *testing.T) {
	// a connectable endpoint that isn't a pinentry (no OK greeting) → false.
	sock := startFakePinentry(t, "garbage not assuan\n", false)
	if got := forward(strings.NewReader("x"), &bytes.Buffer{}, sock); got != notForwarded {
		t.Errorf("non-OK greeting: %v, want notForwarded", got)
	}
}

func TestForwardNoSocket(t *testing.T) {
	if got := forward(strings.NewReader("x"), &bytes.Buffer{}, filepath.Join(t.TempDir(), "nope.sock")); got != notForwarded {
		t.Errorf("missing socket: %v, want notForwarded", got)
	}
}

// startHangupPinentry greets, then closes the connection: the far end of the
// forward going away (a client that left mid-prompt).
func startHangupPinentry(t *testing.T) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "pe.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		io.WriteString(c, "OK Pleased to meet you\n")
		c.Close()
	}()
	return sock
}

func TestForwardEndsWhenTheFarEndLeaves(t *testing.T) {
	// gpg-agent's side stays silent, waiting for an answer that will never come:
	// the relay must still end once the client is gone, so the card is released.
	sock := startHangupPinentry(t)
	in, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	if got := within(t, 3*time.Second, func() outcome { return forward(in, io.Discard, sock) }); got != abandoned {
		t.Errorf("the far end left mid-dialogue: %v, want abandoned (a non-zero exit, so gpg-agent sees an error)", got)
	}
}

// within runs f and fails the test if it does not return in d: the relay must
// never be what holds the card.
func within(t *testing.T, d time.Duration, f func() outcome) outcome {
	t.Helper()
	got := make(chan outcome, 1)
	go func() { got <- f() }()
	select {
	case o := <-got:
		return o
	case <-time.After(d):
		t.Fatal("the relay is still waiting")
		return 0
	}
}

// startByePinentry greets, then answers gpg-agent's BYE as a pinentry does,
// and closes: the normal end of a prompt he answered.
func startByePinentry(t *testing.T) string {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "pe.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "OK Pleased to meet you\n")
		line, _ := bufio.NewReader(c).ReadString('\n')
		if line == "BYE\n" {
			io.WriteString(c, "OK closing connection\n")
		}
	}()
	return sock
}

func TestForwardAnsweredDialogueEndsClean(t *testing.T) {
	// The far end closing after BYE is the dialogue finishing, not a client
	// leaving. gpg-agent's side is held open here so the far end closes first.
	sock := startByePinentry(t)
	in, w := io.Pipe()
	t.Cleanup(func() { w.Close() })
	go io.WriteString(w, "BYE\n")
	out := &syncBuffer{}
	if got := within(t, 3*time.Second, func() outcome { return forward(in, out, sock) }); got != answered {
		t.Errorf("BYE, then the far end closed: %v, want answered", got)
	}
	if !strings.Contains(out.String(), "OK closing connection") {
		t.Errorf("the BYE reply was not relayed: %q", out.String())
	}
}

func TestForwardGpgAgentLeavingIsBounded(t *testing.T) {
	// gpg-agent hangs up and the far end never answers the hang-up: the relay
	// gives the far end a short grace to finish, then ends anyway.
	sock := filepath.Join(t.TempDir(), "pe.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		io.WriteString(c, "OK Pleased to meet you\n")
		io.Copy(io.Discard, c)
		<-stuck
	}()
	orig := hangupGrace
	t.Cleanup(func() { hangupGrace = orig })
	hangupGrace = 100 * time.Millisecond
	if got := within(t, 3*time.Second, func() outcome { return forward(strings.NewReader(""), io.Discard, sock) }); got != answered {
		t.Errorf("gpg-agent left first: %v, want answered (nothing is waiting on an answer)", got)
	}
}

// syncBuffer is a bytes.Buffer safe to read while the relay writes to it.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestMain lets a test run this binary as pinentry-smart itself.
func TestMain(m *testing.M) {
	if os.Getenv("PINENTRY_SMART_TEST_AS_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestAnAbandonedPromptExitsNonZero(t *testing.T) {
	// gpg-agent reads a pinentry's failure from its exit, so a prompt whose
	// client left must not end as a success. The fallback names a path that does
	// not exist, so no real pinentry can run, and its failure (2) is told apart.
	sock := startHangupPinentry(t)
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(),
		"PINENTRY_SMART_TEST_AS_MAIN=1",
		"PINENTRY_SMART_SOCKET="+sock,
		"PINENTRY_SMART_FALLBACK="+filepath.Join(t.TempDir(), "no-pinentry"))
	stdin, err := cmd.StdinPipe() // held open: gpg-agent still waiting
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close() })
	cmd.Stdout = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	select {
	case err := <-exited:
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			t.Errorf("exit: %v, want status 1", err)
		}
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("pinentry-smart is still running after its client left")
	}
}
