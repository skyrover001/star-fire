// internal/client/client.go
package client

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"reflect"
	"slices"
	"star-fire/client/internal/config"
	"star-fire/client/internal/inference"
	"star-fire/client/internal/inference/anthropic"
	"star-fire/client/internal/inference/ollama"
	"star-fire/client/internal/inference/openai"
	"star-fire/client/internal/inference/responses"
	"star-fire/pkg/public"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/websocket"
)

type Client struct {
	ID              string `json:"id"`
	engines         []inference.Engine
	desktopOllama   inference.Engine
	desktopHost     string
	desktopProxies  map[proxyBackendKey]inference.Engine
	lifecycleMu     sync.Mutex
	controlConn     *websocket.Conn
	starFireHost    string
	joinToken       string
	Models          []*public.Model                                  `json:"models"`
	modelsMu        sync.RWMutex                                     // Models, modelEngines and cfg.ModelPrices
	modelEngines    map[string][]inference.Engine                    // published together with Models
	modelRoutes     map[string]map[inference.Engine]public.ChatRoute // only unambiguous, pinnable chat engines
	ctx             context.Context
	cancel          context.CancelFunc
	cfg             *config.Config
	runtime         *Runtime
	requestCancels  sync.Map
	Debug           bool // 是否输出高频 [TRACE] 链路日志
	ModelPriceScope map[string]struct {
		inputPriceMax       float64
		outputPriceMax      float64
		cachedInputPriceMax float64
	}
	desktopConn    net.Conn
	desktopMu      sync.Mutex
	desktopWriteMu sync.Mutex
	desktopWG      sync.WaitGroup
	wsMu           sync.Mutex // 保护 WebSocket 并发写入
	routingMu      sync.Mutex
	routingRR      map[modelRoute]int
}

func NewClient(cfg *config.Config, pool *Runtime) (*Client, error) {
	backends, err := config.NormalizeProxyBackends(cfg.ProxyBackends)
	if err != nil {
		return nil, err
	}
	cfg.ProxyBackends = backends
	ctx, cancel := context.WithCancel(context.Background())
	client := &Client{
		starFireHost: cfg.StarFireHost,
		joinToken:    cfg.JoinToken,
		ctx:          ctx,
		cancel:       cancel,
		engines:      []inference.Engine{},
		Models:       []*public.Model{},
		routingRR:    make(map[modelRoute]int),
		cfg:          cfg,
		runtime:      pool,
		Debug:        cfg.Debug,
		ModelPriceScope: make(map[string]struct {
			inputPriceMax       float64
			outputPriceMax      float64
			cachedInputPriceMax float64
		}),
	}
	if err := client.generateID(); err != nil {
		cancel()
		return nil, fmt.Errorf("generate id error: %w", err)
	}
	if !cfg.DesktopInventory {
		if err := client.initializeEngines(cfg); err != nil {
			cancel()
			return nil, fmt.Errorf("init engine error: %w", err)
		}
	}
	if err := client.refreshModels(); err != nil {
		log.Printf("alert: refresh models error: %v", err)
	}

	client.startDesktopConnection(cfg.APPPort)

	return client, nil
}

func (c *Client) generateID() error {
	interfaces, err := net.Interfaces()
	if err != nil {
		c.ID = uuid.NewString()
		return nil
	}
	for _, iface := range interfaces {
		mac := iface.HardwareAddr.String()
		if mac != "" {
			hash := sha256.Sum256([]byte(mac))
			c.ID = fmt.Sprintf("%x", hash)
			return nil
		}
	}
	c.ID = uuid.NewString()
	return nil
}

