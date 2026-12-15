package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	clienthandlers "star-fire/api/client_handlers"
	"star-fire/internal/models"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func startDrainTest(t *testing.T, handler http.Handler, grace time.Duration) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	done := make(chan error, 1)
	go func() { done <- serveUntilSignal(ctx, ln, handler, grace) }()
	return ln.Addr().String(), stop, done
}

func awaitDrainTest[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for shutdown test event")
	}
	panic("unreachable")
}

func TestShutdownPersonalCallback(t *testing.T) {
	server := &models.Server{}
	r := gin.New()
	r.GET("/response/:fingerprint", clienthandlers.NewClientHandler(server, nil).ResponseClient)
	started := make(chan struct{})
	r.GET("/chat", func(c *gin.Context) {
		ready := server.ExpectResponse("pending")
		defer server.DiscardResponse("pending")
		close(started)
		select {
		case <-ready:
			c.String(http.StatusOK, "completed")
		case <-c.Request.Context().Done():
		}
	})
	r.GET("/probe", func(c *gin.Context) { c.Status(http.StatusOK) })
	addr, stop, done := startDrainTest(t, r, 5*time.Second)
	client := &http.Client{Timeout: 3 * time.Second}
	result := make(chan string, 1)
	go func() {
		resp, err := client.Get("http://" + addr + "/chat")
		if err != nil {
			result <- err.Error()
			return
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			result <- err.Error()
			return
		}
		result <- string(body)
	}()
	awaitDrainTest(t, started)
	probe := func() int {
		resp, err := client.Get("http://" + addr + "/probe")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if status := probe(); status != http.StatusOK {
		t.Fatalf("concurrent request returned %d", status)
	}
	stop()
	for probe() != http.StatusServiceUnavailable {
		select {
		case err := <-done:
			t.Fatalf("early exit: %v", err)
		case <-time.After(time.Millisecond):
		}
	}
	dialer := websocket.Dialer{HandshakeTimeout: time.Second}
	conn, _, err := dialer.Dial("ws://"+addr+"/response/pending", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := awaitDrainTest(t, done); err != nil {
		t.Fatal(err)
	}
	if got := awaitDrainTest(t, result); got != "completed" {
		t.Fatalf("chat result: %q", got)
	}
}

func TestShutdownDoesNotWaitForControlSocket(t *testing.T) {
	upgrader := websocket.Upgrader{}
	addr, stop, done := startDrainTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, _, _ = conn.ReadMessage()
	}), time.Second)
	dialer := websocket.Dialer{HandshakeTimeout: time.Second}
	conn, _, err := dialer.Dial("ws://"+addr+"/register/node", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	stop()
	if err := awaitDrainTest(t, done); err != nil {
		t.Fatal(err)
	}
}

func TestShutdownDeadline(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	defer close(release)
	addr, stop, done := startDrainTest(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}), 100*time.Millisecond)
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: localhost\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	awaitDrainTest(t, started)
	start := time.Now()
	stop()
	if err := awaitDrainTest(t, done); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown error: %v", err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("exited before grace expired")
	}
}
