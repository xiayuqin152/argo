package ptyd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"loom/internal/peercred"
	"loom/internal/procid"
	"loom/internal/testisolate"
)

func TestAgentEnterRefusesUnseenKeyboardInput(t *testing.T) {
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	defer writer.Close()
	term := newTestTerminal(writer, Info{Alive: true, Cols: 80, Rows: 24,
		Agent: json.RawMessage(`{"run":"r","launch":"l"}`)}, 1024)
	defer term.releaseScreenEmulator()
	s := &Server{terms: map[string]*terminal{"t": term}}
	screen := func() KeyboardState {
		return s.request(Request{Op: "screen", ID: "t"}).Screen.Keyboard
	}
	enter := Request{Op: "input-agent", ID: "t", Run: "r", Launch: "l", Data: []byte("\r"), Keyboard: screen()}
	if enter.Keyboard.PID != os.Getpid() || enter.Keyboard.Seq != 0 {
		t.Fatalf("first screen: %+v", enter.Keyboard)
	}
	if err := term.inputAgent("r", "l", []byte("paste"), true); err != nil {
		t.Fatal(err)
	}
	if err := term.inputAuto([]byte("\x1b[1;1R")); err != nil || !s.request(enter).OK {
		t.Fatalf("paste or terminal reply counted as a key: %v", err)
	}
	// The check can pass and a key can still win the final write lock.
	ctx := WithKeyboard(t.Context(), enter.Keyboard)
	client, daemon := net.Pipe()
	defer client.Close()
	defer daemon.Close()
	wire := Request{Op: "input-agent", ID: "t", Run: "r", Launch: "l", Data: []byte("\r")}
	if started, err := inputAfterHello(ctx, client, os.Getpid()+1, wire, nil); started || !errors.Is(err, ErrKeyboardChanged) {
		t.Fatalf("reconnected to a replacement daemon: started=%v err=%v", started, err)
	}
	go func() {
		defer daemon.Close()
		var req Request
		if readJSON(daemon, &req) == nil && term.input([]byte("\x15")) == nil {
			WriteJSON(daemon, s.request(req))
		}
	}()
	if started, err := inputAfterHello(ctx, client, os.Getpid(), wire, nil); !started || !errors.Is(err, ErrKeyboardChanged) {
		t.Fatalf("stale Enter accepted before keyboard echo: started=%v err=%v", started, err)
	}
	enter.Keyboard = screen() // cached pixels, fresh keyboard
	if enter.Keyboard.Seq != 1 || !s.request(enter).OK {
		t.Fatalf("fresh Enter refused: %+v", enter.Keyboard)
	}
	enter.Keyboard.PID++
	if s.request(enter).Error != ErrKeyboardChanged.Error() {
		t.Fatal("accepted a snapshot from another daemon")
	}
	enter.Keyboard = KeyboardState{}
	legacy, err := json.Marshal(enter)
	if err != nil || strings.Contains(string(legacy), "keyboard") || !s.request(enter).OK {
		t.Fatalf("legacy input-agent: %s, err = %v", legacy, err)
	}
	writer.Close()
	if got, err := io.ReadAll(reader); err != nil || string(got) != "paste\x1b[1;1R\r\x15\r\r" {
		t.Fatalf("input = %q, err = %v", got, err)
	}
}

// Use the wire operation here so an older daemon cannot silently ignore an
// added field on the ordinary input operation.
func agentInputRequest(t *testing.T, c *Client, id, run, launch, text string) Response {
	t.Helper()
	conn, err := c.dial()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := WriteJSON(conn, map[string]any{"op": "input-agent", "id": id, "run": run, "launch": launch, "data": []byte(text)}); err != nil {
		t.Fatal(err)
	}
	var response Response
	if err := readJSON(conn, &response); err != nil {
		t.Fatal(err)
	}
	return response
}