func (c *Client) initializeEngines(cfg *config.Config) error {
	switch cfg.LocalInferenceType {
	case "ollama":
		ollamaEngine, err := ollama.NewEngine(c.ctx, cfg.OllamaHost, cfg)
		if err != nil {
			return fmt.Errorf("init Ollama engine error: %w", err)
		}
		c.engines = append(c.engines, ollamaEngine)

	case "openai":
		proxyEngines, err := c.buildProxyEngines(cfg, cfg.ConfiguredProxyBackends())
		if err != nil {
			return err
		}
		if len(proxyEngines) == 0 {
			return fmt.Errorf("no proxy backend available")
		}
		c.engines = append(c.engines, proxyEngines...)

		// 如果不是 OpenAIOnly 模式，也尝试初始化本地 Ollama 引擎
		if !cfg.OpenAIOnly {
			log.Println("OpenAI mode with local engines enabled, attempting to init Ollama...")
			ollamaEngine, err := ollama.NewEngine(c.ctx, cfg.OllamaHost, cfg)
			if err != nil {
				log.Printf("⚠️ Init Ollama engine error (optional): %v", err)
			} else {
				c.engines = append(c.engines, ollamaEngine)
				log.Println("✓ Ollama engine added alongside OpenAI")
			}
		} else {
			log.Println("OpenAI-only mode enabled, skipping local engines")
		}

	case "all":
		// 先初始化 OpenAI（如果配置了）
		proxyEngines, err := c.buildProxyEngines(cfg, cfg.ConfiguredProxyBackends())
		if err != nil {
			log.Printf("init proxy engines error: %v", err)
		}
		c.engines = append(c.engines, proxyEngines...)

		// 如果不是 OpenAIOnly 模式，才初始化本地引擎
		if !cfg.OpenAIOnly {
			ollamaEngine, err := ollama.NewEngine(c.ctx, cfg.OllamaHost, cfg)
			if err != nil {
				log.Printf("init ollama engine error: %v", err)
			} else {
				c.engines = append(c.engines, ollamaEngine)
			}
		} else {
			log.Println("OpenAI-only mode enabled in 'all' engine mode, skipping Ollama")
		}

	default:
		return fmt.Errorf("no avaliable engine : %s", cfg.LocalInferenceType)
	}

	if len(c.engines) == 0 {
		return fmt.Errorf("no engine found")
	}

	return nil
}

func (c *Client) buildProxyEngines(cfg *config.Config, backends []config.ProxyBackend) ([]inference.Engine, error) {
	engines := make([]inference.Engine, 0, len(backends))
	var lastErr error
	for _, backend := range backends {
		if !backend.Usable() {
			continue
		}
		engine, err := c.newProxyEngine(cfg, backend)
		if err != nil {
			lastErr = err
			log.Printf("init proxy backend %q error: %v", backend.Name, err)
			continue
		}
		engines = append(engines, engine)
	}
	if len(engines) == 0 && lastErr != nil {
		return nil, fmt.Errorf("no proxy backend available: %w", lastErr)
	}
	return engines, nil
}

type proxyBackendKey struct {
	name, routeID, baseURL, apiKey, primary string
	formats                                 public.ChatFormats
}

func makeProxyBackendKey(backend config.ProxyBackend) proxyBackendKey {
	formats := public.NewChatFormats(backend.Formats).WithDefault(backend.Format)
	baseURL := strings.TrimRight(backend.BaseURL, "/")
	if !strings.HasSuffix(baseURL, "/v1") {
		baseURL += "/v1"
	}
	return proxyBackendKey{
		name: backend.Name, routeID: backend.PublicRouteID(), baseURL: baseURL,
		apiKey: backend.APIKey, primary: formats[0], formats: formats,
	}
}

func (proxy *namedProxy) backendKey() proxyBackendKey {
	return proxyBackendKey{name: proxy.name, routeID: proxy.id, baseURL: proxy.baseURL, apiKey: proxy.apiKey, primary: proxy.Format(), formats: proxy.formats}
}

// A source key identifies the discovery endpoint. Different model rules require a new
// immutable snapshot, even if the endpoint and its default protocols are unchanged.
func reusableProxy(engine inference.Engine, backend config.ProxyBackend) bool {
	proxy, ok := engine.(*namedProxy)
	return ok && reflect.DeepEqual(proxy.modelFormats, backend.ModelFormats)
}

