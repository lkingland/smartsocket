// Command pinentry-smart routes the GPG PIN prompt to the remote client's native
// pinentry (e.g. pinentry-mac) over a reverse-forwarded socket when the client is
// connected, and falls back to a local pinentry otherwise.
//
// gpg-agent execs this and speaks the Assuan pinentry protocol over stdin/stdout.
// In Assuan the pinentry (server) speaks first with an "OK" greeting, so we dial
// the forwarded socket and only commit once we've seen that greeting; any failure
// before then leaves gpg-agent's stdin untouched, so the fallback gets a clean
// dialogue. The forwarded socket exists iff the client->server SSH session is up
// (the client RemoteForwards it; sshd StreamLocalBindUnlink=yes clears it on
// teardown), so its presence is a reliable "client connected" signal.
// Once committed, the relay ends when either side does, so a client that leaves
// mid-prompt fails the prompt instead of holding the card.
// See README "Pinentry Forwarding".
package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// socketPath is the forwarded pinentry socket; overridable for testing.
func socketPath() string {
	if s := os.Getenv("PINENTRY_SMART_SOCKET"); s != "" {
		return s
	}
	return "/run/user/" + strconv.Itoa(os.Getuid()) + "/gnupg/S.pinentry"
}

// fallbackProgram is the local pinentry used when no remote is available.
func fallbackProgram() string {
	if p := os.Getenv("PINENTRY_SMART_FALLBACK"); p != "" {
		return p
	}
	return "/usr/bin/pinentry-curses"
}

func main() {
	switch forward(os.Stdin, os.Stdout, socketPath()) {
	case answered:
		return
	case abandoned:
		fmt.Fprintln(os.Stderr, "pinentry-smart: the forwarded pinentry went away mid-dialogue")
		os.Exit(1)
	}
	fallback()
}

// outcome is how a forward ended.
type outcome int

const (
	// notForwarded: no live remote pinentry, and in is untouched; run the local one.
	notForwarded outcome = iota
	// answered: the dialogue finished (the far end closed after gpg-agent's
	// BYE), or gpg-agent hung up first and nothing waits on an answer.
	answered
	// abandoned: the far end went away mid-dialogue (the client left with the
	// prompt open). The process ends, so its closed stdout fails gpg-agent's
	// pending read and frees the card; the non-zero exit marks it in the logs.
	abandoned
)

// hangupGrace bounds how long the far end may take to finish once gpg-agent
// has hung up; overridable for testing.
var hangupGrace = 5 * time.Second

// forward relays the Assuan pinentry dialogue to a live remote pinentry over the
// forwarded socket. It returns notForwarded WITHOUT reading from in if the far end
// is not a live pinentry (no socket, dial failure, or no "OK" greeting), so the
// caller can fall back cleanly: gpg-agent waits for the greeting before sending
// anything, so in is untouched until we've committed.
//
// Once committed, the relay ends when either side does. It must not wait on
// both: when the client leaves mid-prompt, gpg-agent is still waiting for an
// answer and will never write again, and a relay waiting to read it would hold
// the card for as long as gpg-agent lives.
func forward(in io.Reader, out io.Writer, sock string) outcome {
	fi, err := os.Stat(sock)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return notForwarded
	}
	conn, err := net.DialTimeout("unix", sock, 2*time.Second)
	if err != nil {
		return notForwarded
	}
	defer conn.Close()
	// A live pinentry must send the Assuan "OK" greeting. A down/stale responder
	// (socket present but no listener behind the tunnel) yields EOF or garbage.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	br := bufio.NewReader(conn)
	greeting, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(greeting, "OK") {
		return notForwarded
	}
	_ = conn.SetReadDeadline(time.Time{}) // interactive from here on

	io.WriteString(out, greeting) // relay the greeting we already consumed
	var bye atomic.Bool
	agentDone := make(chan struct{})
	remoteDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		relayCommands(in, conn, &bye)
	}()
	go func() {
		defer close(remoteDone)
		io.Copy(out, br) // br first, to drain anything buffered after the greeting
	}()
	select {
	case <-remoteDone:
		if bye.Load() {
			return answered
		}
		return abandoned
	case <-agentDone:
		if uc, ok := conn.(*net.UnixConn); ok {
			uc.CloseWrite()
		}
		select {
		case <-remoteDone:
		case <-time.After(hangupGrace):
		}
		return answered
	}
}

// relayCommands copies gpg-agent's commands to the far end a line at a time
// (Assuan is line-based), noting a BYE before it is sent, so that the far end
// closing in reply reads as the dialogue's end. It returns when gpg-agent's side
// ends or the far end can no longer be written.
func relayCommands(in io.Reader, conn net.Conn, bye *atomic.Bool) {
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadString('\n')
		if line != "" {
			if strings.TrimRight(line, "\r\n") == "BYE" {
				bye.Store(true)
			}
			if _, werr := io.WriteString(conn, line); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// fallback REPLACES this process with the local pinentry (syscall.Exec, not a
// fork) so the pinentry inherits gpg-agent's exact process context — same PID,
// fds, and process group / controlling tty. A forked child (exec.Command.Run)
// lands in a different process group and can't grab the tty's foreground to read
// the PIN → "agent refused operation". This mirrors a shell `exec`.
func fallback() {
	path, err := exec.LookPath(fallbackProgram())
	if err != nil {
		os.Exit(2)
	}
	argv := append([]string{path}, os.Args[1:]...)
	if err := syscall.Exec(path, argv, os.Environ()); err != nil {
		os.Exit(2)
	}
}