func TestAgentInputIsBoundToLaunch(t *testing.T) {
	t.Parallel()
	dir := shortTemp(t)
	s := NewServer()
	socket := filepath.Join(dir, "state", SocketName)
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)
	c := &Client{Socket: socket}
	term, err := s.create(CreateSpec{WS: "ws", CWD: dir, Command: []string{"/bin/sh", "-c", "stty raw -echo; echo READY; cat"},
		Agent: json.RawMessage(`{"run":"run-1","launch":"launch-1","engine":"claude"}`)})
	if err != nil {
		t.Fatal(err)
	}
	stream, _, err := c.Attach(term.meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	readUntil(t, stream, "READY")
	for _, ids := range [][2]string{{"run-2", "launch-1"}, {"run-1", "launch-2"}, {"run-1", ""}, {"", "launch-1"}} {
		if response := agentInputRequest(t, c, term.meta.ID, ids[0], ids[1], "FORBIDDEN"); response.OK {
			t.Fatalf("accepted changed identity %v", ids)
		}
	}
	if response := agentInputRequest(t, c, term.meta.ID, "run-1", "launch-1", "VALID"); !response.OK {
		t.Fatalf("current Agent input: %+v", response)
	}
	output, _ := readUntil(t, stream, "VALID")
	if strings.Contains(output, "FORBIDDEN") {
		t.Fatalf("rejected bytes reached the terminal: %q", output)
	}
	// Echoed output must keep draining while a paste exceeds the PTY queues.
	large := strings.Repeat("guarded-paste\n", 48*1024) + "LARGE-END"
	writeDone := make(chan Response, 1)
	go func() { writeDone <- agentInputRequest(t, c, term.meta.ID, "run-1", "launch-1", large) }()
	readUntil(t, stream, "LARGE-END")
	if response := <-writeDone; !response.OK {
		t.Fatalf("large paste: %s", response.Error)
	}
	wrapper := peercred.Process{PID: term.meta.PID, Start: procid.Start(term.meta.PID)}
	if response := s.releaseAgent(Request{Op: "release-agent", ID: term.meta.ID}, wrapper); !response.OK {
		t.Fatalf("release: %+v", response)
	}
	if response := agentInputRequest(t, c, term.meta.ID, "run-1", "launch-1", "AFTER-RELEASE"); response.OK {
		t.Fatal("old Agent input reached a released terminal")
	}
	if err := c.Input(term.meta.ID, []byte("USER-INPUT")); err != nil {
		t.Fatal(err)
	}
	output, _ = readUntil(t, stream, "USER-INPUT")
	if strings.Contains(output, "AFTER-RELEASE") {
		t.Fatalf("old Agent bytes reached user input: %q", output)
	}
}

func TestGuardedAgentClientRefusesOlderDaemonWithoutRawFallback(t *testing.T) {
	for _, operation := range []string{"input-agent", "release-agent-safe"} {
		t.Run(operation, func(t *testing.T) {
			socket := filepath.Join(shortTemp(t), "older.sock")
			listener, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			operations := make(chan string, 4)
			go func() {
				for {
					conn, err := listener.Accept()
					if err != nil {
						return
					}
					go func() {
						defer conn.Close()
						var request Request
						if readJSON(conn, &request) != nil || WriteJSON(conn, Response{OK: true, PID: 1}) != nil || readJSON(conn, &request) != nil {
							return
						}
						operations <- request.Op
						// This version accepts raw input and the unsafe old release.
						if request.Op == "input" || request.Op == "release-agent" {
							WriteJSON(conn, Response{OK: true, Command: []string{"/bin/sh"}})
						} else {
							WriteJSON(conn, Response{Error: fmt.Sprintf("unknown op %q", request.Op)})
						}
					}()
				}
			}()
			client := &Client{Socket: socket}
			if operation == "input-agent" {
				err = client.InputAgent("t1", "run", "launch", []byte("must-not-fall-back"), true)
				if !errors.Is(err, ErrAgentInputUnsupported) {
					t.Fatalf("older daemon refusal lost its error identity: %v", err)
				}
			} else {
				_, _, err = client.ReleaseAgent("t1")
			}
			if err == nil || strings.Contains(err.Error(), "unknown op") || !strings.Contains(err.Error(), "终端服务") {
				t.Fatalf("older daemon refusal: %v", err)
			}
			if got := <-operations; got != operation {
				t.Fatalf("sent %q, want %q", got, operation)
			}
			select {
			case extra := <-operations:
				t.Fatalf("unsafe downgrade to %s", extra)
			case <-time.After(30 * time.Millisecond):
			}
		})
	}
}