func (c *Client) newProxyEngine(cfg *config.Config, backend config.ProxyBackend) (inference.Engine, error) {
	backend, err := backend.Normalized()
	if err != nil {
		return nil, err
	}
	key := makeProxyBackendKey(backend)
	baseURL := key.baseURL
	proxy := &namedProxy{name: key.name, id: key.routeID, baseURL: baseURL, apiKey: key.apiKey, formats: key.formats, modelFormats: backend.ModelFormats}
	// The primary alone discovers models. Provision each extra transport just once.
	formats := key.formats.List()
	for _, names := range backend.ModelFormats {
		for _, name := range names {
			if !slices.Contains(formats, name) {
				formats = append(formats, name)
			}
		}
	}
	for i, name := range formats {
		var engine inference.Engine
		switch name {
		case public.FormatAnthropic:
			engine, err = anthropic.NewEngine(c.ctx, backend.APIKey, baseURL, cfg)
		case public.FormatResponses:
			engine, err = responses.NewEngine(c.ctx, backend.APIKey, baseURL, cfg)
		case public.FormatOpenAI:
			// Only the primary participates in refreshModelsLocked discovery.
			engine, err = openai.NewProxyEngine(backend.APIKey, baseURL, cfg)
		}
		if err != nil {
			return nil, err
		}
		if i == 0 {
			proxy.Engine = engine
		} else {
			if proxy.alternates == nil {
				proxy.alternates = make(map[string]inference.Engine)
			}
			proxy.alternates[name] = engine
		}
	}
	return proxy, nil
}

type namedProxy struct {
	inference.Engine
	name         string
	id           string
	baseURL      string
	apiKey       string
	formats      public.ChatFormats
	modelFormats map[string][]string
	alternates   map[string]inference.Engine
}

func (proxy *namedProxy) formatsFor(model string) public.ChatFormats {
	if names, ok := proxy.modelFormats[model]; ok {
		return public.NewChatFormats(names)
	}
	return proxy.formats
}

func engineForFormat(engine inference.Engine, route modelRoute) inference.Engine {
	name := route.format
	if proxy, ok := engine.(*namedProxy); ok && !route.embedding {
		formats := proxy.formatsFor(route.model)
		if name == "" {
			name = formats[0]
		}
		if !formats.Supports(name) {
			return nil
		}
		if name != proxy.Format() {
			return proxy.alternates[name]
		}
	}
	if name == "" || engine.Format() == name {
		return engine
	}
	return nil
}

func (c *Client) refreshModels() error {
	_, err := c.discoverModels(c.ctx)
	return err
}

func (c *Client) discoverModels(ctx context.Context) (bool, error) {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	return c.refreshModelsLocked(ctx, true)
}

func (c *Client) refreshModelsLocked(ctx context.Context, preserveOnFailure bool) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	newModels := make([]*public.Model, 0)
	modelEngines := make(map[string][]inference.Engine)
	selectedOwners := make(map[string]string, len(c.cfg.RegisteredModels))
	discoverySucceeded := false
	c.modelsMu.RLock()
	for _, name := range c.cfg.RegisteredModels {
		selectedOwners[name] = c.cfg.ModelPrices[name].Engine
	}
	c.modelsMu.RUnlock()

	if c.cfg.DesktopInventory {
		c.reconcileDesktopEngines(selectedOwners)
	}
	// Give every source the same discovery window, including when another source is offline.
	probeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	results := make([]struct {
		models []*public.Model
		err    error
	}, len(c.engines))
	var probes sync.WaitGroup
	for i, engine := range c.engines {
		probes.Add(1)
		go func() {
			defer probes.Done()
			results[i].models, results[i].err = engine.ListModels(probeCtx, c.cfg)
		}()
	}
	probes.Wait()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	for i, engine := range c.engines {
		if results[i].err != nil {
			log.Printf("get models from %s error: %v", engine.Name(), results[i].err)
			continue
		}
		discoverySucceeded = true

		for _, model := range results[i].models {
			if owner, selected := selectedOwners[model.Name]; !selected || (owner != "" && owner != model.Engine) {
				continue
			}
			modelEngines[model.Name] = append(modelEngines[model.Name], engine)
			if len(modelEngines[model.Name]) > 1 {
				continue
			}
			// Inventory and route metadata are node-owned snapshots.
			copy := *model
			model = &copy
			model.Routes = nil
			if engine.SupportsEmbedding(model.Name) {
				model.Type = "embedding"
			} else if proxy, ok := engine.(*namedProxy); ok {
				formats := proxy.formatsFor(model.Name)
				model.UpstreamFormat, model.UpstreamFormats = formats[0], formats
			}

			newModels = append(newModels, model)
		}
	}
	if preserveOnFailure && !c.cfg.DesktopInventory && len(c.engines) > 0 && !discoverySucceeded && len(selectedOwners) > 0 {
		log.Println("⚠️ Model discovery failed for all engines; preserving current model list")
		return false, nil
	}

	c.modelsMu.Lock()
	newModels = mergeModelPrices(c.Models, newModels, c.cfg)
	c.publishRoutesLocked(newModels, modelEngines)
	changed := !reflect.DeepEqual(c.Models, newModels)
	c.Models = newModels
	c.modelEngines = modelEngines
	modelCount := len(c.Models)
	c.modelsMu.Unlock()

	log.Printf("Advertising %d selected models", modelCount)

	return changed, nil
}

