<p align="right">
   <strong>中文</strong> | <a href="./README.en.md">English</a>
</p>
<div align="center">

![start-fire](/unit/img/logo.png)

# Star Fire

MaaS层个人算力服务平台

</div>

## 项目说明

> [!NOTE]  
> 本项目为将闲置算力(GPU)通过MaaS方式在互联网上共享，同时获得互联网上其他用户调用分享的模型API费用收益
> [!IMPORTANT]
> - 本项目仅供个人学习使用，不保证稳定性，且不提供任何技术支持。
> - 使用者必须在遵循 OpenAI 的[使用条款](https://openai.com/policies/terms-of-use)以及**法律法规**的情况下使用，不得用于非法用途。
> - 根据[《生成式人工智能服务管理暂行办法》](http://www.cac.gov.cn/2023-07/13/c_1690898327029107.htm)的要求，请勿对中国地区公众提供一切未经备案的生成式人工智能服务。

## 软件架构
![/unit/img/arch.png](unit/img/arch.png)

## 主要特性

Star-fire提供了丰富的功能:

1. 本地大模型一键接入star-fire云服务，向所有注册用户提供openAI chat、responses和anthropic messages标准的大模型API服务
2. 支持推理引擎、模型自动发现，实时注册，支持代理模式，转发模型服务，支持稳定直连后端，直连后端与贡献者同时路由
3. 支持按模型进行负载均衡，支持stream格式对话
4. 支持用户登录、注册、token管理，贡献者会员，使用者会员等级设置
5. 支持按用户、模型、对话对tokens进行统计计费
6. 支持多模态模型(图生文)\支持embedding模型
7. 支持模型广场，用户可以选择自己喜欢的模型进行使用
8. 支持收益统计，用户可以查看自己分享模型的收益情况
9. 支持用户使用统计，用户可以查看自己使用模型的情况
10. 支持贡献者自定义贡献模型的价格，支持使用者设置模型的价格上限，平台自动最优服务端并提供亲和性和前缀缓存命中智能路由

## TODO
1. 支持更多推理引擎 vllm、llama.cpp、sglang
2. 客户端优化，轻量级和更优化
3. 模型市场优化，计费，限流等
4. 支持多模态和视频流推理（direct模式）
5. 支持服务QoS

## inference支持
目前支持的推理引擎有：
1. ollama
2. proxy(代理模式)

## 使用方法

make install 进行编译安装，完成后，可在build目录下找到server和client下找到可执行文件

### server端

1. go环境运行：go run main.go （默认端口8080）
2. 编译后运行：go build -o server main.go & ./server
3. 使用dockerfile 进行build->run

同一模型有多个 Direct 或 Personal 后端时，可开启[聊天故障转移与会话亲和](docs/USER_GUIDE.md#direct-和-personal-聊天故障转移)。部署类 404 等故障发生时，网关可在同一请求内改选合格后端；已向调用方输出内容或不能安全重放时不会重试。首页的直连数量显示为「健康数 / 已启用总数」。

### user端

1. 使用邮箱注册并登录

#### 分享模型
1. PC客户端模式（目前支持mac和windows，图形客户端，见release）
![img.png](unit/img/pc.png)

   (1) 支持使用用户名密码登录服务端自动注册和发现模型

   (2) 支持自定义模型价格，实时定义

   (3) 支持实时获取收益

   (4) 支持推理引擎的混合运行

   **设置 Ollama 并发与节点连接池**

   在「Ollama (本地)」下勾选「由 StarFire 托管 Ollama」，填写并发请求数（留空为 1）。在「模型配置」中选择已下载的模型并保存，然后点击「启动算力注册」。StarFire 会在 `127.0.0.1:11435` 启动独立的 `ollama serve`，传入 `OLLAMA_NUM_PARALLEL`，自动预热所选对话模型并注册节点。需要提前加载时，可在主列表中选中一行并点击「单独预热」。修改并发数后，先停止注册，再重新启动。

   连接数滑块放在最左端（自动）时，节点连接池跟随托管并发数。手动设置只会调低池大小。例如 Ollama 并发为 4，滑块为 0 或 6 时节点请求 4 个名额，滑块为 2 时请求 2 个。网关再按贡献者会员上限取小值，所有模型的聊天、Responses 和向量请求共用这个池。界面上的「账号连接用量」统计整个账号。实际推理并行度还受模型、上下文和可用内存影响。

   托管默认关闭。使用已有 Ollama 服务时，请在启动该服务的环境中设置 `OLLAMA_NUM_PARALLEL` 并重启服务。在主列表选中要分享的对话模型，点击「加载模型」，已驻留的模型可直接注册。外部 Ollama 和代理模式的连接数滑块为 0 时使用会员默认值。

   只分享 Proxy 模型时，选择「代理模式」，启用后端，在「模型配置」中勾选模型并保存，再点击「启动算力注册」。Ollama 离线也可刷新、注册和转发请求。若还要分享外部 Ollama 的模型，勾选「同时使用外部 Ollama」，并在注册前加载选中的 Ollama 对话模型。切换模式会保留各自的模型选择。

   点击「刷新模型列表」可重新发现模型。两个模式共用窗口底部的「运行日志」，可查看发现数量、预热进度、网关确认、节点转发和收益通知。停止注册会关闭本次托管的 Ollama。桌面与 Go 节点需使用同一版本，才能显示网关确认和转发来源。

   点击主窗口的关闭按钮，选「是」可最小化并保持服务运行。在 Windows 上，可从托盘菜单选择「显示窗口」恢复；如果系统未显示托盘图标，可从任务栏恢复。选「否」会停止服务并退出，「取消」会留在窗口。

2. 命令行模式

   (1) 下载客户端，或本地编译 make client （build/client目录下）

   (2) 在模型广场页面点击注册到Star Fire 获取注册token

   (3) 注册客户端： 

       （windows）starfire.exe -host (host) -token {register token} -config ./config.json
       
       （macos）： starfire -host {host} -token {register token} -config ./config.json 

       （linux）： ./starfire -host {host} -token {register token} -config ./config.json

   (4) 本地使用ollama 运行模型，或使用proxy方式代理第三方模型，客户端会自动将模型信息推送到server端，准备提供服务, 获取实时收益

   (5) 可以在我的收益页面查看自己所有提供模型的收益情况

   **通过配置文件设置每个模型的价格**

   客户端默认读取当前目录下的 `starfire_config.json`，也可用 `-config` 指定路径。除模型价格外，`host`、`token`、`engine` 以及 OpenAI/代理密钥也可写入配置文件，从而减少命令行必填参数（只需 `-config` 即可启动）：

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

   Linux 纯 Go 节点可用 `./starfire -config ./config.json -port 0` 启动，`-port 0` 关闭桌面连接。`model_mode: "proxy"` 默认只连接启用的代理。要同时使用 Ollama，可设置 `"openai_only": false`。`registered_models` 填写代理 `/v1/models` 返回的模型 ID。

   节点只使用配置文件中启用的代理后端。请在 `proxy_backends` 中为每个后端填写 `base_url` 和 `api_key`。

   价格优先级（从高到低）：命令行参数 > 环境变量 > 配置文件。未在 `model_prices` 中配置的模型使用顶层 `ippm/oppm` 或默认价格。

#### 使用模型
1. 在模型广场页面选择模型
2. 在API密钥页面创建获取API密钥 
3. 使用 /v1/models 获取所有模型列表
4. 使用 openai 格式的/v1/chat/completions，/v1/responses 或 anthropic 格式的 /v1/messages 调用模型，所有模型都支持所有格式，支持stream格式对话
5. 可以在我的使用页面查看自己使用模型的情况

### 体验地址
http://120.46.145.3/#/home
