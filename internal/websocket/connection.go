package websocket

import (
	"log"
	"net/http"

	"github.com/gorilla/websocket"
)

var WebSocketUpgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool {
		return true
	},
	ReadBufferSize:  1024 * 1024,
	WriteBufferSize: 1024 * 1024,
}

func Upgrade(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	conn, err := WebSocketUpgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("Error while upgrading to websocket:", err)
		return nil, err
	}
	return conn, nil
}

// UpgradeResponse reuses the HTTP buffers for per-request sockets. Unlike a
// read limit, these buffer sizes do not cap the size of a response message.
func UpgradeResponse(w http.ResponseWriter, r *http.Request) (*websocket.Conn, error) {
	u := WebSocketUpgrader
	u.ReadBufferSize, u.WriteBufferSize = 0, 0
	return u.Upgrade(w, r, nil)
}

// Close websocket connection
func CloseConnection(conn *websocket.Conn) {
	if conn != nil {
		err := conn.Close()
		if err != nil {
			log.Println("Error while closing websocket connection:", err)
		}
	}
}