func (c *Client) publishRoutesLocked(models []*public.Model, engines map[string][]inference.Engine) {
	aliases := make(map[string]int)
	for _, backend := range c.cfg.ConfiguredProxyBackends() {
		if backend.Usable() {
			aliases[backend.PublicRouteID()]++
		}
	}
	previous := make(map[string]*public.Model, len(c.Models))
	for _, model := range c.Models {
		previous[model.Name] = model
	}
	next := make(map[string]map[inference.Engine]public.ChatRoute)
	for _, model := range models {
		if model.Type == "embedding" {
			continue
		}
		for _, engine := range engines[model.Name] {
			proxy, ok := engine.(*namedProxy)
			if !ok || proxy.id == "" || aliases[proxy.id] != 1 || engine.SupportsEmbedding(model.Name) {
				continue
			}
			if next[model.Name] == nil {
				next[model.Name] = make(map[inference.Engine]public.ChatRoute)
			} else if _, duplicate := next[model.Name][engine]; duplicate {
				continue
			}
			formats := proxy.formatsFor(model.Name)
			prior := c.modelRoutes[model.Name]
			route, exists := prior[engine]
			if !exists {
				// A different model's override can replace this wrapper. Retain the pin
				// only for the same unique alias, source and credentials.
				for previousEngine, published := range prior {
					if oldProxy, ok := previousEngine.(*namedProxy); ok && published.ID == proxy.id && oldProxy.backendKey() == proxy.backendKey() {
						route = published
						break
					}
				}
			}
			old := previous[model.Name]
			if route.ID != proxy.id || route.Format != formats[0] || route.Formats != formats ||
				old == nil || old.IPPM != model.IPPM || old.OPPM != model.OPPM || old.CIPPM != model.CIPPM {
				route = public.ChatRoute{ID: proxy.id, Generation: uuid.NewString(), Format: formats[0], Formats: formats}
			}
			model.Routes = append(model.Routes, route)
			next[model.Name][engine] = route
		}
	}
	c.modelRoutes = next
}

// Direct price updates bypass discovery. Rotate all pins sharing the changed model quote.
func (c *Client) rotateRoutesLocked(model *public.Model) {
	for i, route := range model.Routes {
		for engine, current := range c.modelRoutes[model.Name] {
			if current == route {
				route.Generation = uuid.NewString()
				model.Routes[i] = route
				c.modelRoutes[model.Name][engine] = route
				break
			}
		}
	}
}

func mergeModelPrices(existing, discovered []*public.Model, cfg *config.Config) []*public.Model {
	existingModels := make(map[string]*public.Model, len(existing))
	for _, model := range existing {
		existingModels[model.Name] = model
	}

	for _, model := range discovered {
		if price, ok := cfg.ModelPrices[model.Name]; ok && (price.Engine == "" || price.Engine == model.Engine) {
			model.IPPM = price.InputPrice
			model.OPPM = price.OutputPrice
			model.CIPPM = price.CachedInputPrice
		} else if current, ok := existingModels[model.Name]; ok && current.Engine == model.Engine {
			model.IPPM = current.IPPM
			model.OPPM = current.OPPM
			model.CIPPM = current.CIPPM
		} else {
			model.IPPM = cfg.InputTokenPricePerMillion
			model.OPPM = cfg.OutputTokenPricePerMillion
			model.CIPPM = cfg.CachedInputTokenPricePerMillion
		}
	}
	return discovered
}

func (c *Client) modelsSnapshot() []*public.Model {
	c.modelsMu.RLock()
	defer c.modelsMu.RUnlock()

	models := make([]*public.Model, 0, len(c.Models))
	for _, model := range c.Models {
		copy := *model
		copy.Routes = slices.Clone(model.Routes)
		models = append(models, &copy)
	}
	return models
}

