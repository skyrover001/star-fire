# StarFire 收益消息 TCP 协议文档

## 概述

桌面应用自动启动 TCP 监听。算力注册期间，节点在同一连接上向桌面发送收益消息，并接收桌面推送的模型配置。

## 服务器配置

- **IP地址**: `127.0.0.1` (本地回环地址)
- **端口**: `19527`
- **协议**: TCP
- **编码**: UTF-8

## 消息协议

### 协议格式

采用**长度前缀协议**确保完整消息传输:

```
[4字节长度头][消息内容]
```

1. **长度头** (4字节):
   - 使用网络字节序 (Big-Endian)
   - 表示后续消息内容的字节长度，范围为 1 到 1,048,576（含）
   - Python打包: `struct.pack('!I', length)`

2. **消息内容** (N字节):
   - UTF-8编码的字符串
   - 支持JSON或纯文本格式

### 消息格式

#### 方式1: JSON格式 (推荐)

```json
{
  "type": "income",
  "amount": "15.80",
  "currency": "¥"
}
```

**字段说明**:
- `type`: 固定为 "income"
- `amount`: 收益金额 (字符串)
- `currency`: 货币符号 (如: "¥", "CNY", "元")

#### 方式2: 纯文本格式

支持以下格式 (不区分大小写):

```
收益: 15.80 ¥
收益: 25.50 元
income: 42.00 CNY
INCOME: 33.33 CNY
```

### 桌面发往节点的模型配置

`registration_inventory` 消息的 `data` 包含完整的 `models` 和 `proxy_backends` 列表，以及 `engine`、`ollama_host`、`ollama_capacity` 和 `max_connections`。每个模型通过 `model`、`engine`、`ippm`、`oppm` 和 `cippm` 指定名称、来源与价格。保存后取消勾选的模型会从节点撤下，空的模型列表会撤下所有模型。当前节点重新连接桌面时，桌面会重发最新配置。

## 客户端实现示例

### Python 实现

```python
import socket
import struct
import json

def send_income_message(amount, currency="¥"):
    """发送收益消息到TCP服务器"""
    
    # 创建JSON消息
    message = json.dumps({
        "type": "income",
        "amount": str(amount),
        "currency": currency
    }, ensure_ascii=False)
    
    # 编码为UTF-8
    message_bytes = message.encode('utf-8')
    length = len(message_bytes)
    
    # 连接到服务器
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.connect(('127.0.0.1', 19527))
    
    try:
        # 发送长度头 (4字节, 网络字节序)
        header = struct.pack('!I', length)
        sock.sendall(header)
        
        # 发送消息内容
        sock.sendall(message_bytes)
        
        print(f"✓ 已发送收益消息: {amount} {currency}")
    finally:
        sock.close()

# 使用示例
send_income_message(15.80, "¥")
send_income_message(42.00, "CNY")
```

### C/C++ 实现

```cpp
#include <winsock2.h>
#include <ws2tcpip.h>
#include <iostream>
#include <string>

#pragma comment(lib, "ws2_32.lib")

void sendIncomeMessage(double amount, const std::string& currency) {
    WSADATA wsaData;
    WSAStartup(MAKEWORD(2, 2), &wsaData);
    
    // 创建socket
    SOCKET sock = socket(AF_INET, SOCK_STREAM, IPPROTO_TCP);
    
    // 连接到服务器
    sockaddr_in serverAddr;
    serverAddr.sin_family = AF_INET;
    serverAddr.sin_port = htons(19527);
    inet_pton(AF_INET, "127.0.0.1", &serverAddr.sin_addr);
    
    connect(sock, (sockaddr*)&serverAddr, sizeof(serverAddr));
    
    // 构造JSON消息
    std::string message = "{\"type\":\"income\",\"amount\":\"" + 
                         std::to_string(amount) + 
                         "\",\"currency\":\"" + currency + "\"}";
    
    // 发送长度头 (网络字节序)
    uint32_t length = htonl(message.length());
    send(sock, (char*)&length, 4, 0);
    
    // 发送消息内容
    send(sock, message.c_str(), message.length(), 0);
    
    closesocket(sock);
    WSACleanup();
}

// 使用示例
int main() {
    sendIncomeMessage(15.80, "¥");
    return 0;
}
```

### Go 实现

```go
package main

import (
    "encoding/binary"
    "encoding/json"
    "fmt"
    "net"
)

type IncomeMessage struct {
    Type     string `json:"type"`
    Amount   string `json:"amount"`
    Currency string `json:"currency"`
}

func sendIncomeMessage(amount float64, currency string) error {
    // 连接到服务器
    conn, err := net.Dial("tcp", "127.0.0.1:19527")
    if err != nil {
        return err
    }
    defer conn.Close()
    
    // 构造消息
    msg := IncomeMessage{
        Type:     "income",
        Amount:   fmt.Sprintf("%.2f", amount),
        Currency: currency,
    }
    
    // 序列化为JSON
    messageBytes, _ := json.Marshal(msg)
    
    // 发送长度头 (4字节, Big-Endian)
    length := uint32(len(messageBytes))
    binary.Write(conn, binary.BigEndian, length)
    
    // 发送消息内容
    conn.Write(messageBytes)
    
    return nil
}

func main() {
    sendIncomeMessage(15.80, "¥")
}
```

## 应用响应

当应用接收到收益消息时:

1. **Toast通知**: 屏幕右下角弹出滑入式通知，显示收益金额
2. **日志记录**: 在窗口底部的「运行日志」中显示本次及累计收益
3. **累计统计**: 自动累加到总收益计数

## 测试工具

使用提供的测试脚本验证连接:

```bash
python tcp_client_example.py
```

测试前确保:
1. `star_fire.py` 应用正在运行
2. 已在测试配置下启动算力注册，桌面显示“TCP运行中”

## 错误处理

- **连接失败**: 确保TCP服务器已启动
- **消息格式错误**: 检查JSON格式或文本格式是否正确
- **乱码问题**: 确保使用UTF-8编码

## 注意事项

1. **双向通信**: 收益消息无需应答，节点应持续读取桌面端主动推送的配置帧
2. **并发支持**: 支持多个客户端同时连接
3. **连接管理**: 建议使用长连接,避免频繁连接/断开
4. **异常处理**: 客户端应妥善处理网络异常
5. **消息验证**: 发送前验证金额格式的有效性

## 更新日志

- **v1.0** (2024-12): 初始版本
  - 支持JSON和纯文本格式
  - 长度前缀协议
  - Toast通知功能
  - 累计收益统计
