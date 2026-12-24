package models

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	configs "star-fire/config"
	"star-fire/pkg/public"

	"github.com/glebarez/sqlite"
	"github.com/gorilla/websocket"
	"gorm.io/gorm"
)

func TestUpdateModelPricePushesUpdateToConnectedClient(t *testing.T) {
	upgrader := websocket.Upgrader{}
	serverConnCh := make(chan *websocket.Conn, 1)
	httpServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		conn, err := upgrader.Upgrade(writer, request, nil)
		if err != nil {
			t.Errorf("upgrade websocket: %v", err)
			return
		}
		serverConnCh <- conn
	}))
	defer httpServer.Close()

	reader, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(httpServer.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial websocket: %v", err)
	}
	defer reader.Close()
	serverConn := <-serverConnCh
	defer serverConn.Close()

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	clientDB := NewClientDB(db)
	connectedClient := &Client{
		ID: "client-1", UserID: "user-1", Status: "online", ControlConn: serverConn,
		Models: []*public.Model{{Name: "model-a", Engine: "ollama", IPPM: 1}},
	}
	server := &Server{ClientDB: clientDB}
	server.clients.Store(map[string]map[string]*Client{
		"model-a": {"client-1": connectedClient},
	})

	updated, err := server.UpdateModelPrice("user-1", "model-a", 4.2, 8.4, 1.2)
	if err != nil {
		t.Fatalf("update model price: %v", err)
	}
	if updated != 1 {
		t.Fatalf("updated clients: got %d, want 1", updated)
	}

	if err := reader.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	var message public.WSMessage
	if err := reader.ReadJSON(&message); err != nil {
		t.Fatalf("read price update: %v", err)
	}
	if message.Type != public.MODEL_PRICE_UPDATE {
		t.Fatalf("message type: got %q, want %q", message.Type, public.MODEL_PRICE_UPDATE)
	}
	content := message.Content.(map[string]interface{})
	if content["model"] != "model-a" || content["ippm"] != 4.2 || content["oppm"] != 8.4 || content["cippm"] != 1.2 {
		t.Fatalf("unexpected price update content: %#v", content)
	}
	if got := connectedClient.ModelSnapshot("model-a"); got.IPPM != 4.2 || got.OPPM != 8.4 || got.CIPPM != 1.2 || len(got.Routes) != 0 {
		t.Fatalf("legacy node needs no inventory acknowledgement: %+v", got)
	}
}

