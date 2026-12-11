<p align="right">
   <strong>中文</strong> | <a href="./README.en.md">English</a>
</p>
<div>

![start-fire](/unit/img/logo.png)

# Star Fire

MaaS层个人算力服务平台

下载release的版本。

### server端（linux系统）

1. 安装nginx，将starfire.conf放到nginx conf.d目录下，测试并生效配置
2. 运行starfire

#### 排查 Personal 节点流中断

在网关和节点的原始日志中搜索同一个 `fp=<fingerprint>`。先看每一端的事件顺序。`ts_ms` 是 Unix 毫秒时间戳，跨机器对照时需要考虑时钟偏差。

- 网关的 `response_ws_read_error` 记录读错误、HTTP 请求和控制连接的 context 状态。`progress_frames` 只计刷新流空闲窗口的有效帧。`idle_ms` 是距最后一个有效帧的毫秒数，尚未收到有效帧时为 `-1`。
- 网关的 `response_ws_close` 记录首次主动关连接的原因。`request_ctx_done` 表示 HTTP 请求已取消，`control_ctx_done` 表示节点控制连接已断。如果网关先读到 `1006`，随后记录 `reason=attempt_cleanup` 和 `abort_write`，说明它在读失败后才清理请求。`abort_dispatch` 记录提交给控制通道的结果，`abort_write` 记录实际写入结果，节点的 `abort_received` 确认收到。
- 节点的 `inference_cancel reason=abort_received` 表示由 `ABORT` 触发取消。`reason=response_ws_read_return` 表示响应连接的监听协程先触发取消，具体读错误在对应的 `response_ws_read_return` 事件中。若两端都先观察到读失败，可按 `/response/<fingerprint>` 查反向代理的超时或连接重置记录。

### user端

1. 使用邮箱注册并登录

#### 分享模型
1. PC客户端模式（目前支持mac和windows，图形客户端，见release）
![img.png](unit/img/pc.png)
2. 命令行模式

   (1) 下载客户端，或本地编译 make client （build/client目录下）

   (2) 在模型广场页面点击注册到Star Fire 获取注册token

   (3) 注册客户端： 

       （windows）starfire.exe -host (host) -token {register token} -ippm {input prices per million tokens, default 4.0} -oppm {output prices per million tokens, default 8.0}
       
       （macos）： starfire -host {host} -token {register token} -ippm {input prices per million tokens, default 4.0} -oppm {output prices per million tokens, default 8.0} 

   (4) 本地使用ollama 运行模型，客户端会自动将模型信息推送到server端，准备提供服务 

   (5) 可以在我的收益页面查看自己所有提供模型的收益情况

   **通过配置文件设置每个模型的价格**

   客户端默认读取当前目录下的 `starfire_config.json`，也可用 `-config` 指定路径。除模型价格外，`host`、`token`、`engine` 以及 OpenAI/代理密钥也可写入配置文件，从而减少命令行必填参数（只需 `-config` 即可启动）：

   ```json
   {
     "host": "https://starfire.example.com",
     "token": "your-registration-token",
     "model_mode": "proxy",
     "proxy_backends": [
       { "name": "upstream", "base_url": "https://proxy.example.com/v1", "api_key": "your-proxy-key", "enabled": true }
     ],
     "registered_models": ["DeepSeek-V4", "GLM-5.2"],
     "ippm": "3.8",
     "oppm": "8.3",
     "model_prices": {
       "DeepSeek-V4": { "engine": "openai", "ippm": "2.99", "oppm": "14.99", "cippm": "0.3" },
       "GLM-5.2": { "engine": "openai", "ippm": "3.99", "oppm": "19.99", "cippm": "0.4" }
     }
   }
   ```

   Linux 下可运行 `./starfire -config ./config.json -port 0`。`-port 0` 关闭桌面连接。代理模式默认只连接启用的后端，设置 `"openai_only": false` 可同时使用 Ollama。`registered_models` 填写代理 `/v1/models` 返回的模型 ID。使用文件里的后端列表时，请省略 `-openai-key`、`-openai-url`，并在节点进程的环境中取消 `OPENAI_API_KEY` 和 `OPENAI_API_BASE`，以免切换为单一后端。

   价格优先级（从高到低）：命令行参数 > 环境变量 > 配置文件。未在 `model_prices` 中配置的模型使用顶层 `ippm/oppm` 或默认价格。

#### 使用模型
1. 在模型广场页面选择模型
2. 在API密钥页面创建获取API密钥 
3. 使用 /v1/models 获取所有模型列表
4. 使用 /v1/chat/completions 对话
5. 可以在我的使用页面查看自己使用模型的情况

### 体验地址
http://115.190.26.60/
