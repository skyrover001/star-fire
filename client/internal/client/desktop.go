package client

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"net/url"
	"strings"
	"time"

	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
	"star-fire/client/internal/inference/ollama"
)

const maxDesktopFrame = 1 << 20

type registrationInventory struct {
	Engine         string                `json:"engine"`
	OllamaHost     string                `json:"ollama_host"`
	OllamaCapacity *int                  `json:"ollama_capacity"`
	Models         []ModelPriceMessage   `json:"models"`
	ProxyBackends  []config.ProxyBackend `json:"proxy_backends"`
	MaxConnections *int                  `json:"max_connections"`
}

func (c *Client) applyRegistrationInventory(update registrationInventory) error {
	if update.Models == nil || update.ProxyBackends == nil || update.MaxConnections == nil || *update.MaxConnections < 0 || update.OllamaCapacity == nil || *update.OllamaCapacity < 0 {
		return fmt.Errorf("expected model and backend lists and non-negative connection limits")
	}
	switch update.Engine {
	case "openai":
		if update.OllamaHost != "" || *update.OllamaCapacity != 0 {
			return fmt.Errorf("proxy-only inventory cannot enable Ollama")
		}
	case "ollama", "all":
		u, err := url.Parse(update.OllamaHost)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
			return fmt.Errorf("invalid Ollama endpoint")
		}
	default:
		return fmt.Errorf("invalid inventory engine")
	}
	names := make([]string, 0, len(update.Models))
	prices := make(map[string]config.ModelPrice, len(update.Models))
	for _, row := range update.Models {
		if _, duplicate := prices[row.Model]; duplicate || strings.TrimSpace(row.Model) == "" {
			return fmt.Errorf("empty or duplicate model name")
		}
		switch row.Engine {
		case "ollama", "openai", "responses", "anthropic":
		default:
			return fmt.Errorf("unknown model owner for %q", row.Model)
		}
		names = append(names, row.Model)
		prices[row.Model] = config.ModelPrice{Engine: row.Engine, InputPrice: row.InputPrice, OutputPrice: row.OutputPrice, CachedInputPrice: row.CachedInputPrice}
	}
	backends, err := config.NormalizeProxyBackends(update.ProxyBackends)
	if err != nil {
		return err
	}
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	// runClient reuses cfg on a gateway reconnect, including changes received over desktop TCP.
	c.cfg.LocalInferenceType, c.cfg.OpenAIOnly = update.Engine, update.Engine == "openai"
	c.cfg.OllamaHost, c.cfg.OllamaCapacity, c.cfg.MaxConnections = update.OllamaHost, *update.OllamaCapacity, *update.MaxConnections
	c.modelsMu.Lock()
	c.cfg.RegisteredModels, c.cfg.ModelPrices = names, prices
	c.modelsMu.Unlock()
	c.cfg.ProxyBackends = backends
	if _, err := c.refreshModelsLocked(c.ctx, false); err != nil {
		return err
	}
	if c.runtime != nil {
		c.runtime.setInventoryLimits(*update.MaxConnections, *update.OllamaCapacity)
	}
	c.pushModelUpdate()
	return nil
}

