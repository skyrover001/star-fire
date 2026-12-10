package service

import (
	"encoding/json"
	"errors"
	"log"
	"strconv"
	"strings"
	"time"

	"star-fire/internal/models"
	"star-fire/pkg/public"
)

func HandleClientConnection(client *models.Client, server *models.Server) {
	conn := client.ControlSocket()
	if conn == nil {
		return
	}
	var onlineAt, lastTrend time.Time
	defer func() {
		client.CloseControl()
		client.StopControlWriter()
		if onlineAt.IsZero() {
			return
		}
		if err := server.SaveCurrentClient(client); err != nil {
			log.Printf("persist offline client %s: %v", client.ID, err)
		}
		server.UntrackClient(client)
		if server.ClientStatsDB != nil {
			if err := server.ClientStatsDB.RecordOffline(client.ID, time.Since(onlineAt)); err != nil {
				log.Printf("record client %s offline: %v", client.ID, err)
			}
		}
	}()

	_ = conn.SetReadDeadline(time.Now().Add(public.MAXLATENCE * time.Millisecond))
	for {
		var message struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		}
		if err := conn.ReadJSON(&message); err != nil {
			log.Printf("read client %s control message: %v", client.ID, err)
			return
		}
		switch message.Type {
		case public.REGISTER:
			var registration public.ClientRegistration
			if err := decodeNodeUpdate(message.Content, &registration); err != nil {
				log.Printf("invalid registration from client %s: %v", client.ID, err)
				continue
			}
			if onlineAt.IsZero() {
				server.TrackClient(client)
				onlineAt = time.Now()
				_ = conn.SetReadDeadline(time.Time{})
				go keepAliveClient(client)
				if server.ClientStatsDB != nil {
					if err := server.ClientStatsDB.RecordOnline(client.ID); err != nil {
						log.Printf("record client %s online: %v", client.ID, err)
					}
				}
			}
			if !server.PublishClient(client, registration.Models, registration.BandwidthMbps, registration.MaxConnections) {
				return
			}
			if err := server.SaveCurrentClient(client); err != nil {
				log.Printf("persist registered client %s: %v", client.ID, err)
			}
			saveModelTrends(server, client, "register model", "贡献了模型")
			lastTrend = time.Now()
		case public.KEEPALIVE:
			if onlineAt.IsZero() {
				continue
			}
			var pong public.PPMessage
			if err := decodeNodeUpdate(message.Content, &pong); err != nil || pong.Type != public.PONG {
				log.Printf("invalid inventory update from client %s: %v", client.ID, err)
				continue
			}
			if latency, matched := heartbeatLatency(client, &pong); matched {
				if latency >= int64(models.ClientLatencyLimitMillis()) {
					log.Printf("client %s timed out replying to ping (%d ms)", client.ID, latency)
					return
				}
				client.SetLatency(int(latency))
			}
			if !server.PublishClient(client, pong.AvailableModels, pong.BandwidthMbps, pong.MaxConnections) {
				return
			}
			if time.Since(lastTrend) >= time.Minute {
				saveModelTrends(server, client, "keep alive model", "保持模型在线")
				lastTrend = time.Now()
			}
		case public.CLOSE:
			return
		default:
			log.Printf("unexpected message type %q from client %s", message.Type, client.ID)
		}
	}
}

func decodeNodeUpdate(content json.RawMessage, dest interface{}) error {
	if len(content) == 0 || content[0] != '{' {
		return errors.New("node update must be a JSON object")
	}
	// A pointer distinguishes omission from zero, but JSON null also decodes to nil.
	var raw struct {
		MaxConnections json.RawMessage `json:"max_connections"`
	}
	if err := json.Unmarshal(content, &raw); err != nil {
		return err
	}
	if string(raw.MaxConnections) == "null" {
		return errors.New("max_connections must be a non-negative integer")
	}
	if err := json.Unmarshal(content, dest); err != nil {
		return err
	}
	var inventory []*public.Model
	var limit *int
	var bandwidth float64
	switch update := dest.(type) {
	case *public.ClientRegistration:
		inventory, limit, bandwidth = update.Models, update.MaxConnections, update.BandwidthMbps
	case *public.PPMessage:
		inventory, limit, bandwidth = update.AvailableModels, update.MaxConnections, update.BandwidthMbps
	}
	if limit != nil && *limit < 0 {
		return errors.New("max_connections must be a non-negative integer")
	}
	if bandwidth < 0 {
		return errors.New("bandwidth_mbps must be non-negative")
	}
	for _, m := range inventory {
		if m == nil || strings.TrimSpace(m.Name) == "" {
			return errors.New("each model must have a name")
		}
	}
	return nil
}

func keepAliveClient(client *models.Client) {
	ticker := time.NewTicker(public.KEEPALIVE_TIME * time.Second)
	defer ticker.Stop()
	ctx := client.ControlContext()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now().UnixMilli()
			if client.PingExpired(now, int64(models.ClientLatencyLimitMillis())) {
				log.Printf("client %s heartbeat timed out", client.ID)
				client.CloseControl()
				return
			}
			if !client.StartPing(now) {
				continue
			}
			if err := client.SendControl(public.WSMessage{Type: public.KEEPALIVE, Content: public.PPMessage{
				Type: public.PING, Timestamp: strconv.FormatInt(now, 10),
			}}); err != nil {
				log.Printf("send ping to client %s: %v", client.ID, err)
				client.CloseControl()
				return
			}
		}
	}
}

func heartbeatLatency(client *models.Client, pong *public.PPMessage) (int64, bool) {
	ts, err := strconv.ParseInt(pong.Timestamp, 10, 64)
	if err != nil || !client.AcknowledgePing(ts) {
		return 0, false
	}
	return max(0, time.Now().UnixMilli()-ts), true
}

func saveModelTrends(server *models.Server, client *models.Client, name, description string) {
	if server.TrendDB == nil || client.User == nil {
		return
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	var trends []*models.Trend
	for _, m := range client.ModelsSnapshot() {
		if server.Conf != nil && (m.IPPM > server.Conf.AllModelInputMaxPrice || m.OPPM > server.Conf.AllModelOutPutMaxPrice) {
			log.Printf("model %s prices from client %s exceed platform limit (in=%f, out=%f)", m.Name, client.ID, m.IPPM, m.OPPM)
		}
		trends = append(trends, &models.Trend{
			Name:        client.User.Username + "_" + name + ": " + m.Name,
			Description: "用户 " + client.User.Username + " " + description + ": " + m.Name,
			CreatedAt:   now, Active: true,
		})
	}
	if err := server.TrendDB.SaveTrends(trends); err != nil {
		log.Printf("save model trends for client %s: %v", client.ID, err)
	}
}
