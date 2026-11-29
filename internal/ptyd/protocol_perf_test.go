package ptyd

import (
	"bytes"
	"errors"
	"io"
	"net"
	"path/filepath"
	"testing"
	"time"
)

func TestWriteFrameRoundTrip(t *testing.T) {
	var wire bytes.Buffer
	payloads := [][]byte{nil, []byte("\x00\xff\x1b[31mhello\r\n"), bytes.Repeat([]byte("x"), frameMax), bytes.Repeat([]byte("y"), MaxFrame)}
	for _, payload := range payloads {
		if err := WriteFrame(&wire, FrameData, payload); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range payloads {
		kind, got, err := ReadFrame(&wire)
		if err != nil || kind != FrameData || !bytes.Equal(got, want) {
			t.Fatalf("round trip of %d bytes: kind %c, bytes %d, err %v", len(want), kind, len(got), err)
		}
	}
	if wire.Len() != 0 {
		t.Fatalf("%d extra wire bytes", wire.Len())
	}
}

func TestWriteFramePipeCompletion(t *testing.T) {
	// A reader consumes exactly one frame. An extra Write(nil) after an empty
	// frame would wait for a second Read even though the whole frame arrived.
	for _, tc := range []struct {
		name    string
		payload []byte
	}{
		{"nil", nil},
		{"empty", []byte{}},
		{"empty with capacity", []byte("not part of the frame")[:0]},
		{"binary", []byte("\x00\xff\x1b[31mhello\r\n")},
		{"output", bytes.Repeat([]byte("x"), frameMax)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writer, reader := net.Pipe()
			deadline := time.Now().Add(time.Second)
			writer.SetDeadline(deadline)
			reader.SetDeadline(deadline)
			var writeErr error
			done := make(chan struct{})
			go func() {
				defer close(done)
				writeErr = WriteFrame(writer, FrameData, tc.payload)
			}()
			defer func() {
				writer.Close()
				reader.Close()
				select {
				case <-done:
				case <-time.After(2 * time.Second):
					t.Error("frame writer did not exit after closing its fixture pipe")
				}
			}()
			kind, got, err := ReadFrame(reader)
			if err != nil || kind != FrameData || !bytes.Equal(got, tc.payload) {
				t.Fatalf("frame decode: kind %c, bytes %d, err %v", kind, len(got), err)
			}
			select {
			case <-done:
				if writeErr != nil {
					t.Fatalf("complete frame returned an error: %v", writeErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("complete frame did not finish without another reader operation")
			}
		})
	}
}

func TestWriteFrameUnixRoundTrip(t *testing.T) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(shortTemp(t), "frame.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	reader, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	writer, err := listener.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	deadline := time.Now().Add(5 * time.Second)
	reader.SetDeadline(deadline)
	writer.SetDeadline(deadline)
	payload := bytes.Repeat([]byte("\x00\x1b[31m\xff\r\n"), frameMax/10)
	done := make(chan error, 1)
	go func() {
		for i := 0; i < 4; i++ {
			if err := WriteFrame(writer, FrameData, payload); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	defer func() {
		reader.Close()
		writer.Close()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	for i := 0; i < 4; i++ {
		kind, got, err := ReadFrame(reader)
		if err != nil || kind != FrameData || !bytes.Equal(got, payload) {
			t.Fatalf("frame %d: kind %c, bytes %d, err %v", i, kind, len(got), err)
		}
	}
}

type frameErrorWriter struct {
	remaining int
	err       error
}

func (w *frameErrorWriter) Write(p []byte) (int, error) {
	n := min(len(p), w.remaining)
	w.remaining -= n
	if n != len(p) {
		return n, w.err
	}
	return n, nil
}

func TestWriteFrameErrors(t *testing.T) {
	wantErr := errors.New("write failed")
	for _, tc := range []struct {
		name      string
		remaining int
		err, want error
	}{
		{"header", 0, wantErr, wantErr},
		{"payload", 5, wantErr, wantErr},
		{"short header", 2, nil, io.ErrShortWrite},
		{"short payload", 7, nil, io.ErrShortWrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &frameErrorWriter{remaining: tc.remaining, err: tc.err}
			if err := WriteFrame(w, FrameData, []byte("payload")); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	var wire bytes.Buffer
	if err := WriteFrame(&wire, FrameData, make([]byte, MaxFrame+1)); err == nil || wire.Len() != 0 {
		t.Fatalf("oversize frame: err %v, wrote %d bytes", err, wire.Len())
	}
}

// The replay reader already copied each frame out of the shared ring. Measure
// framing separately so another payload-sized allocation remains visible.
func BenchmarkWriteFrame(b *testing.B) {
	for _, size := range []struct {
		name string
		n    int
	}{{"ack", 32}, {"small", 1024}, {"output", frameMax}} {
		b.Run(size.name, func(b *testing.B) {
			payload := bytes.Repeat([]byte("x"), size.n)
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := WriteFrame(io.Discard, FrameData, payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkWriteFrameUnix(b *testing.B) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(b.TempDir(), "frame.sock"), Net: "unix"})
	if err != nil {
		b.Fatal(err)
	}
	defer listener.Close()
	reader, err := net.DialUnix("unix", nil, listener.Addr().(*net.UnixAddr))
	if err != nil {
		b.Fatal(err)
	}
	defer reader.Close()
	writer, err := listener.AcceptUnix()
	if err != nil {
		b.Fatal(err)
	}
	defer writer.Close()
	deadline := time.Now().Add(10 * time.Second)
	reader.SetDeadline(deadline)
	writer.SetDeadline(deadline)
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, reader)
		done <- err
	}()
	defer func() {
		writer.Close()
		if err := <-done; err != nil {
			b.Error(err)
		}
	}()
	payload := bytes.Repeat([]byte("x"), frameMax)
	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := WriteFrame(writer, FrameData, payload); err != nil {
			b.Fatal(err)
		}
	}
}