func TestAgentInputDisconnectIsNotRetried(t *testing.T) {
	socket := filepath.Join(shortTemp(t), "uncertain.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	writes := make(chan Request, 2)
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				var request Request
				if readJSON(conn, &request) != nil || WriteJSON(conn, Response{OK: true, PID: 1}) != nil || readJSON(conn, &request) != nil {
					return
				}
				writes <- request // accepted, then disconnect before acknowledgement
			}()
		}
	}()
	if err := (&Client{Socket: socket}).InputAgent("t1", "run", "launch", []byte("once"), true); err == nil {
		t.Fatal("unacknowledged input reported success")
	}
	if request := <-writes; request.Op != "input-agent" || string(request.Data) != "once" {
		t.Fatalf("unexpected input: %s %q", request.Op, request.Data)
	}
	select {
	case request := <-writes:
		t.Fatalf("uncertain input replayed as %s", request.Op)
	case <-time.After(30 * time.Millisecond):
	}
}

func TestReleaseAgentDiscardsUnconsumedInput(t *testing.T) {
	for _, operation := range []string{"release-agent", "release-agent-safe"} {
		t.Run(operation, func(t *testing.T) {
			dir := shortTemp(t)
			s := NewServer()
			if err := s.Listen(filepath.Join(dir, "state", SocketName)); err != nil {
				t.Fatal(err)
			}
			go s.Serve()
			t.Cleanup(s.Close)
			// The child deliberately leaves input unread until after handoff.
			gate := testisolate.NewGate(t)
			term, err := s.create(CreateSpec{WS: "ws", CWD: dir, Command: []string{"/bin/sh", "-c", `stty raw -echo; echo READY; ` + gate.Command() + ` || exit $?; IFS= read -r line; printf 'READ:%s\n' "$line"; sleep 60`},
				Agent: json.RawMessage(`{"run":"run-1","launch":"launch-1","engine":"other"}`)})
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{Socket: s.socket}
			stream, _, err := c.Attach(term.meta.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			readUntil(t, stream, "READY")
			if err := c.Input(term.meta.ID, []byte("stale\n")); err != nil {
				t.Fatal(err)
			}
			wrapper := peercred.Process{PID: term.meta.PID, Start: procid.Start(term.meta.PID)}
			if response := s.releaseAgent(Request{Op: operation, ID: term.meta.ID}, wrapper); !response.OK {
				t.Fatalf("handoff: %+v", response)
			}
			gate.Release()
			if err := c.Input(term.meta.ID, []byte("fresh\n")); err != nil {
				t.Fatal(err)
			}
			output, _ := readUntil(t, stream, "READ:")
			if !strings.Contains(output, "READ:fresh") || strings.Contains(output, "READ:stale") {
				t.Fatalf("unconsumed Agent input survived handoff: %q", output)
			}
		})
	}
}

func TestReleaseAgentWaitsForInputAndRefusesFlushFailure(t *testing.T) {
	dir := shortTemp(t)
	s := NewServer()
	if err := s.Listen(filepath.Join(dir, "state", SocketName)); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)
	term, err := s.create(CreateSpec{WS: "ws", CWD: dir, Command: []string{"/bin/sleep", "60"}, Agent: json.RawMessage(`{"run":"run-1","launch":"launch-1"}`)})
	if err != nil {
		t.Fatal(err)
	}
	wrapper := peercred.Process{PID: term.meta.PID, Start: procid.Start(term.meta.PID)}
	term.inputMu.Lock()
	done := make(chan Response, 1)
	go func() { done <- s.releaseAgent(Request{Op: "release-agent-safe", ID: term.meta.ID}, wrapper) }()
	select {
	case response := <-done:
		term.inputMu.Unlock()
		t.Fatalf("release bypassed the in-flight input: ok=%v error=%q", response.OK, response.Error)
	case <-time.After(30 * time.Millisecond):
	}
	_ = term.closeSession() // a failed flush must keep the Agent identity attached
	term.inputMu.Unlock()
	select {
	case response := <-done:
		if response.OK || len(term.info().Agent) == 0 || len(term.info().EndedAgent) != 0 {
			t.Fatalf("flush failure acknowledged a shell: ok=%v error=%q", response.OK, response.Error)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("release did not finish")
	}
}

// A wrapper stays alive after its CLI stops consuming a large paste. Handoff
// must interrupt the remaining write rather than wait for a reader that left.
func TestReleaseAgentInterruptsAPartlyConsumedPasteAfterResize(t *testing.T) {
	for _, mode := range []string{"agent", "raw", "auto", "queued"} {
		t.Run(mode, func(t *testing.T) {
			dir := shortTemp(t)
			s := NewServer()
			if err := s.Listen(filepath.Join(dir, "state", SocketName)); err != nil {
				t.Fatal(err)
			}
			go s.Serve()
			t.Cleanup(s.Close)
			gate := testisolate.NewGate(t)
			term, err := s.create(CreateSpec{WS: "ws", CWD: dir, Command: []string{"/bin/sh", "-c", `stty raw -echo; echo READY; dd bs=1 count=64 > consumed 2>/dev/null; touch cli-exited; ` + gate.Command() + ` || exit $?; IFS= read -r line; printf 'READ:%s\n' "$line"; sleep 60`},
				Agent: json.RawMessage(`{"run":"run-1","launch":"launch-1","engine":"other"}`)})
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{Socket: s.socket}
			stream, _, err := c.Attach(term.meta.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			readUntil(t, stream, "READY")
			// resize's ioctl must preserve the nonblocking master used by Agent writes.
			if err := c.Resize(term.meta.ID, 100, 30); err != nil {
				t.Fatal(err)
			}
			written := make(chan error, 1)
			go func() {
				data := []byte(strings.Repeat("stale-paste", 64*1024))
				switch mode {
				case "agent":
					written <- c.InputAgent(term.meta.ID, "run-1", "launch-1", data, true)
				case "raw":
					written <- c.Input(term.meta.ID, data)
				case "auto":
					written <- c.InputOrigin(term.meta.ID, data, false)
				case "queued":
					term.enqueueInput(data, true)
					written <- nil // attached-client frames have no delivery acknowledgement
				}
			}()
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
				if _, err := os.Stat(filepath.Join(dir, "cli-exited")); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("CLI did not consume its prefix")
				}
			}
			// These frames were accepted before handoff, while inputLoop was blocked
			// on the first paste. They must retain that old handoff at dequeue time.
			term.enqueueInput([]byte("queued-old-user\n"), true)
			term.enqueueInput([]byte("queued-old-DA\n"), false)
			wrapper := peercred.Process{PID: term.meta.PID, Start: procid.Start(term.meta.PID)}
			released := make(chan Response, 1)
			go func() { released <- s.releaseAgent(Request{Op: "release-agent-safe", ID: term.meta.ID}, wrapper) }()
			select {
			case response := <-released:
				if !response.OK {
					t.Fatalf("release after partial consumption: %s", response.Error)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("release is waiting for the CLI to consume input after it exited")
			}
			select {
			case err := <-written:
				if mode != "queued" && !IdentityChanged(err) {
					t.Fatalf("partly consumed paste was not refused: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("released Agent write did not finish")
			}
			gate.Release()
			if err := c.Input(term.meta.ID, []byte("fresh\n")); err != nil {
				t.Fatal(err)
			}
			output, _ := readUntil(t, stream, "READ:")
			if !strings.Contains(output, "READ:fresh") || strings.Contains(output, "stale-paste") || strings.Contains(output, "queued-old") {
				t.Fatalf("old paste entered the shell: %q", output)
			}
		})
	}
}

func TestStartupConfirmationNeverWaitsForAnInFlightPaste(t *testing.T) {
	for _, user := range []bool{true, false} {
		t.Run(fmt.Sprintf("user=%v", user), func(t *testing.T) {
			dir := shortTemp(t)
			s := NewServer()
			if err := s.Listen(filepath.Join(dir, "state", SocketName)); err != nil {
				t.Fatal(err)
			}
			go s.Serve()
			t.Cleanup(s.Close)
			gate := testisolate.NewGate(t)
			term, err := s.create(CreateSpec{WS: "ws", CWD: dir, Command: []string{"/bin/sh", "-c", `stty raw -echo; echo READY; ` + gate.Command() + ` || exit $?; cat`}})
			if err != nil {
				t.Fatal(err)
			}
			c := &Client{Socket: s.socket}
			stream, _, err := c.Attach(term.meta.ID)
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			readUntil(t, stream, "READY")
			written := make(chan error, 1)
			go func() {
				written <- c.InputOrigin(term.meta.ID, []byte(strings.Repeat("pending-paste", 64*1024)+"PASTE-END"), user)
			}()
			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
				if !term.writeMu.TryLock() {
					break
				}
				term.writeMu.Unlock()
				if time.Now().After(deadline) {
					t.Fatal("paste did not acquire the writer")
				}
			}
			// Production evaluateLocked holds trust.mu here. readLoop must stay
			// able to acquire it to drain the CLI's output while a paste writes.
			observer := &trustObserver{}
			confirmed := make(chan error, 1)
			go func() {
				observer.mu.Lock()
				defer observer.mu.Unlock()
				confirmed <- term.startupInput(1, []byte("\x1b[B"), dir, "run", 0, 80, 24)
			}()
			select {
			case err := <-confirmed:
				if !errors.Is(err, errInputAlreadyStart) {
					t.Fatalf("busy terminal confirmation: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("startup confirmation is waiting for a pending paste")
			}
			if !user && term.userInput.Load() {
				t.Fatal("automatic reply became user input")
			}
			gate.Release()
			readUntil(t, stream, "PASTE-END")
			select {
			case err := <-written:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("paste did not finish once the CLI drained it")
			}
		})
	}
}

func TestClosedPTYZeroByteWriteClassifiesAsTerminalExited(t *testing.T) {
	t.Parallel()

	// 1. terminal.writeInputAt with nil session returns errTerminalExited.
	nilTerm := &terminal{meta: Info{ID: "t-nil", Alive: true}}
	if err := nilTerm.writeInput([]byte("hello"), true, nil); !errors.Is(err, errTerminalExited) {
		t.Fatalf("nil session writeInput = %v, want errTerminalExited", err)
	}

	// 2. pipeSession.WriteInput with nil ptmx returns errTerminalExited.
	pipeNil := newPipeSession(nil, nil)
	if err := pipeNil.WriteInput(nilTerm, []byte("hello"), true, 0, nil); !errors.Is(err, errTerminalExited) {
		t.Fatalf("pipeSession(nil) WriteInput = %v, want errTerminalExited", err)
	}

	// 3. pipeSession.WriteInput with an already-closed file returns errTerminalExited
	// (0 bytes written before close).
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	_ = w.Close()
	pipeClosed := newPipeSession(w, nil)
	if err := pipeClosed.WriteInput(nilTerm, []byte("hello"), true, 0, nil); !errors.Is(err, errTerminalExited) {
		t.Fatalf("pipeSession(closed) WriteInput = %v, want errTerminalExited", err)
	}

	// 3b. pipeSession.WriteInput closed AFTER partial bytes were written must
	// NOT be mapped to errTerminalExited (partial-write safety).
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	pipePartial := newPipeSession(pw, nil)
	partialDone := make(chan error, 1)
	go func() {
		partialDone <- pipePartial.WriteInput(nilTerm, make([]byte, 512<<10), true, 0, nil)
	}()
	// Wait until the pipe buffer has received at least 1 byte, then close pw.
	buf := make([]byte, 1)
	if _, err := pr.Read(buf); err != nil {
		t.Fatal(err)
	}
	_ = pw.Close()
	select {
	case err := <-partialDone:
		if err == nil || errors.Is(err, errTerminalExited) {
			t.Fatalf("partial write closed pipe = %v, must not be nil or errTerminalExited", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("partial write did not unblock after pipe close")
	}

	// 4. hcSession.WriteInput when closed before chunk 1 returns errTerminalExited.
	hc := &hcSession{}
	hc.closed.Store(true)
	if err := hc.WriteInput(nilTerm, []byte("hello"), true, 0, nil); !errors.Is(err, errTerminalExited) {
		t.Fatalf("hcSession(closed) WriteInput = %v, want errTerminalExited", err)
	}

	// 5. Through the RPC layer, a terminal with a closed session returns
	// terminal_exited (recognized by TerminalExited(err)), not os.ErrClosed.
	dir := shortTemp(t)
	s := NewServer()
	socket := filepath.Join(dir, "state", SocketName)
	if err := s.Listen(socket); err != nil {
		t.Fatal(err)
	}
	go s.Serve()
	t.Cleanup(s.Close)
	term, err := s.create(CreateSpec{
		WS: "ws", CWD: dir, Command: []string{"/bin/sleep", "60"},
		Agent: json.RawMessage(`{"run":"run-closed","launch":"launch-closed","engine":"claude"}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Close the underlying session before waitLoop marks Alive=false,
	// reproducing the race where a write hits an already-closed PTY with 0 bytes sent.
	_ = term.closeSession()
	c := &Client{Socket: socket}
	err = c.InputAgent(term.meta.ID, "run-closed", "launch-closed", []byte("ping"), true)
	var rem *RemoteError
	if !errors.As(err, &rem) || rem.Msg != errTerminalExited.Error() {
		t.Fatalf("InputAgent on closed PTY = %v, want RemoteError(%q)", err, errTerminalExited.Error())
	}
}