func TestUpdateModelPriceWaitsForRotatedInventory(t *testing.T) {
	previous := configs.Config.ControlWriterEnabled
	configs.Config.ControlWriterEnabled = true
	t.Cleanup(func() { configs.Config.ControlWriterEnabled = previous })
	// Stop at the writer queue to control when the node publishes its inventory.
	peer := &Client{ID: "node", UserID: "owner", writeCh: make(chan public.WSMessage, 2)}
	defer peer.CloseControl()
	server := &Server{}
	server.TrackClient(peer)
	old := &public.Model{Name: "M", IPPM: 1, Routes: []public.ChatRoute{
		{ID: "a", Generation: "a1", Format: "openai"}, {ID: "b", Generation: "b1", Format: "openai"},
	}}
	publish := func(models ...*public.Model) {
		t.Helper()
		if !server.PublishClient(peer, models, 0, nil) {
			t.Fatal("inventory rejected")
		}
	}
	publish(old)
	type result struct {
		count int
		err   error
	}
	start := func(price float64) <-chan result {
		done := make(chan result, 1)
		go func() {
			count, err := server.UpdateModelPrice("owner", "M", price, 3, .5)
			done <- result{count, err}
		}()
		select {
		case msg := <-peer.writeCh:
			if msg.Type != public.MODEL_PRICE_UPDATE {
				t.Fatalf("unexpected update: %+v", msg)
			}
		case <-time.After(time.Second):
			t.Fatal("missing price update")
		}
		return done
	}
	done := start(2)
	if m := peer.ModelSnapshot("M"); m.IPPM != 1 || m.Routes[0].Generation != "a1" {
		t.Fatalf("optimistic price published on old pins: %+v", m)
	}
	publish(old) // a heartbeat already in flight
	next := &public.Model{Name: "M", IPPM: 2, OPPM: 3, CIPPM: .5, Routes: []public.ChatRoute{
		{ID: "a", Generation: "a2", Format: "openai"}, {ID: "b", Generation: "b2", Format: "openai"},
	}}
	partial := *next
	partial.Routes = []public.ChatRoute{next.Routes[0], old.Routes[1]}
	other := &public.Model{Name: "other", IPPM: 4}
	inventory := []*public.Model{other, &partial}
	publish(inventory...)
	if m := peer.ModelSnapshot("M"); m != old {
		t.Fatalf("partially rotated quote became routable: %+v", m)
	}
	if inventory[1] != &partial || peer.ModelSnapshot("other") != other {
		t.Fatal("rejecting a partial rotation mutated the report or blocked another model")
	}
	select {
	case got := <-done:
		t.Fatalf("price acknowledged before rotation: %+v", got)
	case msg := <-peer.writeCh:
		if msg.Type != public.KEEPALIVE || msg.Content.(public.PPMessage).Type != public.PING {
			t.Fatalf("old pin-capable node did not receive inventory request: %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("waited for periodic heartbeat")
	}
	publish(next)
	if got := <-done; got.count != 1 || got.err != nil || peer.ModelSnapshot("M") != next || old.IPPM != 1 {
		t.Fatalf("publication failed: %+v", got)
	}
	done = start(4)
	peer.CloseControl()
	if got := <-done; got.count != 0 || got.err == nil || peer.ModelSnapshot("M") != next {
		t.Fatalf("disconnected node confirmed a new quote: %+v", got)
	}
}

func TestPublishClientReplacesReconnectedClientInstance(t *testing.T) {
	server := &Server{}
	server.clients.Store(map[string]map[string]*Client{})
	oldClient := &Client{ID: "same-client", Models: []*public.Model{{Name: "model-a", OPPM: 8.3}}}
	newClient := &Client{ID: "same-client", Models: []*public.Model{{Name: "model-a", OPPM: 4}}}
	for _, client := range []*Client{oldClient, newClient} {
		server.TrackClient(client)
		if !server.PublishClient(client, client.Models, 0, nil) {
			t.Fatal("could not publish current client")
		}
	}

	if got := server.GetClientByModel("model-a", "same-client"); got != newClient {
		t.Fatalf("registered client instance = %p, want replacement %p", got, newClient)
	}
	server.UntrackClient(oldClient)
	if got := server.GetClientByModel("model-a", "same-client"); got != newClient {
		t.Fatalf("old connection cleanup removed replacement: got %p, want %p", got, newClient)
	}
}

func TestSaveClientPreservesCreationTimeOnReconnect(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{NowFunc: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	store := NewClientDB(db)
	created := now
	if err := store.SaveClient(&Client{ID: "node", Status: "offline"}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Hour)
	if err := store.SaveClient(&Client{ID: "node", Status: "online", Models: []*public.Model{{Name: "chat"}}}); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetClient("node")
	if err != nil {
		t.Fatal(err)
	}
	if !got.CreatedAt.Equal(created) || !got.UpdatedAt.Equal(now) || got.Status != "online" || got.ModelSnapshot("chat") == nil {
		t.Fatalf("reconnected row: created=%v updated=%v status=%s models=%v", got.CreatedAt, got.UpdatedAt, got.Status, got.Models)
	}
}

func TestEmbeddingInventoryRespectsReportedType(t *testing.T) {
	for _, tc := range []struct {
		name, kind string
		want       bool
	}{
		{"neutral", "embedding", true}, {"embed-chat", "LLM", false},
		{"gpt-4o-search-preview", "", false}, {"deep-research", "", false},
		{"text-search-ada-query-001", "", true}, {"code-search-babbage-text-001", "", true},
		{"bge-chat", "chat", false}, {"legacy-embed", "", true}, {"neutral", "", false},
	} {
		if got := isEmbeddingInventoryModel(&public.Model{Name: tc.name, Type: tc.kind}); got != tc.want {
			t.Errorf("model=%q type=%q embedding=%t, want %t", tc.name, tc.kind, got, tc.want)
		}
	}
}
