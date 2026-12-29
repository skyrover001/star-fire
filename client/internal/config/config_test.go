package config

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestProxyBackendFormatsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		input   string
		primary string
		formats []string
	}{
		{`{}`, "openai", nil},
		{`{"format":"anthropic"}`, "anthropic", nil},
		{`{"formats":["Responses","responses"]}`, "responses", nil},
		{`{"format":"openai","formats":[" Anthropic ","responses","anthropic"]}`, "anthropic", []string{"anthropic", "responses"}},
	} {
		var backend ProxyBackend
		if err := json.Unmarshal([]byte(tc.input), &backend); err != nil {
			t.Fatal(err)
		}
		if !backend.Enabled || backend.Format != tc.primary || !reflect.DeepEqual(backend.Formats, tc.formats) {
			t.Fatalf("%s decoded to %+v", tc.input, backend)
		}
		data, err := json.Marshal(backend)
		if err != nil {
			t.Fatal(err)
		}
		var wire map[string]json.RawMessage
		if err := json.Unmarshal(data, &wire); err != nil || string(wire["format"]) != `"`+tc.primary+`"` || (wire["formats"] != nil) != (tc.formats != nil) {
			t.Fatalf("unexpected legacy wire format: %s (%v)", data, err)
		}
		var roundTrip ProxyBackend
		if err := json.Unmarshal(data, &roundTrip); err != nil || !reflect.DeepEqual(backend, roundTrip) {
			t.Fatalf("round trip of %s: %+v (%v)", data, roundTrip, err)
		}
	}
}

func TestProxyBackendModelFormats(t *testing.T) {
	var b ProxyBackend
	if err := json.Unmarshal([]byte(`{"formats":["openai-chat"],"model_formats":{"M":[" OpenAI-Responses ","responses","anthropic"],"m":["anthropic"]}}`), &b); err != nil {
		t.Fatal(err)
	}
	snapshot, err := NormalizeProxyBackends([]ProxyBackend{b})
	if err != nil {
		t.Fatal(err)
	}
	b.ModelFormats["M"][0] = "openai"
	delete(b.ModelFormats, "m")
	raw, err := json.Marshal(snapshot[0])
	if err != nil {
		t.Fatal(err)
	}
	var got ProxyBackend
	if err := json.Unmarshal(raw, &got); err != nil || got.Format != "openai" || !reflect.DeepEqual(got.ModelFormats, map[string][]string{"M": {"responses", "anthropic"}, "m": {"anthropic"}}) {
		t.Fatalf("lost model overrides: %s, %v", raw, err)
	}
	for _, invalid := range []string{`{"M":[]}`, `{"M":null}`, `{"M":["unknown"]}`, `{"": ["openai"]}`, `{" M ":["openai"]}`, `{"M":"openai"}`} {
		if err := json.Unmarshal([]byte(`{"model_formats":`+invalid+`}`), &got); err == nil {
			t.Errorf("accepted %s", invalid)
		}
	}
}

func TestProxyBackendRejectsUnsupportedFormats(t *testing.T) {
	for _, data := range []string{`{"format":"unsupported"}`, `{"formats":["openai","unsupported"]}`} {
		var backend ProxyBackend
		if err := json.Unmarshal([]byte(data), &backend); err == nil {
			t.Fatalf("accepted %s", data)
		}
	}
	cfg := &Config{StarFireHost: "https://server.test", JoinToken: "fixture", LocalInferenceType: "openai",
		ProxyBackends: []ProxyBackend{{BaseURL: "https://proxy.test", APIKey: "fixture", Enabled: true, Formats: []string{"responses", "unsupported"}}}}
	if err := ValidateConfig(cfg); err == nil {
		t.Fatal("accepted invalid programmatic proxy configuration")
	}
}

