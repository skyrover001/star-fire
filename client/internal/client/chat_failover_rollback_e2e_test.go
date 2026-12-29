//go:build failover_e2e

package client

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	gwconfig "star-fire/config"
	"star-fire/internal/models"
)

const (
	rollbackChild   = "STARFIRE_TEST_ROLLBACK_CHILD"
	rollbackReady   = "rollback: off request settled"
	rollbackDB      = "rollback.sqlite"
	rollbackPath    = "chat/completions"
	rollbackAnswerA = `{"id":"off-A","model":"M","choices":[{"index":0,"message":{"role":"assistant","content":"served-by-A"},"finish_reason":"stop"}],"usage":` + testUsage + `}`
)

// The off process keeps serving until the parent has drained and closed the old gateway.
func serveRollbackOff(t *testing.T) {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil || gwconfig.Config.DBDriver != "sqlite" || gwconfig.Config.DBPath != filepath.Join(dir, rollbackDB) || gwconfig.Config.ChatFailoverMode != "off" {
		t.Fatal("off gateway requires the shared fixture database in its working directory")
	}
	f := &failoverFixture{t: t}
	f.openGateway()
	if got := f.postAs(rollbackPath, requestBody(rollbackPath, false), f.keyFor("owner"), 200); got != rollbackAnswerA {
		t.Fatalf("off response = %s", got)
	}
	f.waitHandlers(1)
	f.expectLedger("owner", false, chatBill{"direct:A", quoteA, 1})
	f.expectLedger("caller", true) // B is still streaming on the other gateway.
	f.released()
	fmt.Println(rollbackReady)
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		t.Fatal(err)
	}
	f.expectLedger("caller", true, chatBill{"B", quoteB, 1})
	f.expectLedger("owner", false, chatBill{"direct:A", quoteA, 1})
}

func switchToRollbackOff(t *testing.T, dbPath string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The child's final ledger check runs in Cleanup, after testing cancels t.Context().
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 30*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestFailoverE2ERollbackDrain$")
	cmd.Dir = filepath.Dir(dbPath)
	cmd.Env = append(cmd.Environ(), rollbackChild+"=1", "CHAT_FAILOVER_MODE=off", "DB_DRIVER=sqlite", "DATABASE_PATH="+dbPath,
		"DB_MAX_OPEN_CONNS=1", "DB_MAX_IDLE_CONNS=1", "RATE_LIMIT_ENABLED=false", "LB_SCORE_OFFLINE=false", "AFFINITY_ENABLED=false", "ROUTING_DEFAULT=cost", "GIN_MODE=release")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(stdout)
	var output strings.Builder
	t.Cleanup(func() {
		_ = stdin.Close()
		_, readErr := io.Copy(&output, reader)
		if err := cmd.Wait(); err != nil || readErr != nil {
			t.Errorf("off gateway: exit=%v stdout read=%v\n%s%s", err, readErr, output.String(), stderr.String())
		}
	})
	for {
		line, err := reader.ReadString('\n')
		output.WriteString(line)
		if err != nil {
			t.Fatalf("off gateway did not confirm settlement: %v", err)
		}
		if strings.TrimSpace(line) == rollbackReady {
			return
		}
	}
}

func TestFailoverE2ERollbackDrain(t *testing.T) {
	if os.Getenv(rollbackChild) == "1" {
		serveRollbackOff(t)
		return
	}
	dbPath := filepath.Join(t.TempDir(), rollbackDB)
	f := newFailoverFixtureAt(t, dbPath)
	f.backend("direct", "A", quoteA, func(w http.ResponseWriter, r *http.Request, stream bool) {
		if stream {
			chatHTTPError(402, `{"error":{"code":"insufficient_balance"}}`, "")(w, r, stream)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, rollbackAnswerA)
	})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	defer release()
	f.backend("personal", "B", quoteB, func(w http.ResponseWriter, r *http.Request, _ bool) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"only-\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-gate:
		}
		fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"from-B\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":%s}\n\ndata: [DONE]\n\n", testUsage)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r, err := f.request(ctx, rollbackPath, requestBody(rollbackPath, true), f.key)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	reader := bufio.NewReader(r.Body)
	first, err := reader.ReadString('\n')
	if err != nil || r.StatusCode != 200 || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/event-stream") || !strings.Contains(first, `"content":"only-"`) {
		t.Fatalf("missing first text event: %s, %q, %v", r.Status, first, err)
	}
	f.sequence("A", "B")
	switchToRollbackOff(t, dbPath)
	f.sequence("A", "B", "A")
	sockets := f.responseSockets()
	if len(sockets) != 1 || f.peers[0].GetActiveConnections() != 1 {
		t.Fatalf("in-flight Personal attempt: sockets=%v slots=%d", sockets, f.peers[0].GetActiveConnections())
	}
	release()
	tail, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	assertAnswer(t, rollbackPath, true, first+string(tail))
	f.waitHandlers(1)
	f.sequence("A", "B", "A")
	f.expectLedger("caller", true, chatBill{"B", quoteB, 1})
	f.expectLedger("owner", false, chatBill{"direct:A", quoteA, 1})
	var receipt models.ChatSettlement
	if err := f.s.DB.Where("user_id = ?", "caller").Take(&receipt).Error; err != nil || receipt.WinningAttemptID != sockets[0] {
		t.Fatalf("stream receipt winner=%q, socket=%q, err=%v", receipt.WinningAttemptID, sockets[0], err)
	}
	f.released()
	if err := f.nodes[0].Close(); err != nil {
		t.Fatal(err)
	}
	f.closeGateway()
}