type modelRoute struct {
	model, format  string
	embedding      bool
	id, generation string
}

func (c *Client) findEngine(route modelRoute) (inference.Engine, error) {
	engine, _, err := c.selectEngine(route)
	return engine, err
}

func (c *Client) selectEngine(route modelRoute) (inference.Engine, public.ChatRoute, error) {
	c.modelsMu.RLock()
	defer c.modelsMu.RUnlock()
	engines := c.modelEngines[route.model]
	routes := c.modelRoutes[route.model]
	if route.id != "" || route.generation != "" {
		for engine, target := range routes {
			if !route.embedding && target.ID == route.id && target.Generation == route.generation && route.format != "" {
				if selected := engineForFormat(engine, route); selected != nil {
					return selected, target, nil
				}
			}
		}
		return nil, public.ChatRoute{}, fmt.Errorf("target route unavailable")
	}

	var candidates []inference.Engine
	for _, engine := range engines {
		if route.embedding && !engine.SupportsEmbedding(route.model) {
			continue
		}
		candidates = append(candidates, engine)
	}
	if len(candidates) == 0 {
		return nil, public.ChatRoute{}, fmt.Errorf("no eligible engine for model")
	}

	// Select the physical supply independently of the request protocol. Protocol
	// capability is negotiated only after this route is chosen; never fall back
	// to a different supplier just because it exposes a different format.
	rrKey := modelRoute{model: route.model, embedding: route.embedding}
	c.routingMu.Lock()
	index := c.routingRR[rrKey] % len(candidates)
	c.routingRR[rrKey] = (index + 1) % len(candidates)
	c.routingMu.Unlock()
	engine := candidates[index]
	selected := engineForFormat(engine, route)
	if selected == nil {
		return nil, routes[engine], fmt.Errorf("selected engine does not support requested format")
	}
	return selected, routes[engine], nil
}

func (c *Client) applyProxyBackends(backends []config.ProxyBackend) error {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()

	if backends == nil {
		return fmt.Errorf("proxy_backends update requires an array")
	}
	backends, err := config.NormalizeProxyBackends(backends)
	if err != nil {
		return err
	}
	current, _ := config.NormalizeProxyBackends(c.cfg.ProxyBackends)
	if reflect.DeepEqual(current, backends) {
		log.Printf("proxy backend configuration unchanged; skipping rebuild")
		return nil
	}

	currentEngines := make(map[proxyBackendKey]inference.Engine)
	for _, engine := range c.engines {
		proxy, ok := engine.(*namedProxy)
		if !ok {
			continue
		}
		currentEngines[proxy.backendKey()] = engine
	}
	proxyEngines := make([]inference.Engine, 0, len(backends))
	for _, backend := range backends {
		if !backend.Usable() {
			continue
		}
		key := makeProxyBackendKey(backend)
		if engine := currentEngines[key]; reusableProxy(engine, backend) {
			proxyEngines = append(proxyEngines, engine)
			continue
		}
		engine, err := c.newProxyEngine(c.cfg, backend)
		if err != nil {
			log.Printf("init proxy backend %q error: %v", backend.Name, err)
			continue
		}
		proxyEngines = append(proxyEngines, engine)
	}

	engines := make([]inference.Engine, 0, len(c.engines)+len(proxyEngines))
	for _, engine := range c.engines {
		switch engine.Name() {
		case "openai", "responses", "anthropic":
		default:
			if _, ok := engine.(*namedProxy); !ok {
				engines = append(engines, engine)
			}
		}
	}
	c.engines = append(engines, proxyEngines...)

	c.cfg.ProxyBackends = backends
	c.routingMu.Lock()
	clear(c.routingRR)
	c.routingMu.Unlock()
	if _, err := c.refreshModelsLocked(c.ctx, false); err != nil {
		return err
	}
	c.pushModelUpdate()
	log.Printf("applied %d proxy backend configurations", len(backends))
	return nil
}

