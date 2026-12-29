//go:build failover_e2e

package client

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gorm.io/gorm"
	"star-fire/internal/models"
	"star-fire/pkg/public"
)

// Installed only on the usage store; the gateway and its other stores keep the real pool.
type lostAckPool struct {
	*sql.DB
	lost atomic.Bool
}

func (p *lostAckPool) BeginTx(ctx context.Context, opts *sql.TxOptions) (gorm.ConnPool, error) {
	tx, err := p.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &lostAckTx{tx, p}, nil
}

type lostAckTx struct {
	*sql.Tx
	pool *lostAckPool
}

func (tx *lostAckTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.pool.lost.CompareAndSwap(false, true) {
		return errors.New("fixture lost COMMIT acknowledgement")
	}
	return nil
}

type desktopNotice struct {
	Type, Model, Amount string
	Usage               struct {
		Total  int `json:"total_tokens"`
		Cached int `json:"cached_tokens"`
	}
}

func (f *failoverFixture) attachDesktop(n *Client) net.Conn {
	node, desktop := net.Pipe()
	f.t.Cleanup(func() { _ = desktop.Close(); _ = node.Close() })
	n.desktopMu.Lock()
	n.desktopConn = node
	n.desktopMu.Unlock()
	return desktop
}

func nextDesktopNotice(t *testing.T, desktop net.Conn) desktopNotice {
	t.Helper()
	if err := desktop.SetReadDeadline(time.Now().Add(3 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var size uint32
	if err := binary.Read(desktop, binary.BigEndian, &size); err != nil || size == 0 || size > maxDesktopFrame {
		t.Fatalf("desktop frame size=%d err=%v", size, err)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(desktop, data); err != nil {
		t.Fatal(err)
	}
	var notice desktopNotice
	if err := json.Unmarshal(data, &notice); err != nil {
		t.Fatal(err)
	}
	return notice
}

func assertNoExtraDesktopNotice(t *testing.T, peer *models.Client, desktop net.Conn) {
	t.Helper()
	// The node forwards this marker after all earlier notices on its control connection.
	if err := peer.SendControl(public.WSMessage{Type: public.LATENCY_EXCEEDED, Content: map[string]any{"model": "fixture-barrier"}}); err != nil {
		t.Fatal(err)
	}
	if notice := nextDesktopNotice(t, desktop); notice.Type != public.LATENCY_EXCEEDED || notice.Model != "fixture-barrier" {
		t.Fatalf("unexpected additional desktop notification: %+v", notice)
	}
}

func TestFailoverE2EBillingFault(t *testing.T) {
	const path = "chat/completions"
	for _, fault := range []string{"usage-insert", "lost-commit-ack"} {
		t.Run(fault, func(t *testing.T) {
			f := newFailoverFixture(t)
			var pool *lostAckPool
			if fault == "usage-insert" {
				if err := f.s.DB.Exec(`CREATE TRIGGER fixture_usage_fault BEFORE INSERT ON token_usages BEGIN SELECT RAISE(ABORT, 'fixture_usage_insert_failure'); END`).Error; err != nil {
					t.Fatal(err)
				}
			} else {
				db := f.s.DB.WithContext(t.Context())
				sqlDB, err := db.DB()
				if err != nil {
					t.Fatal(err)
				}
				store := models.NewTokenUsageDB(db)
				if store == nil {
					t.Fatal("could not initialize usage store")
				}
				pool = &lostAckPool{DB: sqlDB}
				db.Statement.ConnPool = pool
				f.s.TokenUsageDB = store
			}
			f.backend("direct", "A", quoteA, chatHTTPError(402, `{"error":{"code":"insufficient_balance"}}`, ""))
			winner := f.backend("personal", "B", quoteB, chatSuccess)
			f.backend("direct", "C", models.ChatPrice{IPPM: 3, OPPM: 8, CIPPM: 1}, chatSuccess)
			desktop := f.attachDesktop(f.nodes[0])
			var reconcile atomic.Pointer[string]
			observeChatLog(t, func(line string) {
				if strings.Contains(line, " settlement=reconcile ") {
					reconcile.Store(&line)
				}
			})
			assertAnswer(t, path, true, f.post(path, requestBody(path, true), 200))
			f.waitHandlers(1)
			sockets := f.responseSockets()
			if len(sockets) != 1 {
				t.Fatalf("winner response sockets: %v", sockets)
			}
			if fault == "usage-insert" {
				f.ledger("", 0)
				if line := reconcile.Load(); line == nil || !strings.Contains(*line, "winner="+sockets[0]+" ") || !strings.Contains(*line, "fixture_usage_insert_failure") {
					t.Fatal("missing settlement reconciliation event for failed usage insert")
				}
			} else {
				if !pool.lost.Load() || reconcile.Load() != nil {
					t.Fatal("gateway did not verify the committed transaction after losing its acknowledgement")
				}
				notice := nextDesktopNotice(t, desktop)
				if notice.Type != public.INCOME || notice.Model != "M" || notice.Amount != "0.00260000" || notice.Usage.Total != 1200 || notice.Usage.Cached != 400 {
					t.Fatalf("wrong income notification: %+v", notice)
				}
				var receipt models.ChatSettlement
				var usage models.TokenUsage
				if err := f.s.DB.Where("winning_attempt_id = ?", sockets[0]).Take(&receipt).Error; err != nil {
					t.Fatal(err)
				}
				if err := f.s.DB.Where("request_id = ?", receipt.LogicalRequestID).Take(&usage).Error; err != nil {
					t.Fatal(err)
				}
				usage.QuoteRevision = receipt.QuoteRevision
				if inserted, err := f.s.TokenUsageDB.SettleChatOnce(t.Context(), &usage); err != nil || inserted {
					t.Fatalf("retry with original logical ID: inserted=%t err=%v", inserted, err)
				}
				f.ledger(winner, 1)
			}
			assertNoExtraDesktopNotice(t, f.peers[0], desktop)
			f.sequence("A", "B")
			f.released()
		})
	}
}
