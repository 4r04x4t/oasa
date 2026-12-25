package destination_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"onlineaudiostreamarchiver/internal/destination"
)

// smallBuffers keeps the kernel buffers of a connection small, so that little
// of a transfer can be on the way at once.
type smallBuffers struct{ net.Listener }

func (l smallBuffers) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetReadBuffer(256 << 10)
	}
	return conn, err
}

// idleS3 is a client of a server that answers with handler, ending a request
// after one wait of idle for the network. Stalled handlers wait for stop.
func idleS3(t *testing.T, idle time.Duration, rate int64, handler func(w http.ResponseWriter, r *http.Request, stop <-chan struct{})) *destination.S3 {
	t.Helper()
	stop := make(chan struct{})
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler(w, r, stop) }))
	server.Listener = smallBuffers{server.Listener}
	server.Start()
	transport := &http.Transport{ExpectContinueTimeout: 2 * time.Second,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(ctx, network, address)
			if tcp, ok := conn.(*net.TCPConn); ok {
				_ = tcp.SetWriteBuffer(256 << 10)
			}
			return conn, err
		}}
	t.Cleanup(func() {
		close(stop)
		transport.CloseIdleConnections()
		server.CloseClientConnections()
		server.Close()
	})
	s3, err := destination.NewS3(destination.S3Config{Endpoint: server.URL, Bucket: "bucket", AccessKey: "key", SecretKey: "secret",
		Region: "us-east-1", Prefix: "oasa", Addressing: "path", HTTPClient: &http.Client{Transport: transport}, RateBytesPerSecond: rate})
	if err != nil {
		t.Fatal(err)
	}
	destination.SetS3TestLimits(s3, 0, 0, time.Millisecond)
	destination.SetS3TestIdle(s3, idle)
	return s3
}

// A server that goes silent in the middle of a download must not block the
// queue for ever.
func TestS3StalledDownloadEnds(t *testing.T) {
	s3 := idleS3(t, 300*time.Millisecond, 0, func(w http.ResponseWriter, r *http.Request, stop <-chan struct{}) {
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("ten bytes."))
		w.(http.Flusher).Flush()
		<-stop
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	n, err := s3.Get(ctx, "a.mp3", io.Discard)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("download of %d bytes: %v (test deadline: %v)", n, err, ctx.Err())
	}
}

// The same for an upload that the server stops reading. The file is larger
// than the socket buffers, so the client cannot finish sending it.
func TestS3StalledUploadEnds(t *testing.T) {
	s3 := idleS3(t, 300*time.Millisecond, 0, func(w http.ResponseWriter, r *http.Request, stop <-chan struct{}) {
		<-stop
	})
	path, want := writeFile(t, make([]byte, 32<<20))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := s3.Put(ctx, "a.mp3", path, want, nil); err == nil || ctx.Err() != nil {
		t.Fatalf("upload: %v (test deadline: %v)", err, ctx.Err())
	}
}

// slowWriter is a slow disk.
type slowWriter struct {
	bytes.Buffer
	pause time.Duration
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.pause)
	return w.Buffer.Write(p)
}

// Transfers that take longer than the idle time altogether go on, and time
// spent on this side does not count.
func TestS3SlowTransfersGoOn(t *testing.T) {
	const idle = 400 * time.Millisecond
	t.Run("slow download", func(t *testing.T) {
		s3 := idleS3(t, idle, 0, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
			w.Header().Set("Content-Length", "100")
			for range 10 {
				time.Sleep(100 * time.Millisecond)
				w.Write([]byte("ten bytes."))
				w.(http.Flusher).Flush()
			}
		})
		var got bytes.Buffer
		if n, err := s3.Get(context.Background(), "a.mp3", &got); err != nil || n != 100 {
			t.Fatalf("%d bytes, %v", n, err)
		}
	})
	t.Run("slow disk", func(t *testing.T) {
		s3 := idleS3(t, idle, 0, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
			w.Header().Set("Content-Length", "10")
			w.Write([]byte("ten bytes."))
		})
		got := &slowWriter{pause: 2 * idle}
		if n, err := s3.Get(context.Background(), "a.mp3", got); err != nil || n != 10 {
			t.Fatalf("%d bytes, %v", n, err)
		}
	})
	// The server takes the file piece by piece; the upload limit makes this
	// side wait for longer than the idle time between two pieces.
	for name, tc := range map[string]struct {
		size  int
		rate  int64
		pause time.Duration
	}{"slow upload": {16 << 20, 0, 100 * time.Millisecond}, "rate-limited upload": {200 << 10, 64 << 10, 0}} {
		t.Run(name, func(t *testing.T) {
			s3 := idleS3(t, idle, tc.rate, func(w http.ResponseWriter, r *http.Request, _ <-chan struct{}) {
				for {
					if _, err := io.CopyN(io.Discard, r.Body, 1<<20); err != nil {
						break
					}
					time.Sleep(tc.pause)
				}
			})
			path, want := writeFile(t, make([]byte, tc.size))
			if _, err := s3.Put(context.Background(), "a.mp3", path, want, nil); err != nil {
				t.Fatal(err)
			}
		})
	}
}