// SetModelPrice 设置模型价格信息，支持按模型定价
func (c *Client) SetModelPrice(engine string, inputTokenPrice float64, outputTokenPrice float64, cachedInputTokenPrice float64, modelName string) interface{} {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	c.modelsMu.Lock()
	defer c.modelsMu.Unlock()
	type TIP struct {
		InputPrice       float64 `json:"inputPriceMax"`
		OutputPrice      float64 `json:"outputPriceMax"`
		CachedInputPrice float64 `json:"cachedInputPriceMax"`
		ModelName        string  `json:"modelName"`
		Engine           string  `json:"engine"`
		Msg              string  `json:"tip"`
	}
	tip := TIP{
		InputPrice:       0,
		OutputPrice:      0,
		CachedInputPrice: 0,
		ModelName:        modelName,
		Engine:           engine,
		Msg:              "",
	}

	// 获取价格上限
	ippmM, oppmM, cippmM := c.getModelPriceScope(modelName)

	// 确保价格非负
	if inputTokenPrice < 0 {
		inputTokenPrice = 0
	}
	if outputTokenPrice < 0 {
		outputTokenPrice = 0
	}
	if cachedInputTokenPrice < 0 {
		cachedInputTokenPrice = 0
	}

	// 查找并更新对应的模型
	modelFound := false
	for i := range c.Models {
		if c.Models[i].Name == modelName && c.Models[i].Engine == engine {
			old := *c.Models[i]
			modelFound = true
			log.Printf("🎯 Found model to update: %s/%s (current: ippm=%.6f, oppm=%.6f, cippm=%.6f)",
				engine, modelName, c.Models[i].IPPM, c.Models[i].OPPM, c.Models[i].CIPPM)

			// 检查价格是否超过上限
			if inputTokenPrice > ippmM && ippmM > 0 {
				tip.InputPrice = ippmM
				tip.Msg = fmt.Sprintf("输入token价格过高，最大允许值为%.6f", ippmM)
				c.Models[i].IPPM = ippmM
			} else {
				c.Models[i].IPPM = inputTokenPrice
			}

			if outputTokenPrice > oppmM && oppmM > 0 {
				if tip.Msg != "" {
					tip.Msg += "; "
				}
				tip.OutputPrice = oppmM
				tip.Msg += fmt.Sprintf("输出token价格过高，最大允许值为%.6f", oppmM)
				c.Models[i].OPPM = oppmM
			} else {
				c.Models[i].OPPM = outputTokenPrice
			}

			if cachedInputTokenPrice > cippmM && cippmM > 0 {
				if tip.Msg != "" {
					tip.Msg += "; "
				}
				tip.CachedInputPrice = cippmM
				tip.Msg += fmt.Sprintf("缓存输入token价格过高，最大允许值为%.6f", cippmM)
				c.Models[i].CIPPM = cippmM
			} else {
				c.Models[i].CIPPM = cachedInputTokenPrice
			}

			if tip.Msg == "" {
				tip.Msg = "设置成功"
			}
			if old.IPPM != c.Models[i].IPPM || old.OPPM != c.Models[i].OPPM || old.CIPPM != c.Models[i].CIPPM {
				c.rotateRoutesLocked(c.Models[i])
			}

			log.Printf("✅ Model price updated: %s/%s (new: ippm=%.6f, oppm=%.6f, cippm=%.6f)",
				engine, modelName, c.Models[i].IPPM, c.Models[i].OPPM, c.Models[i].CIPPM)
			if c.cfg.ModelPrices == nil {
				c.cfg.ModelPrices = make(map[string]config.ModelPrice)
			}
			c.cfg.ModelPrices[modelName] = config.ModelPrice{
				Engine:           engine,
				InputPrice:       c.Models[i].IPPM,
				OutputPrice:      c.Models[i].OPPM,
				CachedInputPrice: c.Models[i].CIPPM,
			}
			break
		}
	}

	if !modelFound {
		log.Printf("⚠️ Model not found: %s/%s (available models: %d)", engine, modelName, len(c.Models))
		tip.Msg = fmt.Sprintf("模型未找到: %s/%s", engine, modelName)
	}

	return &tip
}

func (c *Client) getModelPriceScope(modelName string) (float64, float64, float64) {
	for m, scope := range c.ModelPriceScope {
		if m == modelName {
			return scope.inputPriceMax, scope.outputPriceMax, scope.cachedInputPriceMax
		}
	}
	fmt.Println("server model price scope not found, use platform max value")
	return c.cfg.IPPMMax, c.cfg.OPPMMax, c.cfg.CIPPMMax
}

