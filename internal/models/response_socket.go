package models

import "github.com/gorilla/websocket"

type responseSocket struct {
	ready chan *websocket.Conn
	conn  *websocket.Conn
}

func (s *Server) ExpectResponse(fingerprint string) <-chan *websocket.Conn {
	s.responsesMu.Lock()
	defer s.responsesMu.Unlock()
	if s.responses == nil {
		s.responses = make(map[string]*responseSocket)
	}
	if s.responses[fingerprint] != nil {
		return nil
	}
	r := &responseSocket{ready: make(chan *websocket.Conn, 1)}
	s.responses[fingerprint] = r
	return r.ready
}

// AttachResponse transfers ownership of the first socket to the waiting attempt.
func (s *Server) AttachResponse(fingerprint string, conn *websocket.Conn) bool {
	s.responsesMu.Lock()
	defer s.responsesMu.Unlock()
	r := s.responses[fingerprint]
	if r == nil || r.conn != nil {
		return false
	}
	r.conn = conn
	r.ready <- conn
	return true
}

func (s *Server) DiscardResponse(fingerprint string) {
	s.responsesMu.Lock()
	r := s.responses[fingerprint]
	delete(s.responses, fingerprint)
	s.responsesMu.Unlock()
	if r != nil && r.conn != nil {
		_ = r.conn.Close()
	}
}