func TestProxyBackendPublicAlias(t *testing.T) {
	var backend ProxyBackend
	if err := json.Unmarshal([]byte(`{"name":"desk-a","route_id":"public-a","base_url":"https://private.example/v1","api_key":"fixture-secret"}`), &backend); err != nil {
		t.Fatal(err)
	}
	if backend.PublicRouteID() != "public-a" {
		t.Fatal("explicit route alias lost")
	}
	for _, unsafe := range []string{backend.APIKey, "prefix-" + backend.APIKey, "sk-looks-like-a-key", backend.BaseURL, "private.example", "bad\nalias"} {
		backend.RouteID = unsafe
		if backend.PublicRouteID() != "" {
			t.Error("unsafe alias was advertised")
		}
	}
	backend.RouteID = ""
	if backend.PublicRouteID() != "desk-a" {
		t.Fatal("explicit backend name lost")
	}
	legacy := (&Config{OpenAIKey: "fixture-secret", OpenAIBaseURL: "https://legacy.test/v1"}).ConfiguredProxyBackends()
	if len(legacy) != 1 || legacy[0].PublicRouteID() != "" {
		t.Fatal("legacy credential acquired an invented alias")
	}
}

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "starfire_config.json")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestSaveJoinTokenPreservesOtherSettings(t *testing.T) {
	configPath := writeTestConfig(t, `{"token":"old-token","host":"https://server.test","registered_models":["model-a"]}`)

	if err := SaveJoinToken(configPath, "new-token"); err != nil {
		t.Fatalf("save join token: %v", err)
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var saved struct {
		Token            string   `json:"token"`
		Host             string   `json:"host"`
		RegisteredModels []string `json:"registered_models"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("parse saved config: %v", err)
	}
	if saved.Token != "new-token" || saved.Host != "https://server.test" || !reflect.DeepEqual(saved.RegisteredModels, []string{"model-a"}) {
		t.Fatalf("unexpected saved config: %#v", saved)
	}
}

func TestLoadConfigExplicitFlagsBeatEnvironmentAndFile(t *testing.T) {
	configPath := writeTestConfig(t, `{"host":"https://file.test","token":"file-token"}`)
	t.Setenv("STARFIRE_HOST", "https://env.test")
	t.Setenv("STARFIRE_TOKEN", "env-token")

	originalFlags := flag.CommandLine
	originalArgs := os.Args
	t.Cleanup(func() {
		flag.CommandLine = originalFlags
		os.Args = originalArgs
	})
	flag.CommandLine = flag.NewFlagSet("config-test", flag.ContinueOnError)
	os.Args = []string{
		"starfire", "-host", "https://flag.test", "-token", "flag-token",
		"-engine", "ollama", "-config", configPath,
	}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StarFireHost != "https://flag.test" || cfg.JoinToken != "flag-token" {
		t.Fatalf("explicit flags lost precedence: host=%q token=%q", cfg.StarFireHost, cfg.JoinToken)
	}
}

func TestLoadConfigFileSupportsDesktopSchema(t *testing.T) {
	for _, name := range []string{
		"STARFIRE_HOST", "STARFIRE_TOKEN", "STARFIRE_ENGINE", "OLLAMA_HOST",
		"OPENAI_API_KEY", "OPENAI_API_BASE", "STAR_FIRE_INPUT_TOKEN_PRICE_PER_M",
		"STAR_FIRE_OUTPUT_TOKEN_PRICE_PER_M", "STAR_FIRE_CACHED_INPUT_TOKEN_PRICE_PER_M",
	} {
		t.Setenv(name, "")
	}
	cfg := &Config{ConfigFile: writeTestConfig(t, `{
		"host":"https://server.test","token":"file-token","model_mode":"proxy",
		"ollama_host":"http://ollama.test:11434","proxy_base_url":"https://legacy.test/v1",
		"proxy_api_key":"legacy-key","app_port":29527,"ippm":"3.8","oppm":8.3,"cippm":"1.0",
		"proxy_backends":[{"name":"a","base_url":"https://a.test/api","api_key":"key-a"}],
		"model_prices":{"shared":{"engine":"openai","ippm":"4.2","oppm":8.4,"cippm":"1.2"}},
		"registered_models":["shared","local-running"]
	}`)}

	if err := loadConfigFile(cfg, nil); err != nil {
		t.Fatal(err)
	}

	if cfg.StarFireHost != "https://server.test" || cfg.JoinToken != "file-token" || cfg.LocalInferenceType != "openai" || !cfg.OpenAIOnly {
		t.Fatalf("desktop fields not loaded: %+v", cfg)
	}
	if cfg.APPPort != 29527 || cfg.InputTokenPricePerMillion != 3.8 || cfg.OutputTokenPricePerMillion != 8.3 || cfg.CachedInputTokenPricePerMillion != 1.0 {
		t.Fatalf("numeric fields not loaded: %+v", cfg)
	}
	if len(cfg.ProxyBackends) != 1 || !cfg.ProxyBackends[0].Enabled || cfg.ProxyBackends[0].BaseURL != "https://a.test/api/v1" {
		t.Fatalf("proxy backends not normalized: %+v", cfg.ProxyBackends)
	}
	if cfg.ModelPrices["shared"].InputPrice != 4.2 {
		t.Fatalf("model prices not loaded: %+v", cfg.ModelPrices)
	}
	if len(cfg.RegisteredModels) != 2 || cfg.RegisteredModels[0] != "shared" || cfg.RegisteredModels[1] != "local-running" {
		t.Fatalf("registered models not loaded: %+v", cfg.RegisteredModels)
	}
}

func TestLoadConfigFileDoesNotOverrideEnvironmentOrExplicitFlags(t *testing.T) {
	t.Setenv("STARFIRE_HOST", "https://env.test")
	t.Setenv("STAR_FIRE_INPUT_TOKEN_PRICE_PER_M", "6.5")
	cfg := &Config{
		ConfigFile:                writeTestConfig(t, `{"host":"https://file.test","token":"file-token","ippm":"3.8","oppm":"8.3"}`),
		StarFireHost:              "https://env.test",
		JoinToken:                 "flag-token",
		InputTokenPricePerMillion: 6.5,
	}

	if err := loadConfigFile(cfg, map[string]bool{"token": true}); err != nil {
		t.Fatal(err)
	}

	if cfg.StarFireHost != "https://env.test" {
		t.Fatalf("file overrode environment host: %q", cfg.StarFireHost)
	}
	if cfg.JoinToken != "flag-token" {
		t.Fatalf("file overrode flag token: %q", cfg.JoinToken)
	}
	if cfg.InputTokenPricePerMillion != 6.5 {
		t.Fatalf("file overrode environment price: %v", cfg.InputTokenPricePerMillion)
	}
	if cfg.OutputTokenPricePerMillion != 8.3 {
		t.Fatalf("file fallback was not applied: %v", cfg.OutputTokenPricePerMillion)
	}
}

func TestProxyModeRespectsExplicitEngineChoices(t *testing.T) {
	for _, tc := range []struct {
		name, extraFields, envEngine string
		flags                        map[string]bool
		initialEngine, wantEngine    string
	}{
		{"mixed in file", `,"openai_only":false`, "", nil, "ollama", "all"},
		{"mixed on command line", `,"openai_only":true`, "", map[string]bool{"openai-only": true}, "ollama", "all"},
		{"engine in file", `,"engine":"all"`, "", nil, "ollama", "all"},
		{"engine in environment", ``, "ollama", nil, "ollama", "ollama"},
		{"engine on command line", ``, "", map[string]bool{"engine": true}, "all", "all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("STARFIRE_ENGINE", tc.envEngine)
			cfg := &Config{LocalInferenceType: tc.initialEngine, ConfigFile: writeTestConfig(t, `{"model_mode":"proxy"`+tc.extraFields+`}`)}
			if err := loadConfigFile(cfg, tc.flags); err != nil {
				t.Fatal(err)
			}
			if cfg.OpenAIOnly || cfg.LocalInferenceType != tc.wantEngine {
				t.Fatalf("engine=%q openai_only=%t, want %q and false", cfg.LocalInferenceType, cfg.OpenAIOnly, tc.wantEngine)
			}
		})
	}
}

func TestLoadConfigFileReportsMissingOrInvalidConfig(t *testing.T) {
	cfg := &Config{ConfigFile: filepath.Join(t.TempDir(), "absent.json")}
	if err := loadConfigFile(cfg, nil); err != nil {
		t.Fatalf("implicit config should be optional: %v", err)
	}
	if err := loadConfigFile(cfg, map[string]bool{"config": true}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing explicit config: %v", err)
	}
	cfg.ConfigFile = writeTestConfig(t, `{"proxy_backends":[`)
	var syntaxErr *json.SyntaxError
	if err := loadConfigFile(cfg, nil); !errors.As(err, &syntaxErr) {
		t.Fatalf("invalid JSON: %v", err)
	}
}

func TestValidateConfigAcceptsProxyBackendKey(t *testing.T) {
	cfg := &Config{
		StarFireHost:       "http://server.test",
		JoinToken:          "token",
		LocalInferenceType: "openai",
		ProxyBackends: []ProxyBackend{
			{Name: "a", BaseURL: "https://a.test/v1", APIKey: "key-a", Enabled: true},
		},
	}

	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("proxy backend key should satisfy OpenAI requirement: %v", err)
	}
}

func TestProxyModeRequiresBackendFromFile(t *testing.T) {
	for _, tc := range []struct{ name, fields, envKey, envBase string }{
		{"environment key only", ``, "unrelated", ""},
		{"empty list", `,"proxy_backends":[]`, "unrelated", "https://env.test"},
		{"legacy key only", `,"proxy_api_key":"fixture"`, "", ""},
		{"missing address", `,"proxy_api_key":"fixture"`, "", "https://env.test"},
		{"missing key", `,"proxy_base_url":"https://file.test"`, "unrelated", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OPENAI_API_KEY", tc.envKey)
			t.Setenv("OPENAI_API_BASE", tc.envBase)
			oldFlags, oldArgs := flag.CommandLine, os.Args
			t.Cleanup(func() { flag.CommandLine, os.Args = oldFlags, oldArgs })
			flag.CommandLine = flag.NewFlagSet(t.Name(), flag.ContinueOnError)
			path := writeTestConfig(t, `{"host":"https://server.test","token":"fixture"`+tc.fields+`}`)
			os.Args = []string{"starfire", "-engine", "openai", "-config", path}
			cfg, err := LoadConfig()
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.ConfiguredProxyBackends()) != 0 || ValidateConfig(cfg) == nil {
				t.Fatal("proxy mode accepted a backend without an explicit address and key in the file")
			}
		})
	}
}

func TestDesktopProxyListIsAuthoritative(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("OPENAI_API_BASE", "")
	for _, tc := range []struct {
		name, fields string
		valid, list  bool
	}{
		{"legacy", ``, true, false},
		{"empty", `,"proxy_backends":[]`, false, true},
		{"disabled", `,"proxy_backends":[{"base_url":"https://disabled.test","api_key":"fixture","enabled":false}]`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{StarFireHost: "https://server.test", JoinToken: "fixture", LocalInferenceType: "openai",
				ConfigFile: writeTestConfig(t, `{"proxy_base_url":"https://legacy.test","proxy_api_key":"legacy"`+tc.fields+`}`)}
			if err := loadConfigFile(cfg, nil); err != nil {
				t.Fatal(err)
			}
			if err := ValidateConfig(cfg); (err == nil) != tc.valid || (cfg.ProxyBackends != nil) != tc.list {
				t.Fatalf("proxy-only validation = %v, explicit list = %t", err, cfg.ProxyBackends != nil)
			}
		})
	}
	cfg := &Config{StarFireHost: "https://server.test", JoinToken: "fixture", LocalInferenceType: "all", ProxyBackends: []ProxyBackend{}}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("mixed mode with only external Ollama: %v", err)
	}
	cfg.OpenAIOnly = true
	if err := ValidateConfig(cfg); err == nil {
		t.Fatal("proxy-only registration accepted an empty list")
	}
}

func TestValidateConfigRequiresEnabledBackendKey(t *testing.T) {
	cfg := &Config{
		StarFireHost:       "http://server.test",
		JoinToken:          "token",
		LocalInferenceType: "openai",
		ProxyBackends: []ProxyBackend{
			{Name: "a", BaseURL: "https://a.test/v1", APIKey: "", Enabled: true},
			{Name: "b", BaseURL: "https://b.test/v1", APIKey: "key-b", Enabled: false},
		},
	}
	if err := ValidateConfig(cfg); err == nil {
		t.Fatalf("expected validation to fail for empty/disabled backend keys")
	}
}

func TestLoadConfigOnlyFileSatisfiesRequiredParams(t *testing.T) {
	for _, name := range []string{
		"STARFIRE_HOST", "STARFIRE_TOKEN", "STARFIRE_ENGINE", "OLLAMA_HOST",
		"OPENAI_API_KEY", "OPENAI_API_BASE", "STAR_FIRE_INPUT_TOKEN_PRICE_PER_M",
		"STAR_FIRE_OUTPUT_TOKEN_PRICE_PER_M", "STAR_FIRE_CACHED_INPUT_TOKEN_PRICE_PER_M",
	} {
		t.Setenv(name, "")
	}

	originalFlags := flag.CommandLine
	originalArgs := os.Args
	t.Cleanup(func() {
		flag.CommandLine = originalFlags
		os.Args = originalArgs
	})
	flag.CommandLine = flag.NewFlagSet("config-test", flag.ContinueOnError)
	configPath := writeTestConfig(t, `{
		"host":"http://server.test","token":"file-token","engine":"openai",
		"proxy_base_url":"https://proxy.test/v1","proxy_api_key":"file-key"
	}`)
	os.Args = []string{"starfire", "-config", configPath}

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateConfig(cfg); err != nil {
		t.Fatalf("config-file-only invocation should satisfy all required params: %v", err)
	}
	if cfg.LocalInferenceType != "openai" || cfg.OpenAIKey != "file-key" {
		t.Fatalf("proxy key not loaded from file: engine=%q key=%q", cfg.LocalInferenceType, cfg.OpenAIKey)
	}
}