// bandwidthMbps 返回客户端配置的上行带宽（Mbps），cfg 为 nil 时返回 0。
func (c *Client) bandwidthMbps() float64 {
	if c.cfg == nil {
		return 0
	}
	return c.cfg.BandwidthMbps
}

func (c *Client) maxConnections() *int {
	if c.runtime == nil {
		return nil
	}
	limit := c.runtime.limit()
	return &limit
}

// pushModelUpdate 主动推送模型价格更新到 server（不等心跳）
func (c *Client) pushModelUpdate() {
	c.sendInventory(strconv.FormatInt(time.Now().UnixMilli(), 10))
}

func (c *Client) sendInventory(timestamp string) {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	if c.controlConn == nil {
		log.Println("⚠️ WebSocket not connected, skip pushing model update")
		return
	}

	models := c.modelsSnapshot()
	pong := public.PPMessage{
		Type:            public.PONG,
		Timestamp:       timestamp,
		AvailableModels: models,
		BandwidthMbps:   c.bandwidthMbps(),
		MaxConnections:  c.maxConnections(),
	}
	response := public.WSMessage{
		Type:    public.KEEPALIVE,
		Content: pong,
	}

	// A failed inventory write can leave the gateway dispatching retired pins.
	_ = c.controlConn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	err := c.controlConn.WriteJSON(response)
	_ = c.controlConn.SetWriteDeadline(time.Time{})
	if err != nil {
		_ = c.controlConn.Close()
		log.Printf("❌ Push model update error: %v", err)
	} else {
		log.Printf("✅ Pushed model price update to server (%d models)", len(models))
	}
}

// WriteWSMessage 线程安全的 WebSocket 写入方法
func (c *Client) WriteWSMessage(msg public.WSMessage) error {
	c.wsMu.Lock()
	defer c.wsMu.Unlock()
	if c.controlConn == nil {
		return fmt.Errorf("WebSocket not connected")
	}
	return c.controlConn.WriteJSON(msg)
}

// Close 关闭客户端连接
func (c *Client) Close() error {
	var errors []error

	// 取消上下文
	if c.cancel != nil {
		c.cancel()
	}

	// 关闭 WebSocket 连接
	c.wsMu.Lock()
	if c.controlConn != nil {
		if err := c.controlConn.Close(); err != nil {
			errors = append(errors, fmt.Errorf("close WebSocket connection error: %w", err))
		}
		c.controlConn = nil
		log.Println("WebSocket connection closed")
	}
	c.wsMu.Unlock()
	c.desktopWG.Wait()

	if len(errors) > 0 {
		return fmt.Errorf("close client errors: %v", errors)
	}

	return nil
}

// ModelPriceMessage TCP服务器发送的模型价格设置消息
type ModelPriceMessage struct {
	Engine           string  `json:"engine"`
	Model            string  `json:"model"`
	InputPrice       float64 `json:"ippm"`
	OutputPrice      float64 `json:"oppm"`
	CachedInputPrice float64 `json:"cippm"`
}

// UnmarshalJSON 自定义 JSON 反序列化，支持字符串格式的价格
func (m *ModelPriceMessage) UnmarshalJSON(data []byte) error {
	// 定义一个临时结构体，将价格字段定义为 interface{} 类型
	type Alias struct {
		Engine           string      `json:"engine"`
		Model            string      `json:"model"`
		InputPrice       interface{} `json:"ippm"`
		OutputPrice      interface{} `json:"oppm"`
		CachedInputPrice interface{} `json:"cippm"`
	}

	var alias Alias
	if err := json.Unmarshal(data, &alias); err != nil {
		return err
	}

	m.Engine = alias.Engine
	m.Model = alias.Model

	// 处理 InputPrice - 可能是字符串或数字
	m.InputPrice = parseFloat(alias.InputPrice)

	// 处理 OutputPrice - 可能是字符串或数字
	m.OutputPrice = parseFloat(alias.OutputPrice)

	// 处理 CachedInputPrice - 可能是字符串或数字
	m.CachedInputPrice = parseFloat(alias.CachedInputPrice)

	return nil
}

// parseFloat 将 interface{} 转换为 float64，支持字符串和数字类型
func parseFloat(v interface{}) float64 {
	switch val := v.(type) {
	case float64:
		return val
	case string:
		var f float64
		_, _ = fmt.Sscanf(val, "%f", &f)
		return f
	case int:
		return float64(val)
	case int64:
		return float64(val)
	default:
		return 0
	}
}

