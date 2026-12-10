#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
TCP客户端示例 - 用于测试从starfire.exe发送收益消息

使用方法:
1. 启动 star_fire.py 应用
2. 确认界面显示“TCP运行中”，使用测试配置启动算力注册
3. 运行此脚本发送测试消息
"""

import socket
import struct
import json
import time


def send_message(sock, message):
    """发送消息到TCP服务器
    
    协议格式:
    - 4字节: 消息长度 (网络字节序)
    - N字节: UTF-8编码的消息内容
    """
    message_bytes = message.encode('utf-8')
    length = len(message_bytes)
    
    # 发送长度头 (4字节, 网络字节序)
    header = struct.pack('!I', length)
    sock.sendall(header)
    
    # 发送消息内容
    sock.sendall(message_bytes)
    print(f"✓ 已发送: {message}")


def main():
    host = '127.0.0.1'
    port = 19527
    
    print("=" * 60)
    print("StarFire TCP客户端测试工具")
    print("=" * 60)
    print(f"连接到: {host}:{port}")
    
    try:
        # 连接到TCP服务器
        sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        sock.connect((host, port))
        print("✓ 连接成功!\n")
        
        # 测试1: 发送JSON格式的收益消息
        print("测试1: JSON格式收益消息")
        json_message = json.dumps({
            "type": "income",
            "amount": "15.80",
            "currency": "¥"
        }, ensure_ascii=False)
        send_message(sock, json_message)
        time.sleep(2)
        
        # 测试2: 发送Go语言格式的收益消息(新格式)
        print("\n测试2: Go语言格式收益消息")
        go_messages = [
            {
                "amount": 0.0001393,
                "model": "qwen3:1.7b",
                "timestamp": 1764669197,
                "total_income": 0.8676834,
                "usage": {
                    "completion_tokens": 9,
                    "prompt_tokens": 17,
                    "total_tokens": 26
                }
            },
            {
                "amount": 0.0002156,
                "model": "llama3:8b",
                "timestamp": 1764669298,
                "total_income": 0.8679000,
                "usage": {
                    "completion_tokens": 15,
                    "prompt_tokens": 23,
                    "total_tokens": 38
                }
            }
        ]
        
        for msg_data in go_messages:
            go_message = json.dumps(msg_data, ensure_ascii=False)
            send_message(sock, go_message)
            time.sleep(2)
        
        # 测试3: 发送纯文本格式的收益消息
        print("\n测试3: 纯文本格式收益消息")
        text_messages = [
            "收益: 25.50 ¥",
            "income: 42.00 CNY",
            "收益: 18.88 元",
            "INCOME: 33.33 CNY"
        ]
        
        for msg in text_messages:
            send_message(sock, msg)
            time.sleep(1.5)
        
        # 测试4: 发送普通消息 (不会触发收益通知)
        print("\n测试4: 普通消息 (日志会提示已忽略无法识别的消息)")
        send_message(sock, "这是一条普通测试消息")
        time.sleep(1)
        
        print("\n" + "=" * 60)
        print("测试完成! 请检查 star_fire.py 应用中的:")
        print("  1. 弹出的Toast通知")
        print("  2. 窗口底部「运行日志」中的消息")
        print("  3. 累计收益是否正确更新")
        print("=" * 60)
        
        # 保持连接一段时间
        print("\n按 Ctrl+C 断开连接...")
        try:
            while True:
                time.sleep(1)
        except KeyboardInterrupt:
            print("\n正在断开连接...")
        
    except ConnectionRefusedError:
        print("❌ 连接失败! 请确保:")
        print("  1. star_fire.py 应用正在运行")
        print(f"  2. 界面显示‘TCP运行中’，端口 {port} 可用")
    except Exception as e:
        print(f"❌ 错误: {e}")
    finally:
        sock.close()
        print("✓ 连接已关闭")


if __name__ == "__main__":
    main()
