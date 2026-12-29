<p align="right">
   <a href="./README.md">中文</a> | <strong>English</strong>
</p>
<div align="center">

![start-fire](/unit/img/logo.png)

# Star Fire

MaaS-layer Personal Computing Power Service Platform

</div>

## Introduction

> [!NOTE]  
> This project allows you to share idle computing power (GPU) over the internet via MaaS, and earn API fee revenue from other users calling the shared models.
> [!IMPORTANT]
> - This project is for personal learning purposes only. Stability is not guaranteed, and no technical support is provided.
> - Users must comply with OpenAI's [Terms of Use](https://openai.com/policies/terms-of-use) and all **applicable laws and regulations**. Any illegal use is strictly prohibited.
> - In accordance with the [Interim Measures for the Management of Generative AI Services](http://www.cac.gov.cn/2023-07/13/c_1690898327029107.htm), do not provide unregistered generative AI services to the public in China.

## Architecture

![/unit/img/arch.png](unit/img/arch.png)

## Key Features

Star-fire provides a rich set of features:

1. One-click connection of local LLMs to the star-fire cloud service, offering OpenAI chat, responses, and Anthropic messages standard LLM API services to all registered users
2. Automatic discovery and real-time registration of inference engines and models; supports proxy mode for forwarding model services, stable direct backends, and simultaneous routing to direct backends and contributors
3. Model-level load balancing with streaming chat support
4. User login, registration, token management, contributor membership, and user membership tier settings
5. Token-based billing per user, model, and conversation
6. Multimodal model support (image-to-text)\Embedding model support
7. Model marketplace: users can browse and select their preferred models
8. Revenue statistics: users can view earnings from shared models
9. Usage statistics: users can track their own model usage
10. Contributors can set prices for their shared models; users can set price caps; the platform automatically selects the optimal server and provides affinity and prefix-cache-hit intelligent routing

## TODO

1. Support more inference engines: vllm, llama.cpp, sglang
2. Client optimization: lighter and more optimized
3. Model marketplace optimization: billing, rate limiting, etc.
4. Support multimodal and video-stream inference (direct mode)
5. Support service QoS

## Supported Inference Engines

1. ollama
2. proxy (proxy mode)

## Usage

Run `make install` to compile and install. After completion, you will find executables in the `build/server` and `build/client` directories.

### Server

1. Run with Go: `go run main.go` (default port 8080)
2. Build and run: `go build -o server main.go && ./server`
3. Build and run via Dockerfile

### User

1. Register and log in with your email address.

#### Sharing Models

**PC Client (macOS & Windows, GUI client, see releases):**

![img.png](unit/img/pc.png)

- Log in with username/password; models are automatically registered and discovered
- Customize model pricing in real time
- View real-time revenue
- Mixed inference engine support

**Setting Ollama concurrency and node connection pool**

Under "Ollama (Local)", check "Host Ollama by StarFire" and enter the number of concurrent requests (leave blank for 1). Select the downloaded models in "Model Configuration" and save, then click "Start Compute Registration". StarFire starts a separate `ollama serve` on `127.0.0.1:11435`, passes `OLLAMA_NUM_PARALLEL`, automatically pre-warms the selected chat models, and registers the node. To load a model ahead of time, select a row in the main list and click "Pre-warm Individually". After changing the concurrency, stop registration first and then restart it.

When the connection slider is at the far left (Auto), the node connection pool follows the hosted concurrency. Manual settings only lower the pool size. For example, with Ollama concurrency of 4, a slider value of 0 or 6 requests 4 slots, while a slider value of 2 requests 2. The gateway then takes the smaller value against the contributor membership limit, and chat, Responses, and embedding requests for all models share this pool. "Account Connection Usage" in the UI counts the entire account. Actual inference parallelism is also affected by the model, context, and available memory.

Hosting is off by default. When using an existing Ollama service, set `OLLAMA_NUM_PARALLEL` in the environment that starts the service and restart it. Select the chat models to share in the main list and click "Load Model"; models already resident can be registered directly. For external Ollama and proxy mode, a connection slider value of 0 uses the membership default.

To share only Proxy models, select "Proxy Mode", enable the backend, check the models in "Model Configuration" and save, then click "Start Compute Registration". Refresh, registration, and request forwarding work even when Ollama is offline. To also share models from an external Ollama, check "Also Use External Ollama" and load the selected Ollama chat models before registering. Switching modes preserves each mode's model selection.

Click "Refresh Model List" to rediscover models. Both modes share the "Run Log" at the bottom of the window, which shows discovery counts, pre-warm progress, gateway confirmations, node forwarding, and revenue notifications. Stopping registration shuts down the Ollama hosted by this session. The desktop app and Go node must use the same version to display gateway confirmations and forwarding sources.

Click the close button of the main window and choose "Yes" to minimize and keep the service running. On Windows, you can restore it from the tray menu via "Show Window"; if the system does not show a tray icon, restore it from the taskbar. Choosing "No" stops the service and exits, and "Cancel" keeps the window open.

**CLI Mode:**

1. Download the client or compile locally: `make client` (files are in `build/client`)
2. Go to the Model Marketplace page, click "Register to Star Fire", and obtain a registration token
3. Register the client:

    - **Windows:** `starfire.exe -host (host) -token {register token} -config ./config.json`
    - **macOS:** `starfire -host (host) -token {register token} -config ./config.json`
    - **Linux:** `./starfire -host (host) -token {register token} -config ./config.json`

4. Run models locally with ollama, or proxy third-party models in proxy mode; the client automatically pushes model info to the server, prepares to serve, and earns real-time revenue
5. Check the Revenue page to view earnings from all your shared models

**Per-model pricing via configuration file**

The client reads `starfire_config.json` from the current directory by default, or you can specify a path with `-config`. Besides per-model prices, `host`, `token`, `engine`, and the OpenAI/proxy credentials can also live in the config file, so you can start with just `-config` and no other required flags:

```json
{
  "host": "https://starfire.example.com",
  "token": "your-registration-token",
  "model_mode": "proxy",
  "ollama_num_parallel": 1,
  "proxy_backends": [
    {
      "name": "upstream",
      "base_url": "https://proxy.example.com/v1",
      "api_key": "your-proxy-key",
      "formats": [
        "openai-chat",
        "openai-responses"
      ],
      "enabled": true
    }
  ],
  "registered_models": ["DeepSeek-V4", "GLM-5.2"],
  "ippm": "3.8",
  "oppm": "8.3",
  "cippm": "0.5",
  "model_prices": {
    "DeepSeek-V4": {
      "ippm": "2.99",
      "oppm": "14.99",
      "cippm": "0.3"
    },
    "GLM-5.2": {
      "ippm": "3.99",
      "oppm": "19.99",
      "cippm": "0.4"
    }
  }
}
```

On Linux, run the standalone Go node with `./starfire -config ./config.json -port 0`. Port 0 disables the desktop connection. Proxy mode uses only enabled proxy backends by default. Set `"openai_only": false` to include Ollama. Use model IDs returned by the proxy's `/v1/models` endpoint in `registered_models`.

The node uses only enabled proxy backends from the configuration file. Set both `base_url` and `api_key` for each entry in `proxy_backends`.

Price priority (highest to lowest): command-line flags > environment variables > config file. Models not listed in `model_prices` use the top-level `ippm/oppm` or the default price.

#### Using Models

1. Browse and select a model on the Model Marketplace page
2. Go to the API Keys page to create and obtain an API key
3. Use `/v1/models` to list all available models
4. Use `/v1/chat/completions` and `/v1/responses` in OpenAI format, or `/v1/messages` in Anthropic format to call models; all models support all formats and streaming chat
5. Check the Usage page to view your model usage details

### Demo

http://120.46.145.3/#/home