// handleTCPMessage 处理接收到的TCP消息
func (c *Client) handleTCPMessage(data []byte) {
	// 尝试解析为模型价格消息
	// 定义完整的消息结构
	type TcpMessageWithPrices struct {
		Type      string              `json:"type"`
		Data      []ModelPriceMessage `json:"data"`
		TimeStamp int64               `json:"timestamp"`
		ID        string              `json:"id"`
	}
	type tcpMessageType struct {
		Type string `json:"type"`
	}
	var envelope tcpMessageType
	if err := json.Unmarshal(data, &envelope); err != nil {
		log.Printf("unmarshal TCP message error: %v", err)
		return
	}
	log.Printf("📥 Received TCP message: type=%s", envelope.Type)
	if envelope.Type == "registration_inventory" {
		if c.cfg == nil || !c.cfg.DesktopInventory {
			log.Print("ignoring registration inventory for a standalone node")
			return
		}
		var message struct {
			Data registrationInventory `json:"data"`
		}
		if err := json.Unmarshal(data, &message); err != nil {
			log.Printf("invalid registration inventory: %v", err)
		} else if err := c.applyRegistrationInventory(message.Data); err != nil {
			log.Printf("apply registration inventory: %v", err)
		}
		return
	}
	if envelope.Type == "proxy_backends" {
		var message struct {
			Type string                `json:"type"`
			Data []config.ProxyBackend `json:"data"`
		}
		if err := json.Unmarshal(data, &message); err != nil {
			log.Printf("unmarshal proxy backends error: %v", err)
			return
		}
		if err := c.applyProxyBackends(message.Data); err != nil {
			log.Printf("apply proxy backends error: %v", err)
		}
		return
	}

	if envelope.Type == "max_connections" {
		var message struct {
			Type string `json:"type"`
			Data struct {
				MaxConnections *int `json:"max_connections"`
			} `json:"data"`
		}
		if err := json.Unmarshal(data, &message); err != nil {
			log.Printf("unmarshal max_connections error: %v", err)
			return
		}
		limit := message.Data.MaxConnections
		if limit == nil || *limit < 0 || c.runtime == nil {
			log.Print("invalid max_connections update: expected a non-negative integer")
			return
		}
		c.runtime.setMaxConnections(*limit)
		c.pushModelUpdate()
		return
	}

	var messages TcpMessageWithPrices
	if err := json.Unmarshal(data, &messages); err != nil {
		log.Printf("unmarshal TCP message error: %v", err)
		return
	}

	if messages.Type != "model_prices" {
		log.Printf("invalid message type: %s", messages.Type)
		return
	}

	log.Printf("Processing price config: ID=%s, Timestamp=%d, Models=%d",
		messages.ID, messages.TimeStamp, len(messages.Data))

	registeredModels := make([]string, 0, len(messages.Data))
	modelPrices := make(map[string]config.ModelPrice, len(messages.Data))
	for _, priceMsg := range messages.Data {
		// 验证消息字段
		if priceMsg.Engine == "" || priceMsg.Model == "" {
			log.Printf("⚠ Invalid model price message: engine or model is empty")
			continue
		}

		registeredModels = append(registeredModels, priceMsg.Model)
		modelPrices[priceMsg.Model] = config.ModelPrice{
			Engine: priceMsg.Engine, InputPrice: priceMsg.InputPrice,
			OutputPrice: priceMsg.OutputPrice, CachedInputPrice: priceMsg.CachedInputPrice,
		}
	}
	c.lifecycleMu.Lock()
	c.cfg.RegisteredModels = registeredModels
	c.modelsMu.Lock()
	c.cfg.ModelPrices = modelPrices
	c.modelsMu.Unlock()
	if _, err := c.refreshModelsLocked(c.ctx, false); err != nil {
		c.lifecycleMu.Unlock()
		log.Printf("refresh selected models error: %v", err)
		return
	}
	c.lifecycleMu.Unlock()

	log.Printf("✅ Price configuration applied successfully for %d models", len(messages.Data))

	// TCP 价格更新后，立即通过 WebSocket 推送最新模型信息到 server
	c.pushModelUpdate()
}