// Called under lifecycleMu. Keep engines for unchanged sources, even when discovery temporarily fails.
func (c *Client) reconcileDesktopEngines(selectedOwners map[string]string) {
	cfg := c.cfg
	owners := make(map[string]bool)
	for _, owner := range selectedOwners {
		owners[owner] = true
	}
	var engines []inference.Engine
	if cfg.LocalInferenceType != "openai" && !cfg.OpenAIOnly && (owners["ollama"] || owners[""]) {
		if c.desktopOllama == nil || c.desktopHost != cfg.OllamaHost {
			c.desktopOllama, c.desktopHost = nil, cfg.OllamaHost
			engine, err := ollama.NewEngine(c.ctx, cfg.OllamaHost, cfg)
			if err != nil {
				log.Printf("init desktop Ollama: %v", err)
			} else {
				c.desktopOllama = engine
			}
		}
		if c.desktopOllama != nil {
			engines = append(engines, c.desktopOllama)
		}
	} else {
		c.desktopOllama, c.desktopHost = nil, ""
	}
	proxies := make(map[proxyBackendKey]inference.Engine)
	if cfg.LocalInferenceType != "ollama" {
		for _, backend := range cfg.ConfiguredProxyBackends() {
			key := makeProxyBackendKey(backend)
			if !backend.Usable() || proxies[key] != nil || (!owners[key.primary] && !owners[""]) {
				continue
			}
			engine := c.desktopProxies[key]
			if !reusableProxy(engine, backend) {
				var err error
				engine, err = c.newProxyEngine(cfg, backend)
				if err != nil {
					log.Printf("init desktop backend %q: %v", backend.Name, err)
					continue
				}
			}
			engines = append(engines, engine)
			proxies[key] = engine
		}
	}
	c.engines, c.desktopProxies = engines, proxies
}

func (c *Client) startDesktopConnection(port int) {
	if port == 0 {
		return
	}
	address := fmt.Sprintf("127.0.0.1:%d", port)
	dialer := net.Dialer{Timeout: 5 * time.Second}
	firstAttempt := make(chan struct{})
	c.desktopWG.Add(1)
	go func(started chan<- struct{}) {
		defer c.desktopWG.Done()
		delay := time.Second
		for {
			conn, err := dialer.DialContext(c.ctx, "tcp", address)
			c.desktopMu.Lock()
			c.desktopConn = conn
			c.desktopMu.Unlock()
			if started != nil {
				close(started)
				started = nil
			}
			if err == nil {
				log.Printf("Connected to desktop at %s", address)
				delay = time.Second
				// Only this loop installs connections. Cancellation must interrupt ReadFull.
				stop := context.AfterFunc(c.ctx, func() { _ = conn.Close() })
				err = c.receiveTCPMessages(conn)
				stop()
				c.desktopMu.Lock()
				c.desktopConn = nil
				c.desktopMu.Unlock()
				_ = conn.Close()
			}
			if c.ctx.Err() != nil {
				return
			}
			log.Printf("Desktop connection %s: %v; retrying in %v", address, err, delay)
			select {
			case <-c.ctx.Done():
				return
			case <-time.After(delay):
			}
			delay = min(2*delay, 10*time.Second)
		}
	}(firstAttempt)
	<-firstAttempt
}

func (c *Client) receiveTCPMessages(conn net.Conn) error {
	var header [4]byte
	for c.ctx.Err() == nil {
		if _, err := io.ReadFull(conn, header[:]); err != nil {
			return err
		}
		size := binary.BigEndian.Uint32(header[:])
		if size == 0 || size > maxDesktopFrame {
			return fmt.Errorf("invalid desktop frame length %d", size)
		}
		body := make([]byte, size)
		if _, err := io.ReadFull(conn, body); err != nil {
			return err
		}
		c.handleTCPMessage(body)
	}
	return c.ctx.Err()
}

func (c *Client) sendToTCPServer(message []byte) error {
	if len(message) == 0 || len(message) > maxDesktopFrame {
		return fmt.Errorf("invalid desktop frame length %d", len(message))
	}
	c.desktopWriteMu.Lock()
	defer c.desktopWriteMu.Unlock()
	c.desktopMu.Lock()
	conn := c.desktopConn
	c.desktopMu.Unlock()
	if conn == nil {
		return fmt.Errorf("desktop TCP is not connected")
	}
	frame := binary.BigEndian.AppendUint32(make([]byte, 0, 4+len(message)), uint32(len(message)))
	frame = append(frame, message...)
	err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err == nil {
		var n int
		n, err = conn.Write(frame)
		if err == nil && n != len(frame) {
			err = io.ErrShortWrite
		}
	}
	if err != nil {
		// A partial frame cannot be retried on this stream.
		_ = conn.Close()
		return fmt.Errorf("send desktop frame: %w", err)
	}
	return nil
}
