#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""
Ollama 模型管理器
最小依赖的PC客户端程序，用于管理和运行 Ollama 模型
"""

import tkinter as tk
from tkinter import font as tkfont, ttk, messagebox, scrolledtext
import subprocess
import platform
import webbrowser
import threading
import os
import sys
import shutil
import re
import json
from math import isfinite
from copy import deepcopy
from dataclasses import dataclass, replace
from datetime import datetime
from pathlib import Path
from queue import Empty, SimpleQueue
import socket
import struct
from tempfile import TemporaryDirectory
from http.client import HTTPException
import time
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import Request, urlopen

from i18n import I18n, LANGUAGE_NAMES, refresh_widget_texts
from ollama_service import (
    MANAGED_URL, ManagedOllama, OllamaAPI, external_url, local_model_manifests, parse_parallel, pool_target,
)

PROXY_FORMATS = ('openai', 'anthropic', 'responses')
PROXY_FORMAT_ALIASES = {'openai-chat': 'openai', 'openai-responses': 'responses'}
PROXY_MODELS_USER_AGENT = (
    'Mozilla/5.0 (Windows NT 10.0; Win64; x64) '
    'AppleWebKit/537.36 (KHTML, like Gecko) '
    'Chrome/131.0.0.0 Safari/537.36'
)

# 导入音效模块
try:
    import winsound
    SOUND_AVAILABLE = True
except ImportError:
    SOUND_AVAILABLE = False

# 托盘不可用时使用窗口管理器的普通最小化。
try:
    import pystray
    from PIL import Image as PILImage, ImageDraw as PILImageDraw
    TRAY_AVAILABLE = True
except ImportError:
    TRAY_AVAILABLE = False

def validate_url(url, require_path=False):
    """验证URL格式
    必须以 http:// 或 https:// 开头
    支持带路径的URL，如 http://example.com/v1, http://example.com:8080/chat/v1/
    返回: (is_valid, error_message)
    """
    if not url:
        return False, "URL不能为空"
    
    url = url.strip()
    
    if not url.startswith('http://') and not url.startswith('https://'):
        return False, "URL必须以 http:// 或 https:// 开头"
    
    # 提取 host 部分用于验证
    if url.startswith('https://'):
        host_part = url[8:]
    else:
        host_part = url[7:]
    
    # 去掉路径部分，获取 host:port
    if '/' in host_part:
        host_part = host_part.split('/')[0]
    
    # 检查 host 部分是否为空
    if not host_part:
        return False, "URL格式错误，缺少主机名"
    
    # 检查是否包含端口
    if ':' in host_part:
        try:
            port = int(host_part.split(':')[1])
            if port < 1 or port > 65535:
                return False, "端口号必须在 1-65535 之间"
        except ValueError:
            return False, "端口号格式错误"
    
    # 如果需要路径但没有路径
    if require_path and '/' not in url[url.find('://') + 3:]:
        return False, "URL需要包含路径，如 /v1"
    
    return True, ""

def validate_host(host):
    """验证服务器地址格式（简化版，用于服务器地址）
    必须以 http:// 或 https:// 开头
    返回: (is_valid, error_message)
    """
    return validate_url(host, require_path=False)

def get_resource_path(relative_path):
    """获取资源文件的绝对路径（支持打包后）"""
    try:
        # PyInstaller 创建临时文件夹，路径存储在 _MEIPASS
        base_path = sys._MEIPASS
    except Exception:
        # 开发环境下使用当前目录
        base_path = os.path.abspath(".")
    
    return os.path.join(base_path, relative_path)

# Windows 下隐藏控制台窗口的参数
if platform.system() == "Windows":
    SUBPROCESS_FLAGS = subprocess.CREATE_NO_WINDOW
else:
    SUBPROCESS_FLAGS = 0


def play_money_sound():
    """播放收钱音效"""
    if not SOUND_AVAILABLE:
        return
    
    try:
        # 在后台线程播放音效，避免阻塞UI
        def _play():
            try:
                # 使用系统默认的"叮"声
                # 可以替换为自定义wav文件: winsound.PlaySound("money.wav", winsound.SND_FILENAME | winsound.SND_ASYNC)
                winsound.MessageBeep(winsound.MB_ICONASTERISK)
            except:
                pass
        
        threading.Thread(target=_play, daemon=True).start()
    except:
        pass


def calculate_restart_delay(attempt):
    return min(3 * (2 ** min(max(attempt, 0), 5)), 60)


def _tray_icon_registered(icon):
    if sys.platform != 'win32':
        return icon.visible

    import ctypes
    from ctypes import wintypes

    hwnd = getattr(icon, '_hwnd', None)
    if not hwnd:
        return False

    class IconIdentifier(ctypes.Structure):
        _fields_ = [('cbSize', wintypes.DWORD), ('hWnd', wintypes.HWND),
                    ('uID', wintypes.UINT), ('guidItem', ctypes.c_byte * 16)]

    # pystray 0.19 uses uID 0 on its own HWND and ignores NIM_ADD failures.
    identifier = IconIdentifier(ctypes.sizeof(IconIdentifier), hwnd, 0)
    bounds = wintypes.RECT()
    get_rect = ctypes.windll.shell32['Shell_NotifyIconGetRect']
    get_rect.argtypes = [ctypes.POINTER(IconIdentifier), ctypes.POINTER(wintypes.RECT)]
    get_rect.restype = wintypes.LONG
    return (get_rect(ctypes.byref(identifier), ctypes.byref(bounds)) == 0
            and bounds.right > bounds.left and bounds.bottom > bounds.top)


def _proxy_format_list(values, field):
    if not isinstance(values, list) or not values:
        raise ValueError(f'{field}: expected a non-empty list of formats.')
    formats = []
    for value in values:
        fmt = value.strip().lower() if isinstance(value, str) else ''
        fmt = PROXY_FORMAT_ALIASES.get(fmt, fmt)
        if fmt not in PROXY_FORMATS:
            raise ValueError(f'{field}: expected openai, responses or anthropic.')
        if fmt not in formats:
            formats.append(fmt)
    return formats


def proxy_formats(backend):
    values = backend.get('formats', [])
    if values == []:
        legacy = backend.get('format', '')
        values = [legacy if legacy != '' else 'openai']
    return _proxy_format_list(values, 'formats')


def proxy_model_formats(value):
    if not isinstance(value, dict):
        raise ValueError('model_formats: expected a JSON object.')
    overrides = {}
    for model, values in value.items():
        if not isinstance(model, str) or not model or model != model.strip():
            raise ValueError('model_formats: model IDs cannot be empty or have surrounding whitespace.')
        overrides[model] = _proxy_format_list(values, f'model_formats[{model!r}]')
    return overrides


def normalized_proxy_backend(backend):
    formats = proxy_formats(backend)
    result = {**backend, 'format': formats[0], 'formats': formats}
    overrides = proxy_model_formats(result.pop('model_formats', {}))
    if overrides:
        result['model_formats'] = overrides
    return result


def node_engine(config):
    if config['model_mode'] == 'proxy':
        return 'all' if config.get('openai_only') is False else 'openai'
    return config['model_mode']


@dataclass(frozen=True)
class RegistrationSettings:
    executable: str
    config: dict
    endpoint: str | None
    parallel: int

    @property
    def mode(self):
        return self.config['model_mode']

    @property
    def pool(self):
        return pool_target(int(self.config.get('max_connections', 0) or 0), self.parallel)

    @property
    def ollama_models(self):
        return [name for name in self.config['registered_models']
                if model_engine(self.config, name, 'ollama' if self.mode == 'ollama' else '') == 'ollama']

    def command(self, token: str, config_path: Path, port: int):
        command = [self.executable, '-host', self.config['host'], '-token', token,
                   '-config', str(config_path), '-port', str(port),
                   '-engine', node_engine(self.config),
                   '-max-connections', str(self.pool), '-ollama-capacity', str(self.parallel)]
        if self.endpoint is not None:
            command.extend(['-ollama-host', self.endpoint])
        return command


def model_engine(config, name, default=''):
    return (config.get('model_engines', {}).get(name)
            or config.get('model_prices', {}).get(name, {}).get('engine') or default)


def model_price_payload(config):
    data = []
    default_engine = 'ollama' if config['model_mode'] == 'ollama' else 'openai'
    for name in config['registered_models']:
        prices = config.get('model_prices', {}).get(name, {})
        row = {'model': name, 'engine': model_engine(config, name, default_engine)}
        for key, default in (('ippm', '3.8'), ('oppm', '8.3'), ('cippm', '1.0')):
            price = str(prices.get(key, default))
            if not valid_model_price(price):
                raise ValueError(f'{name}: invalid {key} price ({price}).')
            row[key] = price
        data.append(row)
    return data


def valid_model_price(value):
    try:
        price = float(value)
        return isfinite(price) and price >= 0
    except (TypeError, ValueError):
        return False


def tcp_config_message(kind, data):
    return json.dumps({'id': f'{kind}_config', 'type': kind, 'timestamp': int(time.time()), 'data': data},
                      ensure_ascii=False)


# ============ Toast 通知类 ============
class ToastNotification:
    """优雅的Toast通知,用于显示收益等消息"""
    active_toasts = []  # 存储当前活动的toast
    
    def __init__(self, parent, message, title="通知", duration=4000, toast_type="info"):
        self.parent = parent
        self.duration = duration
        
        # 播放收钱音效(仅针对收益类型)
        if toast_type == "money":
            play_money_sound()
        
        # 创建顶层窗口
        self.toast = tk.Toplevel(parent)
        self.toast.overrideredirect(True)  # 无边框
        self.toast.attributes('-topmost', True)  # 置顶
        
        # 设置透明度(Windows)
        try:
            self.toast.attributes('-alpha', 0.95)
        except:
            pass
        
        # 配色方案
        colors = {
            'info': {'bg': '#3b82f6', 'fg': 'white'},
            'success': {'bg': '#10b981', 'fg': 'white'},
            'warning': {'bg': '#f59e0b', 'fg': 'white'},
            'error': {'bg': '#ef4444', 'fg': 'white'},
            'money': {'bg': '#10b981', 'fg': 'white'}  # 收益专用
        }
        
        color = colors.get(toast_type, colors['info'])
        
        # 主容器
        container = tk.Frame(self.toast, bg=color['bg'], padx=20, pady=15)
        container.pack(fill=tk.BOTH, expand=True)
        
        # 标题
        title_label = tk.Label(
            container,
            text=title,
            font=('Microsoft YaHei UI', 10, 'bold'),
            bg=color['bg'],
            fg=color['fg']
        )
        title_label.pack(anchor=tk.W)
        
        # 消息内容
        msg_label = tk.Label(
            container,
            text=message,
            font=('Microsoft YaHei UI', 9),
            bg=color['bg'],
            fg=color['fg'],
            wraplength=300,
            justify=tk.LEFT
        )
        msg_label.pack(anchor=tk.W, pady=(5, 0))
        
        # 更新窗口以获取实际大小
        self.toast.update_idletasks()
        
        # 计算位置(右下角)
        self._position_toast()
        
        # 绑定点击关闭
        container.bind('<Button-1>', lambda e: self.close())
        title_label.bind('<Button-1>', lambda e: self.close())
        msg_label.bind('<Button-1>', lambda e: self.close())
        
        # 添加到活动列表
        ToastNotification.active_toasts.append(self)
        
        # 滑入动画
        self._slide_in()
        
        # 自动关闭
        if duration > 0:
            self.toast.after(duration, self.close)
    
    def _position_toast(self):
        """定位toast到右下角,考虑已有toast的位置"""
        screen_width = self.parent.winfo_screenwidth()
        screen_height = self.parent.winfo_screenheight()
        
        toast_width = self.toast.winfo_width()
        toast_height = self.toast.winfo_height()
        
        # 右下角位置
        x = screen_width - toast_width - 20
        
        # 计算y位置,堆叠在其他toast上方
        y_offset = 20
        for toast in ToastNotification.active_toasts:
            if toast != self and toast.toast.winfo_exists():
                y_offset += toast.toast.winfo_height() + 10
        
        y = screen_height - toast_height - y_offset
        
        # 初始位置(屏幕外)
        self.start_x = screen_width
        self.end_x = x
        self.y = y
        
        self.toast.geometry(f'+{self.start_x}+{self.y}')
    
    def _slide_in(self):
        """滑入动画"""
        current_x = int(self.toast.winfo_x())
        if current_x > self.end_x:
            step = max(10, (current_x - self.end_x) // 10)
            new_x = current_x - step
            self.toast.geometry(f'+{new_x}+{self.y}')
            self.toast.after(10, self._slide_in)
        else:
            self.toast.geometry(f'+{self.end_x}+{self.y}')
    
    def _slide_out(self, callback):
        """滑出动画"""
        current_x = int(self.toast.winfo_x())
        screen_width = self.parent.winfo_screenwidth()
        if current_x < screen_width:
            step = max(10, (screen_width - current_x) // 10)
            new_x = current_x + step
            self.toast.geometry(f'+{new_x}+{self.y}')
            self.toast.after(10, lambda: self._slide_out(callback))
        else:
            callback()
    
    def close(self):
        """关闭toast"""
        if self in ToastNotification.active_toasts:
            ToastNotification.active_toasts.remove(self)
        
        def destroy():
            if self.toast.winfo_exists():
                self.toast.destroy()
        
        self._slide_out(destroy)


# ============ 收益消息解析函数 ============
def parse_income_message(line):
    match = re.fullmatch(r'(?:收益|获得|赚取|income|earned|profit)[:：\s]*([0-9]+(?:\.[0-9]+)?)\s*(?:CNY|USD|¥|\$|元)',
                         line.strip(), re.IGNORECASE)
    if match:
        return True, match[1], '¥'
    return False, None, None


_GO_TIMESTAMP = re.compile(r'^\d{4}/\d{2}/\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)? ')
_NODE_MESSAGES = {
    'sent': ('节点已向网关发送注册信息，等待确认。', 'Registration sent to the gateway. Waiting for confirmation.', 'blue'),
    'online': ('网关已确认节点在线。', 'Gateway confirmed the node is online.', 'green'),
    'disconnected': ('网关连接已断开，节点将重连。', 'Gateway disconnected. The node will reconnect.', 'orange'),
    'register_error': ('连接或注册失败，节点将重试。请检查网关地址和网络。', 'Connection or registration failed. Check the gateway address and network. The node will retry.', 'red'),
    'token_error': ('网关拒绝了注册凭证。', 'The gateway rejected the registration credential.', 'red'),
    'chat': ('节点收到对话请求。', 'Node received a chat request.', None),
    'embedding': ('节点收到向量请求。', 'Node received an embedding request.', None),
    'response_error': ('无法建立到网关的响应 WebSocket 连接，请检查网络和反向代理。', 'Could not open the response WebSocket to the gateway. Check the network and reverse proxy.', 'red'),
    'upstream_http': ('上游服务返回 HTTP {status}。', 'Upstream service returned HTTP {status}.', 'red'),
    'upstream_connection_error': ('无法连接上游服务。', 'Could not connect to the upstream service.', 'red'),
    'upstream_error': ('上游服务报错或响应无效。', 'Upstream service reported an error or returned an invalid response.', 'red'),
    'request_timeout': ('推理请求超时。', 'Inference request timed out.', 'red'),
    'request_cancelled': ('推理请求已取消。', 'Inference request was cancelled.', 'orange'),
    'stream_incomplete': ('上游响应流提前结束。', 'Upstream response stream ended early.', 'red'),
    'stream_error': ('无法读取或解析上游响应流。', 'Could not read or decode the upstream response stream.', 'red'),
    'request_error': ('节点处理请求失败。', 'Node could not process the request.', 'red'),
    'read_error': ('读取节点日志失败。', 'Could not read node output.', 'red'),
    'config_error': ('节点未能更新代理或模型配置，请检查配置后重新注册。',
                     'The node could not update proxy or model settings. Check the configuration and register again.', 'red'),
}

_INFERENCE_ERRORS = {
    'context deadline exceeded': 'request_timeout',
    'context canceled': 'request_cancelled',
    'upstream request failed': 'upstream_connection_error',
    'upstream failed': 'upstream_error',
    'read upstream response failed': 'upstream_error',
    'invalid upstream response': 'upstream_error',
    'invalid upstream JSON response': 'upstream_error',
    'upstream stream: unexpected EOF': 'stream_incomplete',
    'read chat stream: unexpected EOF': 'stream_incomplete',
    'expected an upstream event stream': 'stream_error',
    'read upstream stream failed': 'stream_error',
    'invalid upstream event': 'stream_error',
    'invalid terminal response': 'stream_error',
    'read chat stream failed': 'stream_error',
    'decode chat stream failed': 'stream_error',
    'invalid chat usage': 'stream_error',
}


def node_log_event(line):
    # Only project known events. Debug traces, URLs and upstream errors can contain request data.
    text = _GO_TIMESTAMP.sub('', line, count=1)
    if text.startswith(('apply proxy backends error:', 'unmarshal proxy backends error:', 'init proxy backend ',
                        'refresh selected models error:', '❌ Push model update error:')):
        return 'config_error', ''
    if text == 'client register success':
        return 'sent', ''
    if text == 'gateway registration confirmed by heartbeat':
        return 'online', ''
    if match := re.fullmatch(r'node dispatch: (ollama|openai|anthropic|responses) (chat|embedding)', text):
        return 'dispatch', match[1]
    if match := re.fullmatch(r'handle inference error: (?:ts_ms=[0-9]+ side=node fp=\S+ )?event=inference_error err="(.*)"', text):
        # Only the node-authored summary precedes any joined write error or upstream details.
        summary = match[1].partition(r'\n')[0].partition(',')[0]
        if status := re.match(r'API error: status=([1-5][0-9]{2})(?: |$)', summary):
            return 'upstream_http', status[1]
        return _INFERENCE_ERRORS.get(summary, 'request_error'), ''
    for prefix, event in (('连接断开，', 'disconnected'), ('创建客户端失败:', 'register_error'),
                          ('注册客户端失败:', 'register_error'), ('注册码错误，', 'token_error'),
                          ('recieve chat message request:', 'chat'), ('recieve embedding request:', 'embedding'),
                          ('handle inference ', 'request_error'), ('open response connection for ', 'response_error')):
        if text.startswith(prefix):
            return event, ''
    parsed, amount, _ = parse_income_message(text)
    return ('income', amount) if parsed else None


def discovery_error(error):
    if isinstance(error, HTTPError):
        error.close()
        return f'HTTP {error.code}'
    if isinstance(error, (OSError, HTTPException)):
        return '无法连接或读取服务，请检查地址和网络。'
    return '模型服务返回了无效的模型列表。'


def calculate_income_record(item):
    """Calculate one usage record's income across Go JSON naming variants."""
    def value(*keys, default=0):
        for key in keys:
            if key in item and item[key] is not None:
                return item[key]
        return default

    ippm = float(value('ippm', 'IPPM', 'ip_pm'))
    oppm = float(value('oppm', 'OPPM'))
    cippm = float(value('cippm', 'CIPPM'))
    input_tokens = int(value('input_tokens', 'InputTokens'))
    output_tokens = int(value('output_tokens', 'OutputTokens'))
    cached_tokens = min(input_tokens, int(value('cached_tokens', 'CachedTokens')))
    return ((input_tokens - cached_tokens) * ippm + cached_tokens * cippm + output_tokens * oppm) / 1_000_000


# ============ TCP服务器类 ============
class IncomeTCPServer:
    """TCP服务器,接收starfire.exe发送的收益消息"""
    
    def __init__(self, host='127.0.0.1', port=19527, callback=None):
        self.host = host
        self.port = port
        self.callback = callback  # 收到消息时的回调函数
        self.server_socket = None
        self.running = False
        self.server_thread = None
        self.clients = []  # 存储已连接的客户端套接字
        self.clients_lock = threading.Lock()  # 客户端列表锁
        self.session = None
        
    def start(self):
        """启动TCP服务器"""
        if self.running:
            return False, "服务器已在运行中"
        
        try:
            self.server_socket = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
            if os.name == 'nt':
                self.server_socket.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
            else:
                self.server_socket.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            self.server_socket.bind((self.host, self.port))
            self.port = self.server_socket.getsockname()[1]
            self.server_socket.listen(5)
            self.running = True
            
            # 在后台线程中运行服务器
            self.server_thread = threading.Thread(target=self._run_server, daemon=True)
            self.server_thread.start()
            
            return True, f"TCP服务器已启动: {self.host}:{self.port}"
        except Exception as e:
            if self.server_socket is not None:
                self.server_socket.close()
                self.server_socket = None
            return False, f"启动失败: {str(e)}"
    
    def _run_server(self):
        """服务器主循环"""
        while self.running:
            try:
                # 设置超时,避免阻塞
                self.server_socket.settimeout(1.0)
                try:
                    client_socket, client_address = self.server_socket.accept()
                    # 在新线程中处理客户端连接
                    threading.Thread(
                        target=self._handle_client,
                        args=(client_socket, client_address, self.session),
                        daemon=True
                    ).start()
                except socket.timeout:
                    continue
            except Exception as e:
                if self.running:
                    if self.callback:
                        self.callback(self.session, 'error', f"服务器错误: {e}")
                break
    
    def _handle_client(self, client_socket, client_address, session):
        """处理客户端连接"""
        client_socket.settimeout(2)
        # 添加到客户端列表
        with self.clients_lock:
            if session is None or session != self.session:
                client_socket.close()
                return
            self.clients.append(client_socket)
        
        try:
            if self.callback:
                self.callback(session, 'connect', f"客户端连接: {client_address}")
            
            while self.running:
                # 接收数据长度(4字节)
                length_data = bytearray()
                while len(length_data) < 4:
                    try:
                        chunk = client_socket.recv(4 - len(length_data))
                    except socket.timeout:
                        if length_data:
                            raise
                        continue
                    if not chunk:
                        break
                    length_data.extend(chunk)
                if len(length_data) != 4:
                    break
                
                # 解析长度
                message_length = struct.unpack('!I', length_data)[0]
                if not 0 < message_length <= 1024 * 1024:
                    raise ValueError('Invalid desktop TCP frame length')
                
                # 接收完整消息
                message_data = b''
                while len(message_data) < message_length:
                    chunk = client_socket.recv(message_length - len(message_data))
                    if not chunk:
                        break
                    message_data += chunk
                
                if len(message_data) == message_length:
                    # 解码消息
                    try:
                        message = message_data.decode('utf-8')
                        # 回调处理消息
                        if self.callback:
                            self.callback(session, 'message', message)
                    except Exception as e:
                        if self.callback:
                            self.callback(session, 'error', f"解码消息失败: {e}")
        
        except Exception as e:
            if self.callback:
                self.callback(session, 'error', f"处理客户端错误: {e}")
        finally:
            # 从客户端列表移除
            with self.clients_lock:
                if client_socket in self.clients:
                    self.clients.remove(client_socket)
            
            client_socket.close()
            if self.callback:
                self.callback(session, 'disconnect', f"客户端断开: {client_address}")

    def set_session(self, session):
        with self.clients_lock:
            self.session = session
            for client in self.clients:
                try:
                    client.shutdown(socket.SHUT_RDWR)
                except OSError:
                    pass  # The peer may already have disconnected.
                client.close()
            self.clients.clear()
    
    def stop(self):
        """停止TCP服务器"""
        self.running = False
        
        self.set_session(None)
        
        if self.server_socket:
            try:
                self.server_socket.close()
            except:
                pass
        return True, "TCP服务器已停止"

    def send_to_all_clients(self, message, session):
        body = message.encode('utf-8')
        if not 0 < len(body) <= 1024 * 1024:
            if self.callback:
                self.callback(session, 'error', 'Desktop configuration exceeds the TCP frame limit.')
            return 0
        frame = struct.pack('!I', len(body)) + body
        errors = []
        sent = 0
        with self.clients_lock:
            if session is None or session != self.session:
                return 0
            for client in self.clients[:]:
                try:
                    client.sendall(frame)
                    sent += 1
                except OSError as error:
                    self.clients.remove(client)
                    client.close()
                    errors.append(error)
        if self.callback:
            for error in errors:
                self.callback(session, 'error', f"发送消息失败: {error}")
        return sent


# ============ 添加启动画面 ============
class SplashScreen:
    """启动画面，在主程序加载时显示"""
    def __init__(self):
        self.i18n = I18n()
        self.root = tk.Tk()
        self.root.overrideredirect(True)
        
        # 设置启动画面图标
        try:
            icon_path = get_resource_path("icon.ico")
            if os.path.exists(icon_path):
                self.root.iconbitmap(icon_path)
        except:
            pass
        
        width = 400
        height = 300
        screen_width = self.root.winfo_screenwidth()
        screen_height = self.root.winfo_screenheight()
        x = (screen_width - width) // 2
        y = (screen_height - height) // 2
        self.root.geometry(f'{width}x{height}+{x}+{y}')
        
        self.root.configure(bg='#2C3E50')
        
        main_frame = tk.Frame(self.root, bg='#2C3E50')
        main_frame.pack(expand=True, fill='both', padx=20, pady=20)
        
        title_label = tk.Label(
            main_frame,
            text="StarFire MaaS",
            font=('Arial', 24, 'bold'),
            bg='#2C3E50',
            fg='#ECF0F1'
        )
        title_label.pack(pady=(20, 10))
        
        subtitle_label = tk.Label(
            main_frame,
            text="Compute Sharing App",
            font=('Arial', 12),
            bg='#2C3E50',
            fg='#BDC3C7'
        )
        subtitle_label.pack(pady=(0, 30))
        
        self.progress = ttk.Progressbar(
            main_frame,
            mode='indeterminate',
            length=300
        )
        self.progress.pack(pady=20)
        self.progress.start(10)
        
        self.status_label = tk.Label(
            main_frame,
            text="Starting...",
            font=('Arial', 10),
            bg='#2C3E50',
            fg='#95A5A6'
        )
        self.status_label.pack(pady=10)
        
        version_label = tk.Label(
            main_frame,
            text="v1.0.0",
            font=('Arial', 8),
            bg='#2C3E50',
            fg='#7F8C8D'
        )
        version_label.pack(side='bottom', pady=10)
        
        self.root.update()
    
    def update_status(self, text):
        self.status_label.config(text=text)
        self.root.update()
    
    def close(self):
        self.progress.stop()
        self.root.destroy()


class StarFireAPP:
    def __init__(self, root):
        self.root = root
        self.config_file = "starfire_config.json"
        self.load_config()
        self.i18n = I18n(self.config.get('language'))
        self.config['language'] = self.i18n.language

        self.root.title(self.i18n.translate_source("StarFire MaaS 算力分享APP"))
        height = min(900, self.root.winfo_screenheight() - 64)
        self.root.geometry(f'1000x{height}')
        self.root.resizable(True, True)
        
        # 设置窗口关闭事件
        self.root.protocol("WM_DELETE_WINDOW", self.on_closing)
        
        # 设置窗口图标
        try:
            icon_path = get_resource_path("icon.ico")
            if os.path.exists(icon_path):
                self.root.iconbitmap(icon_path)
        except Exception as e:
            print(f"设置图标失败: {e}")
        
        self.running_models = set()
        self.starfire_process = None
        self._owned_ollama: ManagedOllama | None = None
        self._watched_ollama: ManagedOllama | None = None
        self._applied: RegistrationSettings | None = None
        self._runtime_config: TemporaryDirectory[str] | None = None
        self._service_cancel: threading.Event | None = None
        self._service_action = ''
        self._closed = False
        self._process_generation = 0
        self._gateway_online = False
        self._inventory_revision = 0
        self._price_request = None
        self._residency_probe = None
        self._ui_events = SimpleQueue()
        self._membership_cap = None
        self._membership_scope = None
        self._membership_request = None
        self._login_request = None
        self.starfire_running = False
        self.user_stopped = True
        self.restart_attempt = 0
        self._fast_token_retry_used = False
        self.restart_after_id = None
        self.starfire_started_at = None
        self.total_income = 0.0  # 累计收益
        self._node_messages = {}
        self.tray_icon = None  # 系统托盘图标
        self._tray_ready = threading.Event()
        self.quitting = False  # 标记是否真正退出（区分最小化到托盘）
        
        # 创建TCP服务器并自动启动
        self.tcp_server = IncomeTCPServer(
            host='127.0.0.1',
            port=19527,
            callback=self._on_tcp_event,
        )
        # 自动启动TCP服务器
        success, msg = self.tcp_server.start()
        if not success:
            print(f"TCP服务器启动失败: {msg}")
        
        self.model_categories = {
            'embedding': ['embed', 'nomic-embed', 'mxbai-embed', 'bge-', 'gte-'],
            'reranker': ['rerank', 'bge-reranker'],
            'vision': ['llava', 'bakllava', 'vision', 'moondream', 'clip'],
            'code': ['codellama', 'starcoder', 'codegemma', 'deepseek-coder', 'qwen-coder'],
            'chat': []
        }
        
        # 初始化模型价格窗口引用
        self.model_price_window = None
        self.model_price_tree = None
        self._model_price_rows = []
        
        self.create_widgets()
        self.refresh_translations()
        if not success:
            self.starfire_log(self._text('桌面 TCP 服务启动失败，请检查端口 19527。', 'Desktop TCP failed to start. Check port 19527.'), 'red')
        self.root.after(25, self._drain_ui_events)
        self.on_mode_change()
        self.check_running_models()
        # 独立定时刷新会员/连接池信息（不依赖模型模式）
        self.start_membership_refresh()
        # 初始化系统托盘（启动后即驻留，关闭窗口时最小化到托盘）
        self.setup_tray_icon()

    @staticmethod
    def _account_key(config):
        return str(config.get('host', '')).strip().rstrip('/'), str(config.get('username', '')).strip()

    def _form_account(self):
        return self._account_key({'host': self.host_entry.get(), 'username': self.username_entry.get()})

    def _post_ui(self, callback, *args):
        self._ui_events.put((callback, args))

    def _drain_ui_events(self):
        for _ in range(128):
            try:
                callback, args = self._ui_events.get_nowait()
            except Empty:
                break
            try:
                callback(*args)
            except Exception as error:
                self.starfire_log(f"界面事件处理失败: {error}", "red")
            if self._closed:
                return
        self.root.after(25, self._drain_ui_events)

    def _on_tcp_event(self, generation, kind, content):
        self._post_ui(self._apply_tcp_event, generation, kind, content)

    def _apply_tcp_event(self, generation, kind, content):
        if generation is None or generation != self._process_generation or generation != self.tcp_server.session:
            if generation is None and kind == 'error':
                self.handle_tcp_message(kind, content)
            return
        if kind == 'connect':
            self.starfire_log(self._text('节点已连接桌面 TCP。', 'Node connected to desktop TCP.'), 'blue')
            for message in self._node_messages.values():
                self.tcp_server.send_to_all_clients(message, generation)
            return
        self.handle_tcp_message(kind, content)

    def load_config(self):
        self.config = {
            'host': 'http://111.228.58.164',
            'username': '',
            'password': '',
            'jwt_token': '',  # JWT token
            'ippm': '3.8',   # 默认输入价格 3.8 元 / 百万 tokens
            'oppm': '8.3',   # 默认输出价格 8.3 元 / 百万 tokens
            'model_mode': 'ollama',  # ollama, proxy, llamacpp
            'proxy_base_url': 'http://localhost:8000/v1',
            'proxy_api_key': '',
            'proxy_backends': [],
            'openai_only': True,  # Proxy also uses external Ollama only when explicitly enabled.
            'ollama_managed': False,
            'ollama_num_parallel': '1',
            'model_prices': {},  # 每个模型的价格配置 {model_name: {ippm: xx, oppm: xx, cippm: xx}}
            'model_engines': {},
            'registered_models': [],  # 用户明确选择注册的模型，默认不注册任何模型
            'max_connections': 0,  # 自定义连接数上限（0 = 使用会员默认），滑块配置
            'language': None
        }
        
        saved_config = {}
        try:
            if os.path.exists(self.config_file):
                with open(self.config_file, 'r', encoding='utf-8') as f:
                    loaded = json.load(f)
                    if isinstance(loaded, dict):
                        saved_config = loaded
                        self.config.update(saved_config)
        except (OSError, ValueError) as error:
            print(f"读取配置失败: {error}")

        if ('proxy_backends' not in saved_config and saved_config.get('proxy_base_url')
                and saved_config.get('proxy_api_key')):
            self.config['proxy_backends'] = [{
                'name': 'default',
                'base_url': self.config.get('proxy_base_url', ''),
                'api_key': self.config.get('proxy_api_key', ''),
                'enabled': True,
            }]
        elif isinstance(self.config.get('proxy_backends'), list) and self.config['proxy_backends'] and isinstance(self.config['proxy_backends'][0], dict):
            first = self.config['proxy_backends'][0]
            self.config['proxy_base_url'] = first.get('base_url', self.config['proxy_base_url'])
            self.config['proxy_api_key'] = first.get('api_key', self.config['proxy_api_key'])

        for index, backend in enumerate(self.config.get('proxy_backends') or []):
            if isinstance(backend, dict):
                try:
                    self.config['proxy_backends'][index] = normalized_proxy_backend(backend)
                except ValueError:
                    # Keep malformed hand-edited fields intact for repair, never fall back to defaults.
                    pass

        if self.config.get('model_mode') == 'vllm':
            self.config['model_mode'] = 'ollama'
        if not self.config.get('ollama_num_parallel'):
            self.config['ollama_num_parallel'] = '1'
        try:
            self.config['max_connections'] = max(0, int(self.config.get('max_connections') or 0))
        except (TypeError, ValueError):
            self.config['max_connections'] = 0
        if self.config.get('jwt_token') and 'jwt_identity' not in self.config:
            self.config['jwt_identity'] = list(self._account_key(self.config))
        self.config.pop('token', None)  # Go uses a separate runtime config for join tokens.
        
        # 备份原始配置,用于检测修改
        self.original_config = self.config.copy()
    
    def save_config(self, backup=True):
        try:
            if backup:
                # 手动保存时才备份到历史目录
                history_dir = "config_history"
                if not os.path.exists(history_dir):
                    os.makedirs(history_dir)
                
                timestamp = datetime.now().strftime("%Y%m%d_%H%M%S")
                history_file = os.path.join(history_dir, f"starfire_config_{timestamp}.json")
                
                # 如果配置文件已存在,先备份
                if os.path.exists(self.config_file):
                    try:
                        with open(self.config_file, 'r', encoding='utf-8') as f:
                            old_config = json.load(f)
                        with open(history_file, 'w', encoding='utf-8') as f:
                            json.dump(old_config, f, indent=2, ensure_ascii=False)
                    except:
                        pass
            
            # 保存新配置
            with open(self.config_file, 'w', encoding='utf-8') as f:
                json.dump(self.config, f, indent=2, ensure_ascii=False)
            
            # 更新原始配置备份
            self.original_config = self.config.copy()
            return True
        except Exception as e:
            self.starfire_log(f"保存配置失败: {e}", "red")
            if backup:
                self._message('showerror', '保存失败', 'Save Failed', '无法写入配置文件。', 'Could not write the configuration file.')
            return False
    
    def auto_save_config(self, field_name):
        """自动检测配置修改并保存"""
        # 获取当前输入框的值 - 移除了 ippm 和 oppm，它们现在在模型价格设置中
        current_values = {
            'host': self.host_entry.get().strip(),
            'username': self.username_entry.get().strip(),
            'password': self.password_entry.get().strip(),
            'proxy_base_url': self.proxy_base_url_entry.get().strip(),
            'proxy_api_key': self.proxy_api_key_entry.get().strip(),
            'ollama_num_parallel': self.ollama_num_parallel_entry.get().strip() or '1'
        }
        
        # 检查是否有修改
        if field_name in current_values and current_values[field_name] != self.original_config.get(field_name, ''):
            # 更新配置
            self.config[field_name] = current_values[field_name]
            # 保存到文件
            self.save_config(backup=False)
            self.starfire_log(f"✓ 配置已自动保存: {field_name}", "green")
            if field_name in ('host', 'username'):
                self._update_login_status()
                self.fetch_membership_data()
            if field_name == 'ollama_num_parallel':
                self._update_pool_status()
    
    def get_model_category(self, model_name):
        model_lower = model_name.lower()
        for category, keywords in self.model_categories.items():
            for keyword in keywords:
                if keyword in model_lower:
                    return category
        return 'chat'
    
    def get_category_icon(self, category):
        icons = {
            'embedding': '📊',
            'reranker': '🔍',
            'vision': '👁️',
            'code': '💻',
            'chat': '💬'
        }
        return icons.get(category, '💬')
    
    def get_category_name(self, category):
        names = {
            'embedding': 'Embedding',
            'reranker': 'Reranker',
            'vision': '多模态',
            'code': '代码',
            'chat': '对话'
        }
        return names.get(category, '对话')
    
    def on_mode_change(self):
        mode = self.model_mode_var.get()
        if self.model_price_tree is not None:
            self._clear_model_price_rows()
        if mode != self.original_config.get('model_mode', 'ollama'):
            self.config['model_mode'] = mode
            self.save_config(backup=False)

        self.proxy_config_frame.pack_forget()
        self.ollama_config_frame.pack_forget()
        if mode == 'proxy':
            self.proxy_config_frame.pack(fill=tk.X, pady=(10, 0))
        elif mode == 'ollama':
            self.ollama_config_frame.pack(fill=tk.X, pady=(10, 0))
        self._size_proxy_panel(self.root.winfo_height())
        if rows := self.model_tree.get_children():
            self.model_tree.delete(*rows)
        self.running_models.clear()
        self.update_running_label()
        self.load_models(refresh_prices=True)
        self._probe_residency()
        self._update_service_controls()

    def _toggle_managed(self):
        self.config['ollama_managed'] = self.ollama_managed_var.get()
        self.save_config(backup=False)
        self.on_mode_change()

    def _toggle_proxy_ollama(self):
        self.config['openai_only'] = not self.proxy_include_ollama_var.get()
        self.save_config(backup=False)
        self.on_mode_change()

    def _proxy_backend_rows(self, enabled_only=False, config=None):
        config = self.config if config is None else config
        backends = []
        for index, item in enumerate(config.get('proxy_backends') or []):
            if not isinstance(item, dict):
                continue
            backend = {
                **item,
                'name': str(item.get('name') or f'backend-{index + 1}').strip(),
                'base_url': str(item.get('base_url', '')).strip(),
                'api_key': str(item.get('api_key', '')).strip(),
                'enabled': bool(item.get('enabled', True)),
            }
            if not enabled_only or (backend['enabled'] and backend['base_url'] and backend['api_key']):
                backends.append(backend)
        return backends

    def get_proxy_backends(self, enabled_only=False, config=None):
        backends = []
        for backend in self._proxy_backend_rows(enabled_only, config):
            try:
                backends.append(normalized_proxy_backend(backend))
            except ValueError as error:
                raise ValueError(f"{backend['name']}: {error}") from error
        return backends

    def _size_proxy_panel(self, height):
        if height <= 1:
            return
        # Keep the model list accessible on short displays before shrinking the backend list.
        proxy = self.model_mode_var.get() == 'proxy'
        log_rows = max(3, min(9, 4 + (height - 800) // 20)) if proxy else 9
        backend_rows = max(3, min(6, 6 + (height - 800) // 20))
        if int(self.log_text['height']) != log_rows:
            self.log_text.configure(height=log_rows)
        if int(self.proxy_backend_tree['height']) != backend_rows:
            self.proxy_backend_tree.configure(height=backend_rows)

    def _create_proxy_backend_tree(self, parent):
        frame = ttk.Frame(parent)
        frame.pack(fill=tk.X, pady=(3, 0))
        frame.columnconfigure(0, weight=1)
        tree = self.proxy_backend_tree = ttk.Treeview(
            frame, columns=('name', 'url', 'formats'), height=6, selectmode='extended')
        tree.column('#0', width=100, stretch=False)
        tree.column('name', width=85)
        tree.column('url', width=125)
        tree.column('formats', width=110)
        tree.grid(row=0, column=0, sticky='nsew')
        vertical = ttk.Scrollbar(frame, orient=tk.VERTICAL, command=tree.yview)
        horizontal = ttk.Scrollbar(frame, orient=tk.HORIZONTAL, command=tree.xview)
        vertical.grid(row=0, column=1, sticky='ns')
        horizontal.grid(row=1, column=0, sticky='ew')
        tree.configure(yscrollcommand=vertical.set, xscrollcommand=horizontal.set)

        # Tk 8.6 only supports images in the tree column. Keep the dot visible during selection.
        self._proxy_status_icons = {}
        for tag, color in (('enabled', '#16A34A'), ('disabled', '#DC2626')):
            dot = tk.PhotoImage(master=tree, width=15, height=10)
            for y, inset in enumerate((3, 2, 1, 0, 0, 0, 0, 1, 2, 3)):
                dot.put(color, to=(inset, y, 10 - inset, y + 1))
            self._proxy_status_icons[tag] = dot
            tree.tag_configure(tag, image=dot)
        tree.bind('<<TreeviewSelect>>', self.on_proxy_backend_select)
        self._remember_proxy_editor(None)
        self.refresh_proxy_backend_tree()
        if tree.get_children():
            tree.selection_set('0')
            self.on_proxy_backend_select()

    def refresh_proxy_backend_tree(self):
        if not hasattr(self, 'proxy_backend_tree'):
            return
        tree = self.proxy_backend_tree
        for item in tree.get_children():
            tree.delete(item)
        rows = self._proxy_backend_rows()
        for index, backend in enumerate(rows):
            status = self._text('启用', 'Enabled') if backend['enabled'] else self._text('停用', 'Disabled')
            tag = 'enabled' if backend['enabled'] else 'disabled'
            try:
                formats = ', '.join(normalized_proxy_backend(backend)['formats'])
            except ValueError:
                formats = self._text('格式无效，请编辑', 'Invalid formats – edit')
            tree.insert('', tk.END, iid=str(index), text=status, tags=(tag,),
                        values=(backend['name'], backend['base_url'], formats))
        self._fit_proxy_backend_columns(rows)

    def _fit_proxy_backend_columns(self, rows):
        tree = self.proxy_backend_tree
        measure = tkfont.nametofont('TkDefaultFont', root=tree).measure
        tree.column('#0', width=max(100, measure(self._text('停用', 'Disabled')) + 42))
        for col, key, minimum in (('name', 'name', 85), ('url', 'base_url', 125)):
            longest = max((measure(row[key]) for row in rows), default=0)
            tree.column(col, minwidth=max(minimum, longest + 16))
        tree.column('formats', minwidth=measure(', '.join(PROXY_FORMATS)) + 20)

    def _sync_proxy_formats(self):
        primary = self.proxy_primary_var.get()
        order = [primary, *self.proxy_primary_combo['values'], *PROXY_FORMATS]
        formats = [fmt for fmt in dict.fromkeys(order) if fmt and self.proxy_format_vars[fmt].get()]
        self.proxy_primary_combo['values'] = formats
        self.proxy_primary_var.set(formats[0] if formats else '')
        return formats

    def on_proxy_backend_select(self, event=None):
        selection = self.proxy_backend_tree.selection()
        if not selection:
            return
        index = int(selection[0])
        backends = self._proxy_backend_rows()
        if index >= len(backends):
            return
        backend = backends[index]
        for entry, value in (
            (self.proxy_name_entry, backend['name']),
            (self.proxy_base_url_entry, backend['base_url']),
            (self.proxy_api_key_entry, backend['api_key']),
        ):
            entry.delete(0, tk.END)
            entry.insert(0, value)
        self.proxy_enabled_var.set(backend['enabled'])
        try:
            formats = proxy_formats(backend)
        except ValueError:
            formats = []
        self.proxy_primary_combo['values'] = formats
        self.proxy_primary_var.set(formats[0] if formats else '')
        for fmt, var in self.proxy_format_vars.items():
            var.set(fmt in formats)
        self._show_proxy_model_formats(backend)
        self._remember_proxy_editor(index)

    def _proxy_editor_values(self):
        return {
            'name': self.proxy_name_entry.get().strip(),
            'base_url': self.proxy_base_url_entry.get().strip(),
            'api_key': self.proxy_api_key_entry.get().strip(),
            'enabled': self.proxy_enabled_var.get(),
            'formats': tuple(fmt for fmt, var in self.proxy_format_vars.items() if var.get()),
            'primary': self.proxy_primary_var.get(),
            'model_formats': self.proxy_model_formats_var.get().strip(),
        }

    def _remember_proxy_editor(self, index):
        self._proxy_edit_index = index
        self._proxy_edit_original = self._proxy_editor_values()

    def _pending_proxy_edit(self):
        return self.config['model_mode'] == 'proxy' and self._proxy_editor_values() != self._proxy_edit_original

    def _show_proxy_model_formats(self, backend):
        text = json.dumps(backend['model_formats'], ensure_ascii=False) if 'model_formats' in backend else ''
        self.proxy_model_formats_var.set(text)

    def edit_proxy_model_formats(self):
        defaults = self._sync_proxy_formats()
        if not defaults:
            self._message('showwarning', '配置不完整', 'Incomplete Configuration',
                          '请至少选择一种 API 格式。', 'Select at least one API format.')
            return
        try:
            overrides = proxy_model_formats(json.loads(self.proxy_model_formats_var.get() or '{}'))
        except ValueError as error:
            self._message('showwarning', '模型格式无效', 'Invalid Model Formats',
                          '请先修正配置文件或清空模型格式。\n{error}',
                          'Fix the configuration file or clear model formats first.\n{error}', error=error)
            return

        text = self._text
        dialog = tk.Toplevel(self.root)
        dialog.title(text('按模型设置 API 格式', 'API formats by model'))
        dialog.transient(self.root)
        dialog.geometry('760x440')
        dialog.minsize(630, 300)
        dialog.grab_set()
        dialog.bind('<Escape>', lambda _: dialog.destroy())
        bar = ttk.Frame(dialog, padding=8)
        bar.pack(fill=tk.X)
        entry = ttk.Entry(bar)
        entry.pack(side=tk.LEFT, fill=tk.X, expand=True)
        status = ttk.Label(dialog, padding=(8, 2))
        status.pack(fill=tk.X)
        footer = ttk.Frame(dialog, padding=8)
        footer.pack(side=tk.BOTTOM, fill=tk.X)
        canvas = tk.Canvas(dialog, highlightthickness=0)
        scroll = ttk.Scrollbar(dialog, command=canvas.yview)
        scroll.pack(side=tk.RIGHT, fill=tk.Y)
        canvas.configure(yscrollcommand=scroll.set)
        canvas.pack(fill=tk.BOTH, expand=True)
        grid = ttk.Frame(canvas)
        window = canvas.create_window(0, 0, window=grid, anchor='nw')
        canvas.bind('<Configure>', lambda e: canvas.itemconfigure(window, width=e.width))
        grid.bind('<Configure>', lambda _: canvas.configure(scrollregion=canvas.bbox('all')))
        grid.columnconfigure(0, weight=1)
        columns = {'openai': 'OpenAI Chat', 'responses': 'OpenAI Responses', 'anthropic': 'Anthropic Messages'}
        for col, label in enumerate(('Model ID', *columns.values(), text('继承默认', 'Inherit'))):
            ttk.Label(grid, text=label).grid(row=0, column=col, padx=8, pady=5)
        rows = {}

        def add_row(model):
            if not model or model != model.strip() or model in rows:
                return
            row = len(rows) + 1
            chosen = overrides.get(model, defaults)
            flags = {fmt: tk.BooleanVar(dialog, fmt in chosen) for fmt in columns}
            inherit = tk.BooleanVar(dialog, model not in overrides)
            rows[model] = flags, inherit
            ttk.Label(grid, text=model, wraplength=230).grid(row=row, column=0, sticky='w', padx=8, pady=4)
            for col, flag in enumerate(flags.values(), 1):
                ttk.Checkbutton(grid, variable=flag, command=lambda: inherit.set(False)).grid(row=row, column=col)

            def reset():
                if inherit.get():
                    for fmt, flag in flags.items():
                        flag.set(fmt in defaults)

            ttk.Checkbutton(grid, variable=inherit, command=reset).grid(row=row, column=len(columns)+1)

        def add_manual(event=None):
            model = entry.get().strip()
            if model:
                add_row(model)
                entry.delete(0, tk.END)
                dialog.update_idletasks()
                canvas.yview_moveto(grid.grid_bbox(0, list(rows).index(model) + 1)[1] / grid.winfo_height())

        def loaded(models, _, errors):
            if not dialog.winfo_exists():
                return
            fetch.config(state='normal')
            for model in sorted(models.get(defaults[0], {})):
                add_row(model)
            status.config(text=errors[0][1] if errors else text(
                '未单独设置的模型继承代理默认格式。', 'Models without overrides inherit the proxy defaults.'))

        def discover():
            base = self.proxy_base_url_entry.get().strip()
            key = self.proxy_api_key_entry.get().strip()
            if not key or not base or not validate_url(base)[0]:
                status.config(text=text('请先填写有效的 Base URL 和 API Key，或手动添加模型。',
                                        'Enter a valid Base URL and API key, or add models manually.'))
                return
            config = {'model_mode': 'proxy', 'proxy_backends': [{'base_url': base, 'api_key': key, 'formats': defaults}]}
            fetch.config(state='disabled')
            status.config(text=text('正在获取模型…', 'Loading models…'))
            threading.Thread(target=lambda: self._post_ui(loaded, *self._read_inventory(config, None)), daemon=True).start()

        def apply():
            result = {}
            for model, (flags, inherit) in rows.items():
                if inherit.get():
                    continue
                order = dict.fromkeys([*overrides.get(model, defaults), *columns])
                selected = [fmt for fmt in order if flags[fmt].get()]
                if not selected:
                    status.config(text=text('请为 {model} 勾选至少一种格式或继承默认。',
                                            'Select a format for {model} or enable inheritance.', model=model))
                    return
                result[model] = selected
            self._show_proxy_model_formats({'model_formats': result} if result else {})
            dialog.destroy()

        for model in overrides:
            add_row(model)
        entry.bind('<Return>', add_manual)
        ttk.Button(bar, text=text('添加模型 ID', 'Add model ID'), command=add_manual).pack(side=tk.LEFT, padx=5)
        fetch = ttk.Button(bar, text=text('获取模型', 'Load models'), command=discover)
        fetch.pack(side=tk.LEFT)
        ttk.Label(footer, text=text('确定后保存配置；新代理请点「新增/更新」。', 'Save after OK. Use Add/Update for a new proxy.')).pack(side=tk.LEFT)
        ttk.Button(footer, text=text('确定', 'OK'), command=apply).pack(side=tk.RIGHT)
        ttk.Button(footer, text=text('取消', 'Cancel'), command=dialog.destroy).pack(side=tk.RIGHT, padx=5)
        discover()

    @staticmethod
    def _migrate_proxy_owner(config, backends, index, updated):
        # Registration uses the discovery engine, not per-model transport overrides.
        previous = backends[index]
        if (not previous['enabled'] or not updated['enabled'] or
                any(previous[k] != updated[k] for k in ('name', 'base_url', 'api_key'))):
            return
        try:
            old, new = proxy_formats(previous)[0], updated['format']
            if old == new or any(i != index and b['enabled'] and proxy_formats(b)[0] in (old, new)
                                 for i, b in enumerate(backends)):
                return  # An engine shared by multiple proxies cannot identify the owner.
        except ValueError:
            return
        moved = {name: new for name in config.get('registered_models', []) if model_engine(config, name) == old}
        if moved:
            StarFireAPP._set_model_owners(config, moved, update_prices=True)

    @staticmethod
    def _set_model_owners(config, owners, *, update_prices):
        config['model_engines'] = {**config.get('model_engines', {}), **owners}
        if update_prices:
            prices = dict(config.get('model_prices', {}))
            for name, engine in owners.items():
                if name in prices:
                    prices[name] = {**prices[name], 'engine': engine}
            config['model_prices'] = prices

    def add_or_update_proxy_backend(self):
        edit = self._prepare_proxy_edit(explicit=True)
        if edit:
            self._save_proxy_edit(edit)

    def _prepare_proxy_edit(self, *, explicit=False):
        values = self._proxy_editor_values()
        name, base_url, api_key = values['name'], values['base_url'], values['api_key']
        if not name or not base_url or not api_key:
            self._message('showwarning', "配置不完整", "Incomplete Configuration", "请填写名称、Base URL 和 API Key！", "Enter a name, Base URL, and API Key.")
            return None
        is_valid, error = validate_url(base_url)
        if not is_valid:
            self._message('showwarning', "提示", "Notice", "Base URL格式错误: {error}", "Invalid Base URL: {error}", error=error)
            return None

        formats = self._sync_proxy_formats()
        if not formats:
            self._message('showwarning', '配置不完整', 'Incomplete Configuration',
                          '请至少选择一种 API 格式。', 'Select at least one API format.')
            return None
        backends = self._proxy_backend_rows()
        index = self._proxy_edit_index
        if index is None or index >= len(backends) or backends[index]['name'] != name:
            if not explicit:
                self._message('showwarning', '请确认后端', 'Confirm Proxy',
                              '新增代理或更改名称时，请先点击「新增/更新」。',
                              'Use Add/Update first when adding a proxy or changing its name.')
                return None
            index = next((i for i, backend in enumerate(backends) if backend['name'] == name), len(backends))
        current = backends[index] if index < len(backends) else {}
        try:
            backend = normalized_proxy_backend({
                **current,
                'name': name,
                'base_url': base_url,
                'api_key': api_key,
                'enabled': values['enabled'],
                'formats': formats,
                'model_formats': json.loads(values['model_formats'] or '{}'),
            })
        except ValueError as error:
            self._message('showwarning', '模型格式无效', 'Invalid Model Formats',
                          '请按模型 ID 填写非空协议列表，或留空清除覆盖。\n{error}',
                          'Use a non-empty format list per model ID, or leave blank to clear overrides.\n{error}',
                          error=error)
            return None
        config = {**self.config, 'proxy_backends': backends, 'proxy_base_url': base_url, 'proxy_api_key': api_key}
        # Read pending prices before migrating their discovery engine, without publishing the old engine.
        if self.model_price_tree is not None and self._model_price_rows:
            result = self._collect_model_prices(self.model_price_tree, self.model_price_window)
            if not result:
                return None
            config.update(result[0])
        if index < len(backends):
            self._migrate_proxy_owner(config, backends, index, backend)
            backends[index] = backend
        else:
            backends.append(backend)
        return config, index

    def _save_proxy_config(self, config, *, backup=True):
        previous, self.config = self.config, config
        if not self.save_config(backup=backup):
            self.config = previous
            return False
        self.refresh_proxy_backend_tree()
        return True

    def _save_proxy_edit(self, edit, *, starting=False):
        config, index = edit
        if not self._save_proxy_config(config, backup=not starting):
            return False
        if self.model_price_tree is not None:
            self._discard_model_price_rows()
        self._show_proxy_model_formats(config['proxy_backends'][index])
        self._remember_proxy_editor(index)
        return starting or self._proxy_backends_changed()

    def remove_proxy_backend(self):
        selection = self.proxy_backend_tree.selection()
        if not selection:
            self._message('showwarning', "提示", "Notice", "请先选择一个后端", "Select a backend first.")
            return
        index = int(selection[0])
        backends = self._proxy_backend_rows()
        if index >= len(backends):
            return
        del backends[index]
        if self._save_proxy_config({**self.config, 'proxy_backends': backends}):
            self._remember_proxy_editor(None)
            self._proxy_backends_changed()

    def set_selected_proxy_backends_enabled(self, enabled):
        selections = self.proxy_backend_tree.selection()
        if not selections:
            self._message('showwarning', "提示", "Notice", "请先选择一个或多个后端", "Select one or more backends first.")
            return
        backends = self._proxy_backend_rows()
        for item_id in selections:
            index = int(item_id)
            if index >= len(backends):
                continue
            if enabled:
                try:
                    backends[index] = normalized_proxy_backend(backends[index])
                except ValueError as error:
                    self._message('showwarning', '格式无效', 'Invalid Formats',
                                  '请先修正后端格式：{error}', 'Correct the backend formats first: {error}', error=error)
                    return
            backends[index]['enabled'] = enabled
        if not self._save_proxy_config({**self.config, 'proxy_backends': backends}):
            return
        if str(self._proxy_edit_index) in selections:
            self.proxy_enabled_var.set(enabled)
            self._proxy_edit_original['enabled'] = enabled
        self._proxy_backends_changed()

    def _proxy_backends_changed(self):
        sent = True
        if (applied := self._editable_registration()) is not None and applied.mode == 'proxy':
            fields = ('proxy_backends', 'registered_models', 'model_engines', 'model_prices')
            sent = self._apply_live_configuration(applied, fields, 'proxy_backends')
        elif self._applied is not None and self._applied.mode == 'proxy':
            sent = False
        self.load_models(refresh_prices=True)
        if not sent:
            self._message('showwarning', '配置已保存，节点未同步', 'Saved, Node Not Updated',
                          '配置已保存到本地，但未能发送给运行中的节点。请检查连接或重新注册。',
                          'Saved locally, but not sent to the running node. Check the connection or register again.')
        return sent
    
    def create_widgets(self):
        log_frame = ttk.LabelFrame(self.root, text="📋 运行日志", padding=(8, 4))
        log_frame.pack(side=tk.BOTTOM, fill=tk.X, padx=10, pady=(0, 5))
        self.log_text = scrolledtext.ScrolledText(log_frame, height=9, state=tk.DISABLED, wrap=tk.WORD,
                                                  font=("Consolas", 9))
        self.log_text.pack(fill=tk.BOTH, expand=True)

        main_paned = ttk.PanedWindow(self.root, orient=tk.HORIZONTAL)
        main_paned.pack(fill=tk.BOTH, expand=True, padx=5, pady=5)
        
        left_frame = ttk.Frame(main_paned)
        main_paned.add(left_frame, weight=6)
        
        right_frame = ttk.Frame(main_paned)
        main_paned.add(right_frame, weight=4)
        
        # 左侧
        top_frame = ttk.Frame(left_frame, padding="10")
        top_frame.pack(fill=tk.X)
        
        # 模型接入方式选择
        mode_frame = ttk.LabelFrame(top_frame, text="🔌 模型接入方式", padding="10")
        mode_frame.pack(fill=tk.X, pady=(0, 10))
        
        self.model_mode_var = tk.StringVar(value=self.config.get('model_mode', 'ollama'))
        
        modes_container = ttk.Frame(mode_frame)
        modes_container.pack(fill=tk.X)
        
        ttk.Radiobutton(
            modes_container,
            text="Ollama (本地)",
            variable=self.model_mode_var,
            value="ollama",
            command=self.on_mode_change
        ).pack(side=tk.LEFT, padx=10)
        
        ttk.Radiobutton(
            modes_container,
            text="代理模式",
            variable=self.model_mode_var,
            value="proxy",
            command=self.on_mode_change
        ).pack(side=tk.LEFT, padx=10)

        ttk.Radiobutton(
            modes_container,
            text="llama.cpp (开发中)",
            variable=self.model_mode_var,
            value="llamacpp",
            command=self.on_mode_change,
            state=tk.DISABLED
        ).pack(side=tk.LEFT, padx=10)
        
        # 代理模式配置（初始隐藏）
        self.proxy_config_frame = ttk.Frame(mode_frame)
        self.proxy_include_ollama_var = tk.BooleanVar(value=self.config['openai_only'] is False)
        self.proxy_include_ollama_btn = ttk.Checkbutton(
            self.proxy_config_frame, text="同时使用外部 Ollama", variable=self.proxy_include_ollama_var,
            command=self._toggle_proxy_ollama,
        )
        self.proxy_include_ollama_btn.pack(anchor=tk.W)
        
        proxy_url_frame = ttk.Frame(self.proxy_config_frame)
        proxy_url_frame.pack(fill=tk.X, pady=2)
        ttk.Label(proxy_url_frame, text="名称:", width=10).pack(side=tk.LEFT)
        self.proxy_name_entry = ttk.Entry(proxy_url_frame, width=14)
        self.proxy_name_entry.insert(0, 'default')
        self.proxy_name_entry.pack(side=tk.LEFT, padx=(5, 10))
        ttk.Label(proxy_url_frame, text="Base URL:", width=10).pack(side=tk.LEFT)
        def validate_proxy_url_on_blur():
            """Base URL失焦验证"""
            url = self.proxy_base_url_entry.get().strip()
            if url:
                is_valid, err_msg = validate_url(url)
                if not is_valid:
                    self.starfire_log(f"⚠️ Base URL格式警告: {err_msg}", "orange")
        
        self.proxy_base_url_entry = ttk.Entry(proxy_url_frame)
        self.proxy_base_url_entry.insert(0, self.config.get('proxy_base_url', 'http://localhost:8000/v1'))
        self.proxy_base_url_entry.pack(side=tk.LEFT, fill=tk.X, expand=True, padx=(5, 0))
        self.proxy_base_url_entry.bind('<FocusOut>', lambda e: (self.auto_save_config('proxy_base_url'), validate_proxy_url_on_blur()))
        
        proxy_key_frame = ttk.Frame(self.proxy_config_frame)
        proxy_key_frame.pack(fill=tk.X, pady=2)
        ttk.Label(proxy_key_frame, text="API Key:", width=10).pack(side=tk.LEFT)
        self.proxy_api_key_entry = ttk.Entry(proxy_key_frame, show="*")
        self.proxy_api_key_entry.insert(0, self.config.get('proxy_api_key', ''))
        self.proxy_api_key_entry.pack(side=tk.LEFT, fill=tk.X, expand=True, padx=(5, 0))
        self.proxy_api_key_entry.bind('<FocusOut>', lambda e: self.auto_save_config('proxy_api_key'))
        
        def toggle_proxy_key():
            if self.proxy_api_key_entry['show'] == '*':
                self.proxy_api_key_entry['show'] = ''
                toggle_proxy_btn.config(text="👁️")
            else:
                self.proxy_api_key_entry['show'] = '*'
                toggle_proxy_btn.config(text="🔒")
        
        toggle_proxy_btn = ttk.Button(proxy_key_frame, text="🔒", width=3, command=toggle_proxy_key)
        toggle_proxy_btn.pack(side=tk.LEFT, padx=(5, 0))

        self.proxy_enabled_var = tk.BooleanVar(value=True)
        ttk.Checkbutton(
            proxy_key_frame,
            text="启用",
            variable=self.proxy_enabled_var
        ).pack(side=tk.LEFT, padx=(8, 0))

        format_frame = ttk.Frame(self.proxy_config_frame)
        format_frame.pack(fill=tk.X, pady=2)
        self.proxy_formats_label = ttk.Label(format_frame)
        self.proxy_formats_label.pack(side=tk.LEFT, padx=(0, 5))
        self.proxy_format_vars = {}
        for fmt in PROXY_FORMATS:
            var = self.proxy_format_vars[fmt] = tk.BooleanVar(value=fmt == 'openai')
            ttk.Checkbutton(format_frame, text=fmt, variable=var, command=self._sync_proxy_formats).pack(
                side=tk.LEFT, padx=(0, 2))
        self.proxy_primary_label = ttk.Label(format_frame)
        self.proxy_primary_label.pack(side=tk.LEFT, padx=(5, 3))
        self.proxy_primary_var = tk.StringVar(value='openai')
        self.proxy_primary_combo = ttk.Combobox(format_frame, textvariable=self.proxy_primary_var,
                                                values=('openai',), state='readonly', width=10)
        self.proxy_primary_combo.pack(side=tk.LEFT)

        model_formats_frame = ttk.Frame(self.proxy_config_frame)
        model_formats_frame.pack(fill=tk.X, pady=2)
        self.proxy_model_formats_var = tk.StringVar()
        self.proxy_model_formats_button = ttk.Button(model_formats_frame, command=self.edit_proxy_model_formats)
        self.proxy_model_formats_button.pack(side=tk.LEFT, padx=(0, 5))
        self.proxy_model_formats_clear = ttk.Button(model_formats_frame, width=6,
                                                    command=lambda: self.proxy_model_formats_var.set(''))
        self.proxy_model_formats_clear.pack(side=tk.LEFT, padx=(5, 0))
        self.proxy_model_formats_hint = ttk.Label(self.proxy_config_frame, foreground='#666', font=('Arial', 8))
        self.proxy_model_formats_hint.pack(anchor=tk.W)

        proxy_backend_buttons = ttk.Frame(self.proxy_config_frame)
        proxy_backend_buttons.pack(fill=tk.X, pady=(2, 0))
        ttk.Button(
            proxy_backend_buttons,
            text="新增/更新",
            command=self.add_or_update_proxy_backend
        ).pack(side=tk.LEFT, padx=(0, 5))
        ttk.Button(
            proxy_backend_buttons,
            text="删除",
            command=self.remove_proxy_backend
        ).pack(side=tk.LEFT)
        ttk.Button(
            proxy_backend_buttons,
            text="启用选中",
            command=lambda: self.set_selected_proxy_backends_enabled(True)
        ).pack(side=tk.LEFT, padx=(10, 5))
        ttk.Button(
            proxy_backend_buttons,
            text="停用选中",
            command=lambda: self.set_selected_proxy_backends_enabled(False)
        ).pack(side=tk.LEFT)

        self._create_proxy_backend_tree(self.proxy_config_frame)
        self.root.bind('<Configure>', lambda e: self._size_proxy_panel(e.height) if e.widget is self.root else None, add='+')
        
        # 根据当前模式显示/隐藏代理配置
        if self.model_mode_var.get() == 'proxy':
            self.proxy_config_frame.pack(fill=tk.X, pady=(10, 0))
        
        # Ollama 并发设置（仅在 Ollama 模式下显示）
        self.ollama_config_frame = ttk.Frame(mode_frame)
        self.ollama_managed_var = tk.BooleanVar(value=self.config['ollama_managed'] is True)
        ttk.Checkbutton(
            self.ollama_config_frame, text="由 StarFire 托管 Ollama",
            variable=self.ollama_managed_var, command=self._toggle_managed,
        ).pack(anchor=tk.W)
        
        ollama_parallel_frame = ttk.Frame(self.ollama_config_frame)
        ollama_parallel_frame.pack(fill=tk.X, pady=5)
        ttk.Label(ollama_parallel_frame, text="Ollama 并发请求数:").pack(side=tk.LEFT)
        self.ollama_num_parallel_entry = ttk.Entry(ollama_parallel_frame, width=10)
        self.ollama_num_parallel_entry.insert(0, self.config.get('ollama_num_parallel', ''))
        self.ollama_num_parallel_entry.pack(side=tk.LEFT, padx=(5, 5))
        self.ollama_num_parallel_entry.bind('<FocusOut>', lambda e: self.auto_save_config('ollama_num_parallel'))
        
        ttk.Label(
            ollama_parallel_frame, 
            text="仅托管模式生效",
            foreground="gray",
            font=("Arial", 8)
        ).pack(side=tk.LEFT)
        
        # 提示信息
        ollama_tip = ttk.Label(
            self.ollama_config_frame,
            text="托管实例使用 127.0.0.1:11435。留空为 1；注册期间修改并发需停止后重新注册。",
            foreground="#666",
            font=("Arial", 8),
            wraplength=400
        )
        ollama_tip.pack(fill=tk.X, pady=(0, 5))
        
        # 根据当前模式显示/隐藏Ollama配置
        if self.model_mode_var.get() == 'ollama':
            self.ollama_config_frame.pack(fill=tk.X, pady=(10, 0))
        
        self.status_label = ttk.Label(
            top_frame, 
            text="正在检查模型服务状态...", 
            font=("Arial", 10)
        )
        self.status_label.pack(anchor=tk.W, pady=(10, 0))
        
        list_frame = ttk.LabelFrame(left_frame, text="📦 可用模型", padding="10")
        list_frame.pack(fill=tk.BOTH, expand=True, padx=10, pady=5)
        
        tree_container = ttk.Frame(list_frame)
        tree_container.pack(fill=tk.BOTH, expand=True)
        
        columns = ("分类", "模型名称", "大小", "修改时间")
        self.model_tree = ttk.Treeview(
            tree_container, 
            columns=columns, 
            show="headings", 
            height=6
        )
        
        self.model_tree.heading("分类", text="分类")
        self.model_tree.heading("模型名称", text="模型名称")
        self.model_tree.heading("大小", text="大小")
        self.model_tree.heading("修改时间", text="修改时间")
        
        self.model_tree.column("分类", width=100, anchor=tk.CENTER)
        self.model_tree.column("模型名称", width=180)
        self.model_tree.column("大小", width=80, anchor=tk.CENTER)
        self.model_tree.column("修改时间", width=150, anchor=tk.CENTER)
        
        scrollbar = ttk.Scrollbar(tree_container, orient=tk.VERTICAL, command=self.model_tree.yview)
        self.model_tree.configure(yscrollcommand=scrollbar.set)
        
        self.model_tree.pack(side=tk.LEFT, fill=tk.BOTH, expand=True)
        scrollbar.pack(side=tk.RIGHT, fill=tk.Y)
        self.model_tree.bind('<<TreeviewSelect>>', lambda _: self._update_service_controls())
        
        legend_frame = self.residency_legend = ttk.Frame(list_frame)
        
        ttk.Label(legend_frame, text="状态:", font=("Arial", 9, "bold")).pack(side=tk.LEFT, padx=(0, 5))
        
        running_legend = tk.Label(
            legend_frame, 
            text=" ● 运行中 ", 
            bg="#90EE90", 
            fg="darkgreen",
            relief=tk.RAISED,
            padx=5
        )
        running_legend.pack(side=tk.LEFT, padx=5)
        
        idle_legend = tk.Label(
            legend_frame, 
            text=" ○ 未运行 ", 
            bg="#D3D3D3", 
            fg="gray",
            relief=tk.RAISED,
            padx=5
        )
        idle_legend.pack(side=tk.LEFT, padx=5)
        
        self.running_label = ttk.Label(
            legend_frame,
            text="",
            foreground="green",
            font=("Arial", 9, "bold")
        )
        self.running_label.pack(side=tk.LEFT, padx=10)
        
        toolbar = ttk.Frame(left_frame, padding=(10, 4))
        toolbar.pack(side=tk.BOTTOM, before=list_frame, fill=tk.X)
        self.model_action_hint = ttk.Label(toolbar, wraplength=470, foreground='#555')
        self.model_action_hint.pack(anchor=tk.W, pady=(0, 3))
        button_frame = ttk.Frame(toolbar)
        button_frame.pack(fill=tk.X)
        
        self.refresh_btn = ttk.Button(
            button_frame, 
            text="🔄 刷新模型列表",
            command=lambda: self.load_models(refresh_prices=True)
        )
        self.refresh_btn.pack(side=tk.LEFT, padx=5)
        
        self.run_btn = ttk.Button(button_frame, command=self.run_model)
        self.stop_btn = ttk.Button(button_frame, command=self.stop_model)
        
        # 右侧
        starfire_title = ttk.Frame(right_frame, padding="10")
        starfire_title.pack(fill=tk.X)
        
        ttk.Label(
            starfire_title,
            text="🌟 Starfire 算力注册",
            font=("Arial", 12, "bold")
        ).pack(anchor=tk.W)

        language_frame = ttk.Frame(starfire_title)
        language_frame.pack(anchor=tk.E)
        ttk.Label(language_frame, text="语言:").pack(side=tk.LEFT, padx=(0, 5))
        self.language_var = tk.StringVar(value=LANGUAGE_NAMES[self.i18n.language])
        self.language_combo = ttk.Combobox(
            language_frame,
            textvariable=self.language_var,
            values=list(LANGUAGE_NAMES.values()),
            state="readonly",
            width=12
        )
        self.language_combo.pack(side=tk.LEFT)
        self.language_combo.bind('<<ComboboxSelected>>', self.on_language_change)
        
        config_frame = ttk.LabelFrame(right_frame, text="⚙️ 配置参数", padding="15")
        config_frame.pack(fill=tk.X, padx=10, pady=5)
        
        host_frame = ttk.Frame(config_frame)
        host_frame.pack(fill=tk.X, pady=5)
        ttk.Label(host_frame, text="服务器地址:", width=12).pack(side=tk.LEFT)
        self.host_entry = ttk.Entry(host_frame)
        self.host_entry.insert(0, self.config['host'])
        self.host_entry.pack(side=tk.LEFT, fill=tk.X, expand=True, padx=(5, 0))
        self.host_entry.bind('<FocusOut>', lambda e: self.auto_save_config('host'))
        
        # 用户名
        username_frame = ttk.Frame(config_frame)
        username_frame.pack(fill=tk.X, pady=5)
        ttk.Label(username_frame, text="用户名:", width=12).pack(side=tk.LEFT)
        self.username_entry = ttk.Entry(username_frame)
        self.username_entry.insert(0, self.config.get('username', ''))
        self.username_entry.pack(side=tk.LEFT, fill=tk.X, expand=True, padx=(5, 0))
        self.username_entry.bind('<FocusOut>', lambda e: self.auto_save_config('username'))
        
        # 密码
        password_frame = ttk.Frame(config_frame)
        password_frame.pack(fill=tk.X, pady=5)
        ttk.Label(password_frame, text="密码:", width=12).pack(side=tk.LEFT)
        self.password_entry = ttk.Entry(password_frame, show="*")
        self.password_entry.insert(0, self.config.get('password', ''))
        self.password_entry.pack(side=tk.LEFT, fill=tk.X, expand=True, padx=(5, 0))
        self.password_entry.bind('<FocusOut>', lambda e: self.auto_save_config('password'))
        
        def toggle_password():
            if self.password_entry['show'] == '*':
                self.password_entry['show'] = ''
                toggle_pwd_btn.config(text="👁️")
            else:
                self.password_entry['show'] = '*'
                toggle_pwd_btn.config(text="🔒")
        
        toggle_pwd_btn = ttk.Button(password_frame, text="🔒", width=3, command=toggle_password)
        toggle_pwd_btn.pack(side=tk.LEFT, padx=(5, 0))
        
        # 登录状态显示 + 登录按钮 一行
        login_status_frame = ttk.Frame(config_frame)
        login_status_frame.pack(fill=tk.X, pady=5)
        ttk.Label(login_status_frame, text="登录状态:", width=12).pack(side=tk.LEFT)
        self.login_status_label = tk.Label(
            login_status_frame,
            text=" ○ 未登录 ",
            bg="#D3D3D3",
            fg="gray",
            relief=tk.RAISED,
            padx=10,
            font=("Arial", 9)
        )
        self.login_status_label.pack(side=tk.LEFT, padx=(5, 0))
        self.login_btn = ttk.Button(
            login_status_frame,
            text="🔐 登录",
            command=self.login_to_server,
            width=10
        )
        self.login_btn.pack(side=tk.LEFT, padx=(10, 0))

        # 会员信息 一行（贡献者 client，显示贡献者会员）
        membership_frame = ttk.Frame(config_frame)
        membership_frame.pack(fill=tk.X, pady=5)
        ttk.Label(membership_frame, text="会员:", width=12).pack(side=tk.LEFT)
        self.membership_label = ttk.Label(
            membership_frame,
            text="普通会员",
            foreground="#10B981",
            font=("Arial", 9, "bold")
        )
        self.membership_label.pack(side=tk.LEFT, padx=(5, 0))
        ttk.Label(membership_frame, text="到期:", foreground="gray", font=("Arial", 8)).pack(side=tk.LEFT, padx=(8, 0))
        self.membership_expire_label = ttk.Label(
            membership_frame,
            text="未开通",
            foreground="gray",
            font=("Arial", 8)
        )
        self.membership_expire_label.pack(side=tk.LEFT, padx=(2, 0))

        # 连接池 单独一行（进度条式滑块：粗条显示当前用量，拖动滑块设置最大连接数，不超过会员上限）
        conn_frame = ttk.Frame(config_frame)
        conn_frame.pack(fill=tk.X, pady=5)
        ttk.Label(conn_frame, text="账号连接用量:", width=12).pack(side=tk.LEFT)
        # 进度条式滑块画布：粗条轨道 + 当前用量填充 + 可拖动滑块手柄
        self.conn_bar = tk.Canvas(
            conn_frame,
            height=26,
            highlightthickness=0,
            bd=0
        )
        self.conn_bar.pack(side=tk.LEFT, fill=tk.X, expand=True, padx=(2, 6))
        self.conn_bar.bind('<Button-1>', self._on_conn_bar_press)
        self.conn_bar.bind('<B1-Motion>', self._on_conn_bar_drag)
        self.conn_bar.bind('<ButtonRelease-1>', self._on_conn_bar_release)
        self.conn_bar.bind('<Motion>', self._on_conn_bar_hover)
        self.conn_bar.bind('<Leave>', self._on_conn_bar_leave)
        self.conn_bar.bind('<Configure>', lambda e: self._draw_conn_bar())
        self.conn_label = ttk.Label(
            conn_frame,
            text="—",
            foreground="green",
            font=("Arial", 8)
        )
        self.conn_label.pack(side=tk.LEFT, padx=(2, 0))
        # 连接池状态（会员上限 / 当前连接数），供进度条绘制使用
        self._conn_upper = 100
        self._conn_current = 0
        # 拖动/悬停时显示的数值提示（None=不显示，其他=显示气泡）
        self._conn_drag_value = None
        # 初始绘制
        self._draw_conn_bar()
        self.pool_status_label = ttk.Label(config_frame, wraplength=365, foreground="gray", font=("Arial", 8))
        self.pool_status_label.pack(anchor=tk.W, pady=(0, 5))

        # 收益信息 一行（总收益 + 最新收益）
        income_frame = ttk.Frame(config_frame)
        income_frame.pack(fill=tk.X, pady=5)
        ttk.Label(income_frame, text="收益:", width=12).pack(side=tk.LEFT)
        ttk.Label(income_frame, text="总:", foreground="gray", font=("Arial", 8)).pack(side=tk.LEFT)
        self.total_income_label = ttk.Label(
            income_frame,
            text="0.00 ¥",
            foreground="green",
            font=("Arial", 9, "bold")
        )
        self.total_income_label.pack(side=tk.LEFT, padx=(2, 0))
        ttk.Label(income_frame, text="最新:", foreground="gray", font=("Arial", 8)).pack(side=tk.LEFT, padx=(8, 0))
        self.latest_income_label = ttk.Label(
            income_frame,
            text="0.00 ¥",
            foreground="blue",
            font=("Arial", 9)
        )
        self.latest_income_label.pack(side=tk.LEFT, padx=(2, 0))
        
        # 模型配置入口
        model_price_frame = ttk.Frame(config_frame)
        model_price_frame.pack(fill=tk.X, pady=(10, 0))

        # 跨平台彩色按钮：用 Frame+Label 模拟，避免 macOS tk.Button 忽略 bg/fg 的问题
        self.model_config_btn = tk.Frame(
            model_price_frame,
            bg="#2563EB",
            cursor="hand2",
            bd=0,
        )
        self.model_config_btn.pack(side=tk.LEFT, padx=5)

        self._model_config_btn_label = tk.Label(
            self.model_config_btn,
            text=self.i18n.translate_source("⚙ 模型配置"),
            bg="#2563EB",
            fg="white",
            font=("Arial", 11, "bold"),
            padx=18,
            pady=8,
            cursor="hand2",
        )
        self._model_config_btn_label.pack(fill=tk.BOTH, expand=True)

        # 悬停效果（macOS 上 tk.Label 的 bg 能正常生效）
        def _on_config_enter(e):
            self._model_config_btn_label.config(bg="#1D4ED8")
            self.model_config_btn.config(bg="#1D4ED8")

        def _on_config_leave(e):
            self._model_config_btn_label.config(bg="#2563EB")
            self.model_config_btn.config(bg="#2563EB")

        self._model_config_btn_label.bind("<Enter>", _on_config_enter)
        self._model_config_btn_label.bind("<Leave>", _on_config_leave)
        self._model_config_btn_label.bind("<Button-1>", lambda e: self.open_model_price_window())
        self.model_config_btn.bind("<Button-1>", lambda e: self.open_model_price_window())

        ttk.Label(
            model_price_frame,
            text="选择注册模型并配置价格",
            foreground="gray",
            font=("Arial", 8)
        ).pack(side=tk.LEFT, padx=5)
        
        starfire_button_frame = ttk.Frame(config_frame)
        starfire_button_frame.pack(fill=tk.X, pady=(10, 0))
        
        self.save_config_btn = ttk.Button(
            starfire_button_frame,
            text="💾 保存配置",
            command=self.save_config_action,
            width=15
        )
        self.save_config_btn.pack(side=tk.LEFT, padx=5)
        
        self.fetch_income_btn = ttk.Button(
            starfire_button_frame,
            text="💰 刷新收益",
            command=self.fetch_income_data,
            width=15,
            state=tk.DISABLED
        )
        self.fetch_income_btn.pack(side=tk.LEFT, padx=5)
        
        control_frame = ttk.LabelFrame(right_frame, text="🎮 算力控制", padding="8")
        control_frame.pack(fill=tk.X, padx=10, pady=3)
        
        status_indicator_frame = ttk.Frame(control_frame)
        status_indicator_frame.pack(fill=tk.X, pady=(0, 5))
        
        ttk.Label(status_indicator_frame, text="状态:", font=("Arial", 9, "bold")).pack(side=tk.LEFT)
        self.starfire_status_label = tk.Label(
            status_indicator_frame,
            text=" ● 未运行 ",
            bg="#D3D3D3",
            fg="gray",
            relief=tk.RAISED,
            padx=8,
            font=("Arial", 9, "bold")
        )
        self.starfire_status_label.pack(side=tk.LEFT, padx=8)
        
        # TCP服务器状态
        self.tcp_status_label = tk.Label(
            status_indicator_frame,
            text=" ○ TCP未启动 ",
            bg="#D3D3D3",
            fg="gray",
            relief=tk.RAISED,
            padx=6,
            font=("Arial", 8)
        )
        self.tcp_status_label.pack(side=tk.LEFT, padx=5)
        
        # 更新TCP状态为运行中
        self.tcp_status_label.config(
            text=" ● TCP运行中 " if self.tcp_server.running else " ○ TCP未启动 ",
            bg="#90EE90" if self.tcp_server.running else "#D3D3D3",
            fg="green" if self.tcp_server.running else "red"
        )
        
        control_buttons = ttk.Frame(control_frame)
        control_buttons.pack(fill=tk.X)
        
        # TCP服务器信息
        tcp_info_label = ttk.Label(
            control_frame,
            text="💡 TCP服务器地址: 127.0.0.1:19527 (自动启动)",
            foreground="gray",
            font=("Arial", 8)
        )
        tcp_info_label.pack(pady=(0, 5))
        
        # Starfire控制按钮
        self.start_starfire_btn = ttk.Button(
            control_buttons,
            text="▶️ 启动算力注册",
            command=self.start_starfire,
            width=18
        )
        self.start_starfire_btn.pack(side=tk.LEFT, padx=5)
        
        self.stop_starfire_btn = ttk.Button(
            control_buttons,
            text="⏹️ 停止算力注册",
            command=self.stop_starfire,
            state=tk.DISABLED,
            width=18
        )
        self.stop_starfire_btn.pack(side=tk.LEFT, padx=5)

    def _sync_form_to_config(self):
        self.config['host'] = self.host_entry.get().strip()
        self.config['username'] = self.username_entry.get().strip()
        self.config['password'] = self.password_entry.get().strip()
        self.config['model_mode'] = self.model_mode_var.get()
        self.config['proxy_base_url'] = self.proxy_base_url_entry.get().strip()
        self.config['proxy_api_key'] = self.proxy_api_key_entry.get().strip()
        self.config['ollama_num_parallel'] = self.ollama_num_parallel_entry.get().strip() or '1'
        self.config['ollama_managed'] = self.ollama_managed_var.get()

    def on_language_change(self, event=None):
        selected_name = self.language_var.get()
        language = next(
            (code for code, name in LANGUAGE_NAMES.items() if name == selected_name),
            self.i18n.language
        )
        if language == self.i18n.language:
            return

        self._sync_form_to_config()
        self.i18n.set_language(language)
        self.config['language'] = language
        self.save_config()
        self.refresh_translations()

    def refresh_translations(self):
        self.root.title(self.i18n.translate_source("StarFire MaaS 算力分享APP"))
        refresh_widget_texts(self.root, self.i18n)

        headings = {
            "分类": "分类",
            "模型名称": "模型名称",
            "大小": "大小",
            "修改时间": "修改时间",
        }
        for column, source_text in headings.items():
            self.model_tree.heading(column, text=self.i18n.translate_source(source_text))
        self.proxy_formats_label.config(text=self._text('默认格式:', 'Defaults:'))
        self.proxy_primary_label.config(text=self._text('主格式:', 'Primary:'))
        self.proxy_model_formats_button.config(text=self._text('按模型设置 API 格式…', 'API formats by model…'))
        self.proxy_model_formats_clear.config(text=self._text('清空', 'Clear'))
        self.proxy_model_formats_hint.config(text=self._text(
            '新代理默认使用 OpenAI Chat。清空后所有模型继承代理默认格式。',
            'New proxies default to OpenAI Chat. Clear to inherit defaults for all models.'))
        self.proxy_backend_tree.heading('name', text=self.i18n.translate_source('名称'))
        self.proxy_backend_tree.heading('url', text='Base URL')
        self.proxy_backend_tree.heading('formats', text=self._text('格式（主格式在前）', 'Formats (primary first)'))
        self.proxy_backend_tree.heading('#0', text=self.i18n.translate_source('状态'))
        self.refresh_proxy_backend_tree()
        self._update_login_status()
        self._update_service_controls()

    def _text(self, chinese, english, **kwargs):
        return self.i18n.select(chinese, english, **kwargs)

    def _message(self, kind, title_zh, title_en, message_zh, message_en, parent=None, **kwargs):
        show = getattr(messagebox, kind)
        options = {'parent': parent} if parent is not None else {}
        return show(
            self._text(title_zh, title_en),
            self._text(message_zh, message_en, **kwargs),
            **options
        )

    @classmethod
    def _jwt_for(cls, config):
        return config.get('jwt_token', '') if tuple(config.get('jwt_identity') or ()) == cls._account_key(config) else ''

    def _update_login_status(self):
        account = self._form_account()
        signed_in = bool(self._jwt_for(self.config) and account == self._account_key(self.config))
        self.login_status_label.config(
            text=self._text(" ● 已登录 ", " ● Signed in ") if signed_in else self._text(" ○ 未登录 ", " ○ Signed out "),
            bg="#90EE90" if signed_in else "#D3D3D3", fg="darkgreen" if signed_in else "gray",
        )
        self.fetch_income_btn.config(state=tk.NORMAL if signed_in else tk.DISABLED)
        self._update_pool_status()

    def _update_pool_status(self):
        account = self._account_key(self._applied.config) if self._applied else self._form_account()
        cap = self._membership_cap if self._membership_scope == account else None
        parallel = None
        try:
            parallel = (parse_parallel(self.ollama_num_parallel_entry.get() or '1')
                        if self.model_mode_var.get() == 'ollama' and self.ollama_managed_var.get() else 0)
            target = pool_target(self.config['max_connections'], parallel)
            pending = self._text("待启动池 {target}", "Next pool {target}",
                                 target=target or self._text("会员默认", "membership default"))
        except ValueError:
            pending = self._text("请输入有效的 Ollama 并发数", "Enter a valid Ollama concurrency")
            target = None
        if self._applied:
            applied = self._applied
            actual = min(applied.pool or cap, cap) if cap is not None else '—'
            text = self._text("节点池 {pool} · 会员限制后 {effective}", "Node pool {pool} · Effective cap {effective}",
                              pool=applied.pool or self._text("会员默认", "membership default"), effective=actual)
            if applied.parallel:
                text += self._text(" · Ollama 并发 {n}", " · Ollama concurrency {n}", n=applied.parallel)
            if target != applied.pool or parallel != applied.parallel:
                text += f"\n{pending}"
        else:
            text = pending
            if cap is not None and target is not None:
                text += self._text(" · 会员限制后 {effective}", " · Effective cap {effective}", effective=min(target or cap, cap))
        self.pool_status_label.config(text=text)

    def _update_service_controls(self):
        busy = self._service_cancel is not None
        local = self._can_change_residency()
        ollama = self.model_mode_var.get() == 'ollama'
        managed = self.ollama_managed_var.get()
        selection = self.model_tree.selection()
        model = str(self.model_tree.item(selection[0], 'values')[1]) if selection else None
        cancel_model = self._service_action == 'managed_model'
        can_cancel_model = cancel_model and self._service_cancel is not None and not self._service_cancel.is_set()
        manual = local and not busy and not self.quitting
        self.proxy_include_ollama_btn.config(state=tk.DISABLED if self._applied or busy or self.quitting else tk.NORMAL)
        self.ollama_num_parallel_entry.config(state=tk.NORMAL if managed else tk.DISABLED)
        if ollama:
            self.residency_legend.pack(fill=tk.X, pady=(5, 0))
        else:
            self.residency_legend.pack_forget()
        if not ollama and self.proxy_include_ollama_var.get():
            hint = self._text('在「模型配置」中选择代理或外部 Ollama 模型。注册前请先在外部 Ollama 加载所选对话模型。',
                              'Choose proxy or external Ollama models in Model Configuration. Load selected Ollama chat models before registering.')
        elif not ollama:
            hint = self._text('在「模型配置」中选择代理模型，然后启动算力注册。',
                              'Select proxy models in Model Configuration, then start registration.')
        elif managed:
            hint = self._text('在「模型配置」中选择分享模型，启动注册时会自动预热。选中列表中的模型可单独预热。',
                              'Choose models in Model Configuration. Starting registration warms them up. Select a row for optional warm-up.')
        else:
            hint = self._text('先在列表中选中并加载要分享的对话模型，再启动算力注册。',
                              'Select and load the chat models you want to share before starting registration.')
        self.model_action_hint.config(text=hint)
        show_manual = ollama and (not managed or (local and model is not None) or cancel_model)
        for button in (self.run_btn, self.stop_btn):
            if show_manual:
                button.pack(side=tk.LEFT, padx=5)
            else:
                button.pack_forget()
        self.run_btn.config(text=self._text('单独预热', 'Warm Up') if managed else self._text('加载模型', 'Load Model'),
                            state=tk.NORMAL if manual and model and model not in self.running_models else tk.DISABLED)
        self.stop_btn.config(
            text=self._text('取消预热', 'Cancel Warm-up') if cancel_model else self._text('卸载模型', 'Unload Model'),
            state=tk.NORMAL if not self.quitting and (can_cancel_model or manual and model in self.running_models) else tk.DISABLED,
        )
        self.start_starfire_btn.config(state=tk.NORMAL if not busy and self._applied is None and not self.quitting else tk.DISABLED)
        can_stop = not self.user_stopped and self._applied is not None
        can_retry_stop = self.user_stopped and not busy and (
            self._applied is not None or self.starfire_process is not None or self._owned_ollama is not None)
        standalone = self._applied is None and (cancel_model or self._owned_ollama is not None)
        self.stop_starfire_btn.config(
            text=self._text('关闭托管 Ollama', 'Stop Managed Ollama') if standalone else self.i18n.translate_source('⏹️ 停止算力注册'),
            state=tk.NORMAL if can_stop or can_retry_stop or can_cancel_model else tk.DISABLED,
        )
        if self._service_action == 'stop':
            status = (self._text(" ● 停止中 ", " ● Stopping "), "#FEF3C7", "#92400E")
        elif can_stop and (not self.starfire_running or self.restart_after_id is not None):
            status = (self._text(" ● 启动中 ", " ● Starting "), "#FEF3C7", "#92400E")
        elif self.starfire_running and self._gateway_online:
            status = (self._text(' ● 已注册 ', ' ● Registered '), '#90EE90', 'darkgreen')
        elif self.starfire_running:
            status = (self._text(' ● 等待网关 ', ' ● Awaiting gateway '), '#FEF3C7', '#92400E')
        else:
            status = (self._text(" ● 未运行 ", " ● Stopped "), "#D3D3D3", "gray")
        self.starfire_status_label.config(text=status[0], bg=status[1], fg=status[2])
        self._update_pool_status()

    def _can_change_residency(self):
        return self.model_mode_var.get() == 'ollama' and (
            self._applied is None or (self._applied.mode == 'ollama' and self._applied.parallel == 0
                                      and not self.ollama_managed_var.get()))

    def starfire_log(self, message, color=None):
        if threading.current_thread() is not threading.main_thread():
            self._post_ui(self.starfire_log, message, color)
            return
        widget = self.log_text
        widget.config(state=tk.NORMAL)
        if color:
            widget.tag_configure(color, foreground=color)
        widget.insert(tk.END, f'[{datetime.now():%H:%M:%S}] {message}\n', (color,) if color else ())
        widget.delete('1.0', 'end-1001lines')  # Keep the most recent 1000 lines.
        widget.see(tk.END)
        widget.config(state=tk.DISABLED)
    
    def save_config_action(self):
        self._sync_form_to_config()
        if self._pending_proxy_edit():
            edit = self._prepare_proxy_edit()
            if not edit or not self._save_proxy_edit(edit):
                return
        elif not self.save_config():
            return
        self.starfire_log("✓ 配置已保存", "green")
        self._message('showinfo', "成功", "Success", "配置已保存！", "Configuration saved.")
    
    def login_to_server(self):
        """登录到服务器获取JWT token"""
        host = self.host_entry.get().strip()
        username = self.username_entry.get().strip()
        password = self.password_entry.get().strip()
        
        is_valid, err_msg = validate_host(host)
        if not is_valid:
            self._message('showwarning', "提示", "Notice", "服务器地址格式错误: {error}\n\n正确格式示例:\n• http://111.228.58.164\n• https://chat.example.com\n• http://123.12.1.123:8080", "Invalid server URL: {error}\n\nExamples:\n• http://111.228.58.164\n• https://chat.example.com\n• http://123.12.1.123:8080", error=err_msg)
            return
        
        if not all([host, username, password]):
            self._message('showwarning', "提示", "Notice", "请填写服务器地址、用户名和密码！", "Enter the server URL, username, and password.")
            return
        
        # 创建本地验证对话框
        captcha_window = tk.Toplevel(self.root)
        captcha_window.title(self._text("安全验证", "Security Check"))
        captcha_window.transient(self.root)
        captcha_window.grab_set()
        captcha_window.resizable(False, False)
        
        # 居中显示
        win_w, win_h = 360, 180
        captcha_window.withdraw()
        captcha_window.update_idletasks()
        sx = (captcha_window.winfo_screenwidth() - win_w) // 2
        sy = (captcha_window.winfo_screenheight() - win_h) // 2
        captcha_window.geometry(f"{win_w}x{win_h}+{sx}+{sy}")
        captcha_window.deiconify()
        
        frame = ttk.Frame(captcha_window, padding="15 12")
        frame.pack(fill=tk.BOTH, expand=True)
        
        ttk.Label(frame, text="🔐 安全验证", font=("Arial", 11, "bold")).pack(pady=(0, 8))
        
        # 生成随机算术题作为验证码（加减乘除，100以内）
        import random
        operations = [
            ('+', lambda a, b: a + b),
            ('-', lambda a, b: a - b),
            ('×', lambda a, b: a * b),
            ('÷', lambda a, b: a // b if b != 0 and a % b == 0 else None)
        ]
        
        def generate_question():
            while True:
                op_symbol, op_func = random.choice(operations)
                if op_symbol == '÷':
                    # 除法：确保能整除
                    divisor = random.randint(2, 10)
                    quotient = random.randint(2, 10)
                    num1 = divisor * quotient
                    num2 = divisor
                elif op_symbol == '-':
                    # 减法：确保结果为正数
                    num1 = random.randint(10, 99)
                    num2 = random.randint(1, num1)
                else:
                    # 加法和乘法
                    if op_symbol == '×':
                        num1 = random.randint(2, 12)
                        num2 = random.randint(2, 12)
                    else:
                        num1 = random.randint(1, 99)
                        num2 = random.randint(1, 99)
                
                result = op_func(num1, num2)
                if result is not None and 0 <= result <= 100:
                    return num1, num2, op_symbol, result
        
        num1, num2, op_symbol, correct_answer = generate_question()
        
        # 算式 + 输入框 + 换一题 在同一行
        qa_frame = ttk.Frame(frame)
        qa_frame.pack(pady=8)
        
        question_label = tk.Label(
            qa_frame,
            text=f"{num1} {op_symbol} {num2} = ",
            font=("Arial", 15, "bold"),
            fg="#2c3e50"
        )
        question_label.pack(side=tk.LEFT)
        
        answer_entry = ttk.Entry(qa_frame, font=("Arial", 13), width=6, justify=tk.CENTER)
        answer_entry.pack(side=tk.LEFT, padx=(2, 6))
        answer_entry.focus()
        
        def refresh_captcha():
            """刷新验证码"""
            nonlocal num1, num2, op_symbol, correct_answer
            num1, num2, op_symbol, correct_answer = generate_question()
            question_label.config(text=f"{num1} {op_symbol} {num2} = ")
            answer_entry.delete(0, tk.END)
            answer_entry.focus()
        
        ttk.Button(qa_frame, text="换一题", command=refresh_captcha, width=6).pack(side=tk.LEFT)
        
        def do_login():
            """执行登录"""
            # 验证答案
            try:
                user_answer = int(answer_entry.get().strip())
            except ValueError:
                self._message('showwarning', "提示", "Notice", "请输入有效的数字！", "Enter a valid number.", parent=captcha_window)
                return
            
            # 验证算术题答案
            if user_answer != correct_answer:
                self._message('showerror', "错误", "Error", "验证码错误，请重试！", "Incorrect answer. Try again.", parent=captcha_window)
                refresh_captcha()
                return
            
            captcha_window.destroy()
            
            snapshot = {'host': host, 'username': username, 'password': password}
            request = self._login_request = object()

            def _login():
                try:
                    token = self._login_token(snapshot)
                except (OSError, ValueError, RuntimeError) as error:
                    self._post_ui(self._finish_login, request, snapshot, '', error)
                else:
                    self._post_ui(self._finish_login, request, snapshot, token, None)
            
            threading.Thread(target=_login, daemon=True).start()
        
        btn_frame = ttk.Frame(frame)
        btn_frame.pack(pady=(10, 0))
        
        ttk.Button(btn_frame, text="✓ 登录", command=do_login, width=10).pack(side=tk.LEFT, padx=8)
        ttk.Button(btn_frame, text="✗ 取消", command=captcha_window.destroy, width=10).pack(side=tk.LEFT, padx=8)
        refresh_widget_texts(captcha_window, self.i18n)
        
        answer_entry.bind('<Return>', lambda e: do_login())

    def _finish_login(self, request, snapshot, token, error):
        if request is not self._login_request:
            return
        self._login_request = None
        account = self._account_key(snapshot)
        if self.quitting or account != self._form_account() or snapshot['password'] != self.password_entry.get().strip():
            return
        if error is not None:
            self._report_service_error(error)
            return
        self.config.update(snapshot, jwt_token=token, jwt_identity=list(account))
        self.save_config(backup=False)
        self._update_login_status()
        self.starfire_log(self._text("✓ 登录成功", "✓ Signed in"), 'green')
        self.fetch_income_data()
        self.fetch_membership_data()
    
    def fetch_income_data(self):
        """获取用户收益数据"""
        account = self._form_account()
        jwt_token = self._jwt_for(self.config) if account == self._account_key(self.config) else ''
        host, _ = account
        
        if not jwt_token:
            self._message('showwarning', "提示", "Notice", "请先登录！", "Sign in first.")
            return
        
        is_valid, err_msg = validate_host(host)
        if not is_valid:
            self._message('showwarning', "提示", "Notice", "服务器地址格式错误: {error}\n\n正确格式示例:\n• http://111.228.58.164\n• https://chat.example.com\n• http://123.12.1.123:8080", "Invalid server URL: {error}\n\nExamples:\n• http://111.228.58.164\n• https://chat.example.com\n• http://123.12.1.123:8080", error=err_msg)
            return
        
        def _fetch():
            try:
                import urllib.request
                
                base_url = f"http://{host}" if not host.startswith('http') else host
                headers = {'Authorization': f'Bearer {jwt_token}'}

                total_req = urllib.request.Request(f"{base_url}/api/user/income/total", headers=headers)
                with urllib.request.urlopen(total_req, timeout=10) as response:
                    total_result = json.loads(response.read().decode('utf-8'))

                latest_req = urllib.request.Request(f"{base_url}/api/user/income?page=1&size=1", headers=headers)
                with urllib.request.urlopen(latest_req, timeout=10) as response:
                    latest_result = json.loads(response.read().decode('utf-8'))

                total_revenue = float(total_result.get('total_income', 0))
                data_list = latest_result.get('data', [])
                latest_revenue = calculate_income_record(data_list[0]) if data_list else 0.0

                def _update():
                    if account != self._form_account() or jwt_token != self._jwt_for(self.config) or self.quitting:
                        return
                    self.total_income = total_revenue
                    self.total_income_label.config(text=f"{total_revenue:.6f} ¥")
                    self.latest_income_label.config(text=f"{latest_revenue:.6f} ¥")
                    self.starfire_log(
                        self._text(
                            "✓ 已刷新收益，总收益: {total:.6f} ¥",
                            "✓ Earnings refreshed. Total: {total:.6f} ¥",
                            total=total_revenue
                        ),
                        "green"
                    )

                self._post_ui(_update)
                        
            except Exception as e:
                error_msg = f"获取收益失败: {str(e)}"
                self._post_ui(self.starfire_log, f"❌ {error_msg}", "red")
        
        threading.Thread(target=_fetch, daemon=True).start()

    def _membership_identity(self):
        config = self._applied.config if self._applied else self.config
        account = self._account_key(config) if self._applied else self._form_account()
        return account, self._jwt_for(config) if account == self._account_key(config) else ''

    def fetch_membership_data(self):
        identity = self._membership_identity()
        account, jwt = identity
        if self._membership_scope != account:
            self._membership_scope, self._membership_cap = account, None
            self.membership_label.config(text='—')
            self.membership_expire_label.config(text='—')
            self.conn_label.config(text='—')
            self._conn_current = 0
            self._update_conn_slider(100)
            self._update_pool_status()
        if self.quitting or not jwt or (self._membership_request and self._membership_request[0] == identity):
            return
        request = self._membership_request = (identity, object())

        def fetch():
            try:
                req = Request(f"{account[0]}/api/user/membership", headers={'Authorization': f'Bearer {jwt}'})
                with urlopen(req, timeout=10) as response:
                    result = json.load(response)
                if not isinstance(result, dict):
                    raise ValueError('Invalid membership response')
                cap = int(result['max_connections'])
                usage = int(result.get('usage_percent', 0))
                current = int(result.get('current_connections', 0))
            except (OSError, KeyError, TypeError, ValueError) as error:
                self._post_ui(self._finish_membership, request, None, error)
            else:
                self._post_ui(self._finish_membership, request, (result, cap, usage, current), None)

        threading.Thread(target=fetch, daemon=True).start()

    def _finish_membership(self, request, result, error):
        if request is not self._membership_request:
            return
        self._membership_request = None
        if self.quitting or request[0] != self._membership_identity():
            return
        if error is not None:
            print(f"获取会员信息失败: {error}")
            return
        data, cap, usage, current = result
        membership = data.get('contributor_membership', 'normal')
        name = {'normal': self._text("普通会员", "Normal"), 'vip': self._text("VIP 会员", "VIP"),
                'svip': self._text("SVIP 会员", "SVIP")}.get(membership, membership)
        expires = data.get('contributor_expire_at')
        self.membership_label.config(text=name)
        self.membership_expire_label.config(text=expires[:10] if expires else self._text("未开通", "Not activated"))
        self.conn_label.config(text=f'{current}/{cap} ({usage}%)' if cap > 0 else f'{current}/∞',
                               foreground='red' if usage >= 90 else 'orange' if usage >= 70 else 'green')
        self._membership_cap = cap if cap > 0 else None
        self._conn_current = current
        self._update_conn_slider(cap if cap > 0 else 100)
        self._update_pool_status()

    def start_membership_refresh(self):
        """独立定时刷新会员/连接池信息（不依赖模型模式）"""
        def _refresh():
            self.fetch_membership_data()
            self.root.after(5000, _refresh)
        self.root.after(1000, _refresh)

    # ============ 连接池进度条式滑块 ============
    # 粗条轨道显示当前用量（填充比例 = 当前连接数/最大连接数），
    # 滑块手柄位置 = 用户设置的最大连接数（0 ~ 会员上限，不超过会员限制）。

    def _conn_bar_geometry(self):
        """计算进度条轨道几何：返回 (x0, x1, y0, y1, handle_w)"""
        w = self.conn_bar.winfo_width()
        h = int(self.conn_bar['height'])
        if w <= 1:
            w = 200
        x0, x1 = 4, w - 4
        y0, y1 = 6, h - 6
        return x0, x1, y0, y1, 12

    def _draw_conn_bar(self):
        """绘制进度条式滑块：轨道 + 用量填充 + 滑块手柄 + 拖动数值提示。"""
        try:
            if not hasattr(self, 'conn_bar'):
                return
            c = self.conn_bar
            c.delete("all")
            x0, x1, y0, y1, hw = self._conn_bar_geometry()
            span = max(1, x1 - x0)

            upper = max(1, self._conn_upper)
            slider_val = self.config['max_connections']
            hx = x0 + span * min(upper, slider_val) / upper

            # 轨道（粗条）
            c.create_rectangle(x0, y0, x1, y1, fill="#E5E7EB", outline="#9CA3AF", width=1)
            # 用量填充（当前连接数 / 最大连接数）
            cur = max(0, min(self._conn_current, upper))
            fill_w = span * cur / float(upper)
            if fill_w > 0:
                ratio = cur / float(upper)
                color = "#EF4444" if ratio >= 0.9 else ("#F59E0B" if ratio >= 0.7 else "#10B981")
                c.create_rectangle(x0, y0, x0 + fill_w, y1, fill=color, outline="")
            # 滑块手柄（竖条）
            c.create_rectangle(hx - hw / 2, y0 - 3, hx + hw / 2, y1 + 3,
                               fill="#2563EB", outline="#1D4ED8", width=1)
            # 拖动/悬停时在手柄上方显示当前数值气泡
            if self._conn_drag_value is not None:
                self._draw_conn_value_bubble(c, hx, y0, self._conn_drag_value)
        except Exception:
            pass

    def _draw_conn_value_bubble(self, canvas, hx, y0, slider_val):
        """在手柄上方绘制数值气泡（拖动时实时显示滑块代表的连接数）。"""
        try:
            text = self._text("自动", "Auto") if slider_val == 0 else str(slider_val)
            # 气泡背景（圆角矩形用普通矩形近似）
            bw, bh = 34, 16
            bx, by = hx - bw / 2, y0 - bh - 6
            if by < 0:
                by = 0
            canvas.create_rectangle(bx, by, bx + bw, by + bh,
                                    fill="#2563EB", outline="#1D4ED8", width=1)
            canvas.create_text(bx + bw / 2, by + bh / 2,
                               text=text, fill="white",
                               font=("Arial", 8, "bold"))
        except Exception:
            pass

    def _conn_bar_value_from_x(self, x):
        """把画布 x 坐标换算为最大连接数值（0 ~ 会员上限，四舍五入）。"""
        try:
            x0, x1, _, _, _ = self._conn_bar_geometry()
            span = max(1, x1 - x0)
            ratio = max(0.0, min(1.0, (x - x0) / float(span)))
            upper = max(1, self._conn_upper)
            return int(round(ratio * upper))
        except Exception:
            return 0

    def _on_conn_bar_press(self, event):
        """点击进度条：立即把滑块移到点击位置，并显示数值气泡。"""
        try:
            val = self._conn_bar_value_from_x(event.x)
            self.config['max_connections'] = val
            self._conn_drag_value = val
            self._draw_conn_bar()
            self._update_pool_status()
        except Exception:
            pass

    def _on_conn_bar_drag(self, event):
        """拖动滑块：实时更新位置与数值气泡（不超过会员上限）。"""
        try:
            val = self._conn_bar_value_from_x(event.x)
            self.config['max_connections'] = val
            self._conn_drag_value = val
            self._draw_conn_bar()
            self._update_pool_status()
        except Exception:
            pass

    def _on_conn_bar_release(self, event):
        """松开滑块：隐藏数值气泡，发送最终配置。"""
        try:
            self._conn_drag_value = None
            self._draw_conn_bar()
            self._save_pool_preference()
        except Exception:
            pass

    def _on_conn_bar_hover(self, event):
        """悬停在进度条上：显示鼠标位置对应的连接数气泡（拖动中不覆盖）。"""
        try:
            if self._conn_drag_value is not None:
                return  # 拖动中气泡由 drag 逻辑控制
            val = self._conn_bar_value_from_x(event.x)
            self._conn_drag_value = val
            self._draw_conn_bar()
        except Exception:
            pass

    def _on_conn_bar_leave(self, event):
        """鼠标离开进度条：隐藏悬停气泡。"""
        try:
            if self._conn_drag_value is not None:
                self._conn_drag_value = None
                self._draw_conn_bar()
        except Exception:
            pass

    def _update_conn_slider(self, max_conn):
        self._conn_upper = max(1, max_conn)
        self._draw_conn_bar()

    def _save_pool_preference(self):
        self.save_config(backup=False)
        if (applied := self._editable_registration()) is not None:
            self._apply_live_configuration(applied, ('max_connections',), 'max_connections')
        self._update_pool_status()

    def _editable_registration(self):
        applied = self._applied
        if (applied is None or self.user_stopped or self.quitting or self._service_cancel is not None
                or self._account_key(applied.config) != self._form_account()
                or applied.mode != self.model_mode_var.get()):
            return None
        config = {**self.config, 'model_mode': self.model_mode_var.get(),
                  'ollama_managed': self.ollama_managed_var.get(),
                  'ollama_num_parallel': self.ollama_num_parallel_entry.get().strip() or '1'}
        try:
            if self._ollama_settings(config) == (applied.endpoint, applied.parallel):
                return applied
        except ValueError:
            pass  # The pending value is already reported by the pool status label.
        return None

    def _cache_node_configuration(self, settings):
        messages = {}
        if settings.mode == 'proxy':
            messages['proxy_backends'] = tcp_config_message('proxy_backends', settings.config['proxy_backends'])
        messages['model_prices'] = tcp_config_message('model_prices', model_price_payload(settings.config))
        messages['max_connections'] = tcp_config_message('max_connections', {'max_connections': settings.pool})
        self._node_messages = messages

    def _apply_live_configuration(self, applied, fields, kind):
        config = {**applied.config, **{field: deepcopy(self.config[field]) for field in fields}}
        kinds = [kind]
        try:
            if kind == 'proxy_backends':
                config['proxy_backends'] = self.get_proxy_backends(enabled_only=True, config=config)
                if 'registered_models' in fields:
                    self._select_registration_models(config)
                    if model_price_payload(config) != model_price_payload(applied.config):
                        kinds.append('model_prices')
            elif kind == 'model_prices' and applied.parallel:
                # A managed node keeps its warmed selection until the next start.
                config['registered_models'] = applied.config['registered_models']
                config['model_engines'] = applied.config['model_engines']
            elif kind == 'model_prices':
                self._select_registration_models(config)
            settings = replace(applied, config=config)
            if settings == applied:
                return True
            self._cache_node_configuration(settings)
        except ValueError as error:
            self._report_service_error(error)
            return False
        self._applied = settings
        # Cache the complete snapshot first so a reconnect can replay even a partial send.
        return all(self.tcp_server.send_to_all_clients(self._node_messages[k], self._process_generation)
                   for k in kinds)

    @staticmethod
    def _request_token(request: Request) -> str:
        with urlopen(request, timeout=10) as response:
            result = json.load(response)
        token = result.get('token') if isinstance(result, dict) else None
        if not isinstance(token, str) or not token:
            raise RuntimeError('The server did not return a token.')
        return token

    @classmethod
    def _login_token(cls, config) -> str:
        host, username = cls._account_key(config)
        password = config.get('password', '')
        if not host or not username or not password:
            raise ValueError('Server, username and password are required to sign in.')
        data = json.dumps({'username': username, 'password': password, 'captcha': True}).encode('utf-8')
        return cls._request_token(Request(f'{host}/api/login', data=data, headers={'Content-Type': 'application/json'}))

    @classmethod
    def get_register_token(cls, config, cancelled: threading.Event) -> tuple[str, str]:
        host, _ = cls._account_key(config)
        jwt = cls._jwt_for(config)
        if not jwt:
            raise ValueError('Sign in to this server and account first.')

        def request(jwt_token):
            return cls._request_token(Request(f'{host}/api/user/register-token', data=b'',
                                              headers={'Authorization': f'Bearer {jwt_token}'}))

        if cancelled.is_set():
            return '', jwt
        try:
            return request(jwt), jwt
        except HTTPError as error:
            if error.code != 401:
                raise
            error.close()
        if cancelled.is_set():
            return '', jwt
        jwt = cls._login_token(config)
        return ('' if cancelled.is_set() else request(jwt)), jwt

    def _remember_registration_jwt(self, jwt):
        applied = self._applied
        if not applied or not jwt or jwt == self._jwt_for(applied.config):
            return
        account = self._account_key(applied.config)
        previous = self._jwt_for(applied.config)
        self._applied = replace(applied, config={**applied.config, 'jwt_token': jwt, 'jwt_identity': list(account)})
        if account == self._form_account() == self._account_key(self.config) and self._jwt_for(self.config) == previous:
            self.config.update(jwt_token=jwt, jwt_identity=list(account))
            self.save_config(backup=False)
        self.fetch_membership_data()

    def open_model_price_window(self):
        """打开模型配置窗口"""
        if self.model_price_window is not None:
            self.model_price_window.lift()
            return
        self._model_price_rows = []
        # 创建新窗口
        price_window = tk.Toplevel(self.root)
        price_window.title(self._text("模型配置", "Model Configuration"))
        price_window.transient(self.root)
        
        # 居中显示
        pw_w, pw_h = 980, 560
        price_window.withdraw()
        price_window.update_idletasks()
        px = (price_window.winfo_screenwidth() - pw_w) // 2
        py = (price_window.winfo_screenheight() - pw_h) // 2
        price_window.geometry(f"{pw_w}x{pw_h}+{px}+{py}")
        price_window.deiconify()

        # 记录窗口实例
        self.model_price_window = price_window
        
        # 顶部说明
        info_frame = ttk.Frame(price_window, padding="10")
        info_frame.pack(fill=tk.X)
        ttk.Label(
            info_frame,
            text=self._text(
                "请选择要注册的模型。托管模式会在注册前加载所选对话模型，外部模式请先运行模型。",
                "Select models to register. Managed mode loads selected chat models before registration. In external mode, run chat models first."
            ),
            foreground="blue",
            font=("Arial", 9),
            wraplength=650
        ).pack(anchor=tk.W)
        
        # 按钮区域
        button_frame = ttk.Frame(price_window, padding="10")
        button_frame.pack(fill=tk.X)
        
        ttk.Button(
            button_frame,
            text=self._text("🔄 刷新模型", "🔄 Refresh Models"),
            command=lambda: self.refresh_model_price_list(tree)
        ).pack(side=tk.LEFT, padx=5)
        
        ttk.Button(
            button_frame,
            text=self._text("💾 保存模型配置", "💾 Save Configuration"),
            command=lambda: self.save_all_model_prices(tree, price_window)
        ).pack(side=tk.LEFT, padx=5)
        ttk.Button(
            button_frame,
            text=self._text("注册选中", "Register Selected"),
            command=lambda: self.set_model_rows_registered(tree, True)
        ).pack(side=tk.LEFT, padx=(15, 5))
        ttk.Button(
            button_frame,
            text=self._text("取消注册选中", "Unregister Selected"),
            command=lambda: self.set_model_rows_registered(tree, False)
        ).pack(side=tk.LEFT, padx=5)
        ttk.Button(
            button_frame,
            text=self._text("全部注册", "Register All"),
            command=lambda: self.set_model_rows_registered(tree, True, all_rows=True)
        ).pack(side=tk.LEFT, padx=(15, 5))
        ttk.Button(
            button_frame,
            text=self._text("全部取消", "Clear All"),
            command=lambda: self.set_model_rows_registered(tree, False, all_rows=True)
        ).pack(side=tk.LEFT, padx=5)
        
        # 搜索与过滤区域
        search_frame = ttk.Frame(price_window, padding="10")
        search_frame.pack(fill=tk.X)
        ttk.Label(search_frame, text=self._text("🔍 搜索:", "🔍 Search:")).pack(side=tk.LEFT, padx=(0, 5))
        self.model_price_search_var = tk.StringVar()
        search_entry = ttk.Entry(search_frame, textvariable=self.model_price_search_var)
        search_entry.pack(side=tk.LEFT, fill=tk.X, expand=True)
        # 仅显示已注册的过滤开关
        self.model_price_show_registered_only = tk.BooleanVar(value=False)
        ttk.Checkbutton(
            search_frame,
            text=self._text("仅显示已注册", "Registered only"),
            variable=self.model_price_show_registered_only,
            command=lambda: self.filter_model_price_tree(tree)
        ).pack(side=tk.LEFT, padx=(15, 0))
        # 输入实时过滤
        self.model_price_search_var.trace_add('write', lambda *a: self.filter_model_price_tree(tree))

        # 模型列表区域
        list_frame = ttk.Frame(price_window, padding="10")
        list_frame.pack(fill=tk.BOTH, expand=True)

        # 创建表格
        columns = ("注册", "模型名称", "引擎", "输入价格(¥/M)", "输出价格(¥/M)", "缓存输入价格(¥/M)", "价格状态")
        tree = ttk.Treeview(list_frame, columns=columns, show="headings", height=15, selectmode='extended')
        
        tree.heading("注册", text="注册")
        tree.heading("模型名称", text="模型名称")
        tree.heading("引擎", text="引擎")
        tree.heading("输入价格(¥/M)", text="输入价格(¥/M)")
        tree.heading("输出价格(¥/M)", text="输出价格(¥/M)")
        tree.heading("缓存输入价格(¥/M)", text="缓存输入价格(¥/M)")
        tree.heading("价格状态", text="价格状态")
        
        tree.column("注册", width=70, anchor=tk.CENTER)
        tree.column("模型名称", width=220)
        tree.column("引擎", width=80, anchor=tk.CENTER)
        tree.column("输入价格(¥/M)", width=120, anchor=tk.CENTER)
        tree.column("输出价格(¥/M)", width=120, anchor=tk.CENTER)
        tree.column("缓存输入价格(¥/M)", width=140, anchor=tk.CENTER)
        tree.column("价格状态", width=110, anchor=tk.CENTER)
        
        scrollbar = ttk.Scrollbar(list_frame, orient=tk.VERTICAL, command=tree.yview)
        tree.configure(yscrollcommand=scrollbar.set)
        
        tree.pack(side=tk.LEFT, fill=tk.BOTH, expand=True)
        scrollbar.pack(side=tk.RIGHT, fill=tk.Y)
        
        # 单击编辑（直接在单元格内编辑）
        tree.bind('<Button-1>', lambda e: self.edit_model_price_inline(tree, e, price_window))
        
        # 记录表格引用
        self.model_price_tree = tree

        price_headings = {
            "注册": "Register",
            "模型名称": "Model",
            "引擎": "Engine",
            "输入价格(¥/M)": "Input Price (¥/M)",
            "输出价格(¥/M)": "Output Price (¥/M)",
            "缓存输入价格(¥/M)": "Cached Input (¥/M)",
            "价格状态": "Price Status",
        }
        if self.i18n.language == 'en_US':
            for column, text in price_headings.items():
                tree.heading(column, text=text)
        refresh_widget_texts(price_window, self.i18n)

        # 加载模型列表
        self.refresh_model_price_list(tree)

        # 关闭窗口时自动保存并发送
        def on_close():
            if not self.save_all_model_prices(tree, price_window, auto=True):
                return
            self._price_request = None
            self._model_price_rows = []
            self.model_price_tree = None
            self.model_price_window = None
            price_window.destroy()
        price_window.protocol("WM_DELETE_WINDOW", on_close)

    def set_model_rows_registered(self, tree, registered, all_rows=False):
        rows = self._model_price_rows if all_rows else tree.selection()
        if not rows:
            return
        status = self._text("已选择", "Selected") if registered else self._text("未选择", "Not selected")
        tag = 'registered' if registered else 'unregistered'
        for item in rows:
            values = list(tree.item(item)['values'])
            values[0] = status
            configured = 'configured' in tree.item(item, 'tags')
            tree.item(item, values=values, tags=(tag, 'configured') if configured else (tag,))
        # 注册状态变化后重新过滤（"仅显示已注册"开关可能需要更新可见性）
        self.filter_model_price_tree(tree)

    def filter_model_price_tree(self, tree):
        """根据搜索框和"仅显示已注册"开关过滤模型列表"""
        keyword = self.model_price_search_var.get().strip().lower() if hasattr(self, 'model_price_search_var') else ''
        registered_only = self.model_price_show_registered_only.get() if hasattr(self, 'model_price_show_registered_only') else False
        for item in self._model_price_rows:
            values = tree.item(item)['values']
            model_name = str(values[1]).lower()
            is_registered = 'registered' in tree.item(item, 'tags')

            match_keyword = keyword in model_name
            match_filter = (not registered_only) or is_registered

            if match_keyword and match_filter:
                tree.reattach(item, '', tk.END)
            else:
                tree.detach(item)
    
    def refresh_model_price_list(self, tree):
        request = self._price_request = object()
        revision = self._inventory_revision
        config, owned = self._inventory_settings()

        def refresh():
            models, _, errors = self._read_inventory(config, owned)
            self._post_ui(self._render_model_price_list, revision, request, tree, config, models, errors)

        threading.Thread(target=refresh, daemon=True).start()

    def _clear_model_price_rows(self, *, sync=False):
        tree = self.model_price_tree
        if tree is None:
            return True
        if self._model_price_rows and not self.save_all_model_prices(tree, self.model_price_window, auto=True, sync=sync):
            return False
        self._discard_model_price_rows()
        return True

    def _discard_model_price_rows(self):
        tree = self.model_price_tree
        if self._model_price_rows:
            tree.delete(*self._model_price_rows)
            self._model_price_rows = []
        for widget in tree.winfo_children():
            widget.destroy()  # Inline editors belong to rows that have just been replaced.

    def _render_model_price_list(self, revision, request, tree, config, models, errors):
        if (self.quitting or revision != self._inventory_revision or request is not self._price_request
                or tree is not self.model_price_tree):
            return
        self._price_request = None
        if not self._clear_model_price_rows(sync=True):
            return
        self._log_inventory_errors(errors)

        models_dict = {}
        for engine, entries in models.items():
            for name in entries:
                models_dict.setdefault(name, engine)
        registered_models = set(self.config.get('registered_models', []))
        for name in registered_models:
            engine = model_engine(self.config, name, models_dict.get(name, ''))
            if self._engine_in_mode(config, engine):
                models_dict[name] = engine
        
        # 获取已保存的价格配置（确保是同一个引用，便于就地更新）
        model_prices = self.config.setdefault('model_prices', {})

        # 全局默认价格（确保为字符串，便于显示）
        # 强制使用 3.8 和 8.3 作为默认值，忽略配置文件中的旧全局设置
        default_ippm = '3.8'
        default_oppm = '8.3'
        default_cippm = '1.0'

        selected_text = self._text("已选择", "Selected")
        not_selected_text = self._text("未选择", "Not selected")

        # 填充数据
        for model, engine in sorted(models_dict.items()):
            entry = model_prices.get(model, {})
            if entry.get('engine', engine) != engine:
                entry = {}

            ippm = str(entry.get('ippm', default_ippm)) if entry else default_ippm
            oppm = str(entry.get('oppm', default_oppm)) if entry else default_oppm
            cippm = str(entry.get('cippm', default_cippm)) if entry else default_cippm

            if not ippm:
                ippm = default_ippm
            if not oppm:
                oppm = default_oppm
            if not cippm:
                cippm = default_cippm

            is_registered = model in registered_models and model_engine(self.config, model, engine) == engine
            registration = selected_text if is_registered else not_selected_text
            price_status = self._text("已设置", "Configured") if entry else self._text("默认，请设置", "Default - review")
            # 用 tag 标记注册状态，便于着色和过滤
            tag = 'registered' if is_registered else 'unregistered'
            item = tree.insert('', tk.END, values=(registration, model, engine, ippm, oppm, cippm, price_status),
                               tags=(tag, 'configured') if entry else (tag,))
            self._model_price_rows.append(item)

        # 配置行颜色：已注册=浅绿底深绿字，未注册=浅灰底灰字
        tree.tag_configure('registered', background='#D1FAE5', foreground='#065F46')
        tree.tag_configure('unregistered', background='#F3F4F6', foreground='#6B7280')

        # 刷新后重新应用过滤
        self.filter_model_price_tree(tree)
        self.starfire_log(self._text('模型配置已列出 {n} 个模型。', 'Model Configuration lists {n} models.', n=len(models_dict)),
                          None if models_dict else 'orange')
    
    def edit_model_price_inline(self, tree, event, parent_window):
        """在单元格内直接编辑模型价格"""
        region = tree.identify("region", event.x, event.y)
        if region != "cell":
            return
        
        column = tree.identify_column(event.x)
        row_id = tree.identify_row(event.y)
        
        # 仅价格列允许编辑
        if not row_id or column not in ("#4", "#5", "#6"):
            return
        
        # 获取单元格位置
        bbox = tree.bbox(row_id, column)
        if not bbox:
            return
        
        # 获取当前值
        values = list(tree.item(row_id)['values'])
        col_index = int(column[1:]) - 1
        current_value = str(values[col_index])
        
        # 创建编辑输入框（直接覆盖在单元格上）
        edit_entry = ttk.Entry(tree, width=15)
        edit_entry.insert(0, current_value)
        edit_entry.select_range(0, tk.END)
        edit_entry.focus()
        
        # 将输入框放置在单元格位置，缩短宽度为确认按钮留空间
        btn_w = 24
        entry_w = bbox[2] - btn_w - 2
        edit_entry.place(x=bbox[0], y=bbox[1], width=max(entry_w, 40), height=bbox[3])
        
        # 确认按钮（用 Frame+Label 模拟，跨平台颜色一致，避免 macOS tk.Button 忽略 bg/fg）
        confirm_btn = tk.Frame(
            tree, bg="#4CAF50", bd=0, cursor="hand2"
        )
        confirm_btn_label = tk.Label(
            confirm_btn, text="✓", font=("Arial", 9, "bold"),
            bg="#4CAF50", fg="white", cursor="hand2",
            padx=2, pady=0,
        )
        confirm_btn_label.pack(fill=tk.BOTH, expand=True)
        confirm_btn.place(x=bbox[0] + max(entry_w, 40) + 2, y=bbox[1], width=btn_w, height=bbox[3])
        
        def save_edit(event=None):
            new_value = edit_entry.get().strip()
            if not valid_model_price(new_value):
                self._message('showerror', "错误", "Error", "请输入有限的非负价格。", "Enter a finite, non-negative price.", parent=parent_window)
                edit_entry.focus()
                return
            current = list(tree.item(row_id, 'values'))
            current[col_index] = new_value
            current[6] = self._text("已设置", "Configured")
            tags = set(tree.item(row_id, 'tags')) | {'configured'}
            tree.item(row_id, values=current, tags=tuple(tags))
            confirm_btn.destroy()
            edit_entry.destroy()
        
        def cancel_edit(event=None):
            confirm_btn.destroy()
            edit_entry.destroy()
        
        confirm_btn_label.bind("<Button-1>", lambda e: save_edit())
        confirm_btn.bind("<Button-1>", lambda e: save_edit())

        # 绑定事件
        edit_entry.bind('<Return>', save_edit)
        edit_entry.bind('<Escape>', cancel_edit)
    
    def _collect_model_prices(self, tree, window):
        prices = dict(self.config.get('model_prices', {}))
        engines = dict(self.config.get('model_engines', {}))
        selected = dict.fromkeys(self.config.get('registered_models', []))
        selected_count = 0
        for item in self._model_price_rows:
            _, name, engine, ippm, oppm, cippm, _ = map(str, tree.item(item, 'values'))
            tags = tree.item(item, 'tags')
            registered = 'registered' in tags
            saved_engine = model_engine(self.config, name, engine)
            if 'configured' in tags and (registered or name not in selected or saved_engine == engine):
                if not all(map(valid_model_price, (ippm, oppm, cippm))):
                    self._message('showerror', '错误', 'Error', '{model} 的价格必须为有限非负数。',
                                  '{model} requires finite, non-negative prices.', parent=window, model=name)
                    return None
                prices[name] = {**prices.get(name, {}), 'engine': engine, 'ippm': ippm, 'oppm': oppm, 'cippm': cippm}
            elif registered and prices.get(name, {}).get('engine', engine) != engine:
                prices.pop(name)
            if registered:
                selected[name] = None
                engines[name] = engine
                selected_count += 1
            elif saved_engine == engine:
                selected.pop(name, None)

        return {'registered_models': list(selected), 'model_prices': prices, 'model_engines': engines}, selected_count

    def save_all_model_prices(self, tree, window, auto=False, *, sync=True):
        result = self._collect_model_prices(tree, window)
        if not result:
            return False
        fields, selected_count = result
        changed = any(self.config.get(key) != value for key, value in fields.items())
        if changed:
            self.config.update(fields)
            self.save_config(backup=not auto)
        applied = self._editable_registration() if sync and self._model_price_rows else None
        if applied is not None:
            self._apply_live_configuration(applied, fields, 'model_prices')
        if changed or not auto:
            notice = self._text('已保存模型配置，当前列表选择 {n} 个模型。', 'Model configuration saved. {n} models selected in this list.', n=selected_count)
            if self.model_mode_var.get() == 'ollama' and self.ollama_managed_var.get():
                notice += self._text(' 下次启动算力注册时自动预热所选对话模型。', ' Selected chat models warm up next time registration starts.')
            self.starfire_log(notice, 'green')
            if not auto:
                self._message('showinfo', '成功', 'Success', '{notice}', '{notice}', parent=window, notice=notice)
        return True

    def on_closing(self):
        if self.quitting:
            return
        response = self._message(
            'askyesnocancel', '关闭窗口', 'Close Window',
            '是 = 最小化，保持后台运行\n否 = 停止算力注册并退出\n取消 = 返回窗口',
            'Yes = Minimize and keep running\nNo = Stop registration and quit\nCancel = Return to the window',
            parent=self.root,
        )
        if response is True:
            self._minimize_to_tray()
        elif response is False:
            self._do_real_quit()

    def _minimize_to_tray(self):
        if self.tray_icon is not None and self._tray_ready.is_set():
            try:
                self.tray_icon.visible = True
                if _tray_icon_registered(self.tray_icon):
                    self.root.withdraw()
                    return
                self.tray_icon.visible = False
                self.starfire_log(self._text('托盘图标不可用，窗口将最小化到任务栏。',
                                             'Tray icon unavailable. Minimizing to the taskbar.'), 'orange')
            except (OSError, RuntimeError, ValueError, tk.TclError) as error:
                self.starfire_log(self._text('无法最小化到托盘：{error}', 'Could not minimize to tray: {error}', error=error), 'orange')
        self.root.iconify()

    def _restore_from_tray(self):
        if self.quitting:
            return
        self.root.deiconify()
        self.root.lift()
        self.root.focus_force()
        if self.tray_icon is not None:
            self.tray_icon.visible = False

    def _tray_stopped(self):
        self.tray_icon = None
        if not self.quitting and self.root.state() == 'withdrawn':
            self.root.deiconify()
            self.root.iconify()

    def _do_real_quit(self):
        if self.quitting:
            return
        self.quitting = True
        self.stop_starfire()

    def _finish_quit(self):
        self._closed = True
        self.tcp_server.stop()
        try:
            if self.tray_icon is not None:
                self.tray_icon.stop()
        finally:
            self.root.destroy()

    def setup_tray_icon(self):
        """创建系统托盘图标（macOS 自动禁用）"""
        if platform.system() == "Darwin":
            self.starfire_log("📌 macOS 上系统托盘功能已禁用（使用 Dock 图标）", "orange")
            self.tray_icon = None
            return

        if not TRAY_AVAILABLE:
            return

        # 加载或生成托盘图标
        image = None
        icon_path = get_resource_path("icon.ico")
        if os.path.exists(icon_path):
            try:
                image = PILImage.open(icon_path)
            except Exception:
                image = None
        if image is None:
            # 降级：用 Pillow 绘制一个简单的橙色圆形图标
            try:
                size = 64
                image = PILImage.new('RGBA', (size, size), (255, 255, 255, 0))
                draw = PILImageDraw.Draw(image)
                draw.ellipse([4, 4, size - 4, size - 4], fill='#FF4500', outline='#FF6347', width=4)
                draw.polygon(
                    [(32, 14), (38, 28), (54, 28), (42, 38), (47, 54),
                     (32, 44), (17, 54), (22, 38), (10, 28), (26, 28)],
                    fill='#FFD700', outline='#FFA500'
                )
            except Exception:
                image = None
        if image is None:
            # Pillow 也不可用时无法创建托盘
            return

        # 托盘菜单：显示窗口 / 退出
        menu = pystray.Menu(
            pystray.MenuItem(
                self._text("显示窗口", "Show Window"),
                lambda icon, item: self._post_ui(self._restore_from_tray),
                default=True  # 双击触发
            ),
            pystray.Menu.SEPARATOR,
            pystray.MenuItem(
                self._text("退出程序", "Quit"),
                lambda icon, item: self._post_ui(self._do_real_quit)
            )
        )

        try:
            icon = pystray.Icon('StarFire_MaaS', image, self._text('StarFire MaaS 算力分享', 'StarFire MaaS'), menu)
        except (OSError, RuntimeError, ValueError) as error:
            self.starfire_log(self._text('托盘不可用：{error}', 'System tray unavailable: {error}', error=error), 'orange')
            return
        self.tray_icon = icon

        def ready(icon):
            if self._closed:
                icon.stop()
            else:
                self._tray_ready.set()

        def run_tray():
            try:
                # The default pystray setup shows the icon immediately.
                icon.run(setup=ready)
            except (OSError, RuntimeError, ValueError) as error:
                self._post_ui(self.starfire_log, self._text('托盘不可用：{error}', 'System tray unavailable: {error}', error=error), 'orange')
            finally:
                self._tray_ready.clear()
                self._post_ui(self._tray_stopped)

        threading.Thread(target=run_tray, daemon=True).start()

    def start_starfire(self):
        if not self.config.get('registered_models'):
            self._message(
                'showwarning', "请先配置模型", "Configure Models First",
                "尚未选择要注册的模型。请先点击“模型配置”，选择至少一个模型并保存。",
                "No models are selected. Open Model Configuration, select at least one model, and save."
            )
            return
        if self._service_cancel is not None or self._applied is not None or self.quitting:
            return
        try:
            self._sync_form_to_config()
            edit = None
            if self._pending_proxy_edit():
                edit = self._prepare_proxy_edit()
                if not edit:
                    return
            config = deepcopy(edit[0] if edit else self.config)
            config['host'], config['username'] = self._account_key(config)
            valid, error = validate_host(config['host'])
            if not valid:
                raise ValueError(error)
            if not self._jwt_for(config):
                raise ValueError(self._text("请先登录此服务器上的账号。", "Sign in to this account on the configured server first."))
            if not self.tcp_server.running:
                raise RuntimeError(self._text("桌面 TCP 服务未启动，请检查端口 19527。", "The desktop TCP service is unavailable. Check port 19527."))
            if config['model_mode'] not in ('ollama', 'proxy'):
                raise ValueError(self._text("请选择 Ollama 或代理模式。", "Choose Ollama or proxy mode."))
            if config['model_mode'] == 'proxy':
                backends = self.get_proxy_backends(enabled_only=True, config=config)
                for backend in backends:
                    valid, error = validate_url(backend['base_url'])
                    if not valid:
                        raise ValueError(f"{backend['name']}: {error}")
                config['proxy_backends'] = backends
            self._select_registration_models(config)
            if not config['registered_models']:
                raise ValueError(self._text('请刷新模型列表，并在「模型配置」中为当前模式选择至少一个模型。',
                                            'Refresh the model list and select at least one model for this mode in Model Configuration.'))
            endpoint, parallel = self._ollama_settings(config)
            model_price_payload(config)
            settings = RegistrationSettings('', config, endpoint, parallel)
            if settings.mode == 'proxy' and not backends and not settings.ollama_models:
                raise ValueError(self._text("请先添加并启用代理后端。", "Add and enable a proxy backend first."))
            executable = get_resource_path('starfire.exe' if os.name == 'nt' else 'starfire')
            if not Path(executable).is_file():
                raise FileNotFoundError(self._text("未找到节点程序 {path}。", "Node executable not found at {path}.", path=executable))
        except (OSError, RuntimeError, ValueError) as error:
            self._report_service_error(error)
            return
        saved = self._save_proxy_edit(edit, starting=True) if edit else self.save_config(backup=False)
        if not saved:
            self._report_service_error(self._text('无法写入配置文件。', 'Could not write the configuration file.'))
            return
        self._applied = replace(settings, executable=executable)
        self.user_stopped = False
        self.restart_attempt = 0
        self._fast_token_retry_used = False
        self.starfire_started_at = None
        self.fetch_membership_data()
        self._launch_applied()

    @staticmethod
    def _ollama_settings(config):
        if config['model_mode'] == 'ollama' and config.get('ollama_managed') is True:
            return MANAGED_URL, parse_parallel(str(config.get('ollama_num_parallel') or '1'))
        if node_engine(config) == 'openai':
            return None, 0
        return external_url(config), 0

    @staticmethod
    def _select_registration_models(config):
        config['registered_models'] = [
            name for name in config['registered_models'] if StarFireAPP._engine_in_mode(config, model_engine(config, name))
        ]

    @staticmethod
    def _engine_in_mode(config, engine):
        scope = node_engine(config)
        if engine == 'ollama':
            return scope in ('ollama', 'all')
        return scope in ('openai', 'all') and engine in PROXY_FORMATS

    def _launch_applied(self, automatic=False):
        if self._applied is None or self.user_stopped or self.quitting or self._service_cancel is not None:
            return
        self._process_generation += 1
        self._gateway_online = False
        self.starfire_log(self._text('{source} 节点准备注册，已选择 {count} 个模型。',
                                     'Preparing {source} registration with {count} selected models.',
                                     source='Proxy' if self._applied.mode == 'proxy' else 'Ollama',
                                     count=len(self._applied.config['registered_models'])))
        self._cache_node_configuration(self._applied)
        self._begin_service_action('recover' if automatic else 'register', self._launch_starfire,
                                   self._applied, self._process_generation)

    def _begin_service_action(self, action, operation, *args):
        cancelled = threading.Event()
        self._service_cancel = cancelled
        self._service_action = action
        self._inventory_revision += 1
        self._update_service_controls()

        def work():
            try:
                result = operation(cancelled, *args)
            except Exception as error:
                self._post_ui(self._finish_service_action, cancelled, None, error)
            else:
                self._post_ui(self._finish_service_action, cancelled, result, None)

        threading.Thread(target=work, daemon=True).start()

    def _finish_service_action(self, cancelled, result, error):
        if cancelled is not self._service_cancel:
            return
        action = self._service_action
        self._service_cancel = None
        self._service_action = ''

        if action == 'stop':
            if error is not None:
                self.quitting = False
                self._report_service_error(error)
                self._update_service_controls()
                return
            self._applied = None
            self.starfire_running = False
            self._gateway_online = False
            self.starfire_log(self._text('停止完成。', 'Shutdown complete.'), 'green')
            if self.quitting:
                self._finish_quit()
                return
        elif cancelled.is_set() or self.quitting or (self.user_stopped and self._applied is not None):
            if error is not None and not cancelled.is_set():
                self.starfire_log(str(error), 'red')
            self._begin_service_action('stop', self._stop_services)
            return
        elif action == 'daemon_exit':
            if error is not None:
                self._report_service_error(error)
            if self._applied is not None:
                self._schedule_starfire_restart()
        elif action in ('register', 'recover'):
            if error is not None or self.starfire_process is None:
                if action == 'recover':
                    self.starfire_log(str(error), 'red')
                    self._schedule_starfire_restart()
                else:
                    self.user_stopped = True
                    if error is not None:
                        self._report_service_error(error)
                    self._begin_service_action('stop', self._stop_services)
                    return
            else:
                self._remember_registration_jwt(result)
                self.starfire_running = True
                self.starfire_started_at = time.monotonic()
                self.starfire_log(self._text("✓ 节点进程已启动", "✓ Node process started"), 'green')
                threading.Thread(target=self._read_starfire_output,
                                 args=(self.starfire_process, self._process_generation), daemon=True).start()
        elif error is not None and not cancelled.is_set():
            self._report_service_error(error)
        elif result and not cancelled.is_set():
            name, resident = result
            self.starfire_log(self._text('✓ 已加载 {model}（保持 24 小时）', '✓ Loaded {model} (24-hour keep-alive)', model=name)
                              if resident else self._text('✓ 已卸载 {model}', '✓ Unloaded {model}', model=name), 'green')

        self._watch_owned_ollama()
        self.load_models(refresh_prices=True)
        self._probe_residency()
        self._update_service_controls()

    def _launch_starfire(self, cancelled, settings, generation):
        self._stop_node()
        api = self._prepare_ollama(settings.endpoint, settings.parallel, cancelled)
        if api is not None and settings.ollama_models and not cancelled.is_set():
            if settings.parallel:
                def on_load(name):
                    self._progress(cancelled, '正在预热 {model}…', 'Warming up {model}…', model=name)

                self._run_managed_warmup(cancelled, lambda: api.warm_selected(settings.ollama_models, cancelled, on_load))
            else:
                self._progress(cancelled, '正在检查外部 Ollama 对话模型的驻留状态…', 'Checking chat model residency on external Ollama…')
                try:
                    api.require_selected_resident(settings.ollama_models, cancelled)
                except (OSError, HTTPException) as error:
                    address = urlsplit(api.url).netloc.rsplit('@', 1)[-1]
                    reason = self.i18n.translate_source(discovery_error(error))
                    raise RuntimeError(self._text('检查外部 Ollama（{address}）失败。{reason} 请确认 ollama serve 已启动，并检查 OLLAMA_HOST。',
                                                  'External Ollama check failed ({address}). {reason} Check that ollama serve is running and verify OLLAMA_HOST.',
                                                  address=address, reason=reason)) from error
            self._progress(cancelled, '所选 Ollama 模型已通过驻留检查。', 'Selected Ollama models passed the residency check.')
        if cancelled.is_set():
            return None
        self._progress(cancelled, '正在获取节点注册凭证…', 'Requesting a node registration credential…')
        token, jwt = self.get_register_token(settings.config, cancelled)
        if cancelled.is_set():
            return None
        if settings.parallel and (self._owned_ollama is None or not self._owned_ollama.is_running()):
            raise RuntimeError('Managed Ollama exited before node startup.')
        runtime = TemporaryDirectory(prefix='starfire-applied-')
        self._runtime_config = runtime
        path = Path(runtime.name) / 'starfire_config.json'
        payload = model_price_payload(settings.config)
        config = {key: value for key, value in settings.config.items()
                  if key not in ('username', 'password', 'jwt_token', 'jwt_identity', 'token')}
        config['openai_only'] = node_engine(settings.config) == 'openai'
        config['model_prices'] = {item['model']: {key: item[key] for key in ('engine', 'ippm', 'oppm', 'cippm')}
                                  for item in payload}
        try:
            path.write_text(json.dumps(config, ensure_ascii=False, indent=2), encoding='utf-8')
            if not cancelled.is_set():
                self.tcp_server.set_session(generation)
                self.starfire_process = subprocess.Popen(
                    settings.command(token, path, self.tcp_server.port), stdin=subprocess.DEVNULL,
                    stdout=subprocess.PIPE, stderr=subprocess.STDOUT, creationflags=SUBPROCESS_FLAGS,
                )
        finally:
            if self.starfire_process is None:
                self._stop_node()
        return jwt

    def _progress(self, cancelled, chinese, english, **fields):
        def display():
            if self._service_cancel is cancelled and not cancelled.is_set():
                self.starfire_log(self._text(chinese, english, **fields))

        self._post_ui(display)

    def _prepare_ollama(self, endpoint, parallel, cancelled):
        if cancelled.is_set():
            return None
        owned = self._owned_ollama
        if owned is not None and (owned.parallel != parallel or not owned.is_running()):
            self._stop_owned_ollama()
        if parallel:
            if self._owned_ollama is None:
                self._progress(cancelled, '正在启动托管 Ollama，并发数 {n}…', 'Starting managed Ollama with concurrency {n}…', n=parallel)
                self._owned_ollama = ManagedOllama(parallel)
                self._owned_ollama.start(cancelled)
                self._progress(cancelled, '托管 Ollama 已就绪。', 'Managed Ollama is ready.')
            return self._owned_ollama.api
        return OllamaAPI(endpoint) if endpoint is not None else None

    def _run_managed_warmup(self, cancelled, operation):
        results = SimpleQueue()

        def warm():
            try:
                operation()
            except Exception as error:
                results.put(error)
            else:
                results.put(None)

        threading.Thread(target=warm, daemon=True).start()
        while not cancelled.is_set():
            try:
                error = results.get(timeout=0.1)
            except Empty:
                continue
            if error is not None:
                raise error
            return
        # The stop action owns cleanup, including cancellations posted after warmup returns.

    def _watch_owned_ollama(self):
        owned = self._owned_ollama
        if owned is None or owned is self._watched_ollama:
            return
        self._watched_ollama = owned

        def watch():
            self._post_ui(self._on_ollama_exit, owned, owned.wait_for_exit())

        threading.Thread(target=watch, daemon=True).start()

    def _on_ollama_exit(self, owned, code):
        if owned is self._watched_ollama:
            self._watched_ollama = None
        if owned is not self._owned_ollama or self._service_cancel is not None or self.quitting:
            return
        self.starfire_log(self._text('托管 Ollama 已退出 ({code})', 'Managed Ollama exited ({code})', code=code), 'orange')
        if self._applied is not None and not self.user_stopped:
            self.starfire_running = False
            self._begin_service_action('daemon_exit', self._stop_services)
        else:
            self.stop_starfire()

    def _read_starfire_output(self, process, generation):
        try:
            if process.stdout is not None:
                with process.stdout as output:
                    for raw in output:
                        try:
                            line = raw.decode('utf-8').rstrip()
                        except UnicodeDecodeError:
                            line = raw.decode('gbk', errors='replace').rstrip()
                        if event := node_log_event(line):
                            self._post_ui(self._apply_node_event, generation, *event)
        except OSError:
            self._post_ui(self._apply_node_event, generation, 'read_error', '')
        self._post_ui(self._on_node_exit, generation, process, process.wait())

    def _apply_node_event(self, generation, kind, value):
        if generation != self._process_generation or self.user_stopped:
            return
        if kind == 'income':
            self._record_income(value)
        elif kind == 'dispatch':
            source = 'Ollama' if value == 'ollama' else f'Proxy ({value})'
            self.starfire_log(self._text('正在向 {source} 转发请求。', 'Forwarding request to {source}.', source=source))
        else:
            zh, en, color = _NODE_MESSAGES[kind]
            self.starfire_log(self._text(zh, en, status=value), color)
            if kind in ('sent', 'online', 'disconnected'):
                self._gateway_online = kind == 'online'
                self._update_service_controls()

    def _on_node_exit(self, generation, process, code):
        if (generation != self._process_generation or process is not self.starfire_process or self.user_stopped
                or self._service_action == 'daemon_exit'):
            return
        self.starfire_running = False
        self._gateway_online = False
        self.tcp_server.set_session(None)
        self.starfire_log(self._text("节点进程已退出 ({code})", "Node process exited ({code})", code=code),
                          'green' if code == 0 else 'orange')
        if code == 0:
            self.stop_starfire()
        elif code == 2 and not self._fast_token_retry_used and self._service_cancel is None:
            self._fast_token_retry_used = True
            self._launch_applied(automatic=True)
        else:
            self._schedule_starfire_restart()

    def _schedule_starfire_restart(self):
        if self.user_stopped or self.restart_after_id is not None:
            return

        if self.starfire_started_at and time.monotonic() - self.starfire_started_at >= 60:
            self.restart_attempt = 0
            self._fast_token_retry_used = False
        self.starfire_started_at = None

        delay = calculate_restart_delay(self.restart_attempt)
        self.restart_attempt += 1
        self.starfire_log(f"Starfire 进程异常退出，{delay} 秒后自动重启...", "orange")

        def restart():
            self.restart_after_id = None
            if not self.user_stopped and not self.starfire_running:
                if self._service_cancel is not None:
                    self._schedule_starfire_restart()
                else:
                    self._launch_applied(automatic=True)

        self.restart_after_id = self.root.after(delay * 1000, restart)

    def stop_starfire(self):
        if self._service_action != 'stop' and (self._service_cancel is None or not self._service_cancel.is_set()):
            self.starfire_log(self._text('正在停止服务…', 'Stopping services…'))
        self.user_stopped = True
        if self.restart_after_id is not None:
            self.root.after_cancel(self.restart_after_id)
            self.restart_after_id = None
        if self._service_cancel is not None:
            if self._service_action != 'stop':
                self._service_cancel.set()
            self._update_service_controls()
        else:
            self._begin_service_action('stop', self._stop_services)

    def _stop_services(self, _cancelled):
        self._stop_node()
        self._stop_owned_ollama()

    def _stop_node(self):
        process = self.starfire_process
        if process is not None and process.poll() is None:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait(timeout=5)
        self.starfire_process = None
        self.tcp_server.set_session(None)
        if self._runtime_config is not None:
            self._runtime_config.cleanup()
            self._runtime_config = None

    def _stop_owned_ollama(self):
        if self._owned_ollama is not None:
            self._owned_ollama.stop()
            self._owned_ollama = None

    def _report_service_error(self, error):
        self.starfire_log(str(error), 'red')
        if not self.quitting:
            self._message('showerror', "操作失败", "Operation Failed", "{error}", "{error}", error=str(error))

    def handle_tcp_message(self, msg_type, content):
        if msg_type == 'disconnect':
            self.starfire_log(self._text('节点已断开桌面 TCP 连接。', 'Node disconnected from desktop TCP.'))
            return
        if msg_type == 'error':
            self.starfire_log(self._text('桌面 TCP 通信失败。', 'Desktop TCP communication failed.'), 'red')
            return
        if msg_type != 'message':
            return

        try:
            data = json.loads(content)
        except json.JSONDecodeError:
            parsed, amount, _ = parse_income_message(content)
            if parsed:
                self._record_income(amount)
                return
            data = None

        if isinstance(data, dict):
            if data.get('type') == 'income' or ('type' not in data and 'total_income' in data):
                self._record_income(data.get('amount'), data.get('total_income'), data.get('model'), data.get('usage'))
                return
            if data.get('type') == 'latency_exceeded':
                try:
                    latency, limit = (int(float(data[key])) for key in ('latency', 'limit'))
                except (KeyError, TypeError, ValueError, OverflowError):
                    self.starfire_log(self._text('节点发来了无效延迟数据。', 'Node sent invalid latency data.'), 'orange')
                    return
                message = self._text('网络延迟过高（{ms} ms，上限 {limit} ms），暂不采纳模型算力。',
                                     'Network latency is too high ({ms} ms, limit {limit} ms). Model sharing is paused.',
                                     ms=latency, limit=limit)
                self.starfire_log(message, 'orange')
                ToastNotification(self.root, message, self._text('网络延迟过高', 'High Network Latency'), 6000, 'warning')
                return
        self.starfire_log(self._text('已忽略无法识别的节点消息。', 'Ignored an unrecognized node message.'), 'gray')

    def _record_income(self, amount, total=None, model='', usage=None):
        try:
            amount = float(amount)
            total = self.total_income + amount if total is None else float(total)
            if not isfinite(amount) or not isfinite(total):
                raise ValueError
        except (TypeError, ValueError, OverflowError):
            self.starfire_log(self._text('节点发来了无效收益金额。', 'Node sent an invalid income amount.'), 'orange')
            return
        self.total_income = total
        self.latest_income_label.config(text=f'{amount:.6f} ¥')
        self.total_income_label.config(text=f'{total:.6f} ¥')
        self.starfire_log(self._text('💰 收益到账 {amount:.6f} ¥，累计 {total:.6f} ¥。',
                                     '💰 Income received {amount:.6f} ¥. Total {total:.6f} ¥.', amount=amount, total=total), 'green')
        self.show_income_toast(amount, '¥', model, usage)

    def show_income_toast(self, amount, currency, model='', usage=None):
        """显示收益通知"""
        currency = '¥'
        # 格式化金额显示
        if isinstance(amount, (int, float)):
            amount_str = f"{amount:.6f}" if amount < 0.01 else f"{amount:.2f}"
        else:
            amount_str = str(amount)
        
        # 构建消息内容
        message_lines = []
        
        # 模型信息放在最前面(最醒目)
        if model:
            message_lines.append(f"🤖 {self._text('模型', 'Model')}: {model}")
            message_lines.append(f"━━━━━━━━━━━━━━")
        
        message_lines.append(f"💵 {self._text('本次收益', 'This income')}: {amount_str} {currency}")
        message_lines.append(f"💰 {self._text('累计总收益', 'Total income')}: {self.total_income:.6f} {currency}")
        
        # 添加token使用信息
        if usage and isinstance(usage, dict):
            prompt_tokens = usage.get('prompt_tokens', 0)
            completion_tokens = usage.get('completion_tokens', 0)
            total_tokens = usage.get('total_tokens', 0)
            if total_tokens:
                message_lines.append(f"📝 Tokens: ↑{prompt_tokens} ↓{completion_tokens}")
        
        message = "\n".join(message_lines)
        
        ToastNotification(
            self.root,
            message=message,
            title=self._text("💰 收益到账", "💰 Income Received"),
            duration=5000,
            toast_type="money"
        )
    
    def _inventory_settings(self):
        config = deepcopy(self.config)
        config['model_mode'] = self.model_mode_var.get()
        config['ollama_managed'] = self.ollama_managed_var.get() and config['model_mode'] == 'ollama'
        if config['model_mode'] == 'proxy':
            config['proxy_backends'] = self._proxy_backend_rows(enabled_only=True, config=config)
        else:
            config['proxy_backends'] = []
        return config, self._owned_ollama if config['ollama_managed'] else None

    @staticmethod
    def _inventory_api(config, owned):
        if config['ollama_managed']:
            return owned.api if owned is not None and owned.is_running() else None
        return OllamaAPI(external_url(config))

    @staticmethod
    def _read_inventory(config, owned):
        models, running, errors = {}, set(), []
        mode = config['model_mode']
        if StarFireAPP._engine_in_mode(config, 'ollama'):
            try:
                api = StarFireAPP._inventory_api(config, owned)
                entries = api.models() if api else local_model_manifests()
                models['ollama'] = {item['name']: item for item in entries}
                if api:
                    running = api.running()
                elif not shutil.which('ollama'):
                    errors.append(('Ollama', '未找到 Ollama 可执行文件。'))
            except (OSError, HTTPException, ValueError, RuntimeError, KeyError) as error:
                errors.append(('Ollama', discovery_error(error)))
        if mode == 'proxy':
            for index, backend in enumerate(config['proxy_backends'], 1):
                try:
                    engine = normalized_proxy_backend(backend)['format']
                except ValueError as error:
                    errors.append((f'Proxy #{index}', str(error)))
                    continue
                try:
                    base = backend['base_url'].rstrip('/')
                    headers = (
                        {
                            'User-Agent': PROXY_MODELS_USER_AGENT,
                            'x-api-key': backend['api_key'],
                            'anthropic-version': '2023-06-01',
                        }
                        if engine == 'anthropic'
                        else {
                            'User-Agent': PROXY_MODELS_USER_AGENT,
                            'Authorization': f"Bearer {backend['api_key']}",
                        }
                    )
                    url = base + ('/models' if base.endswith('/v1') else '/v1/models')
                    with urlopen(Request(url, headers=headers), timeout=10) as response:
                        payload = json.load(response)
                    entries = payload.get('data', payload.get('models')) if isinstance(payload, dict) else None
                    if not isinstance(entries, list):
                        raise ValueError('Expected a model list.')
                    names = [entry.get('id') if isinstance(entry, dict) else entry for entry in entries]
                    models.setdefault(engine, {}).update({name: {} for name in names if isinstance(name, str) and name})
                except (OSError, HTTPException, ValueError) as error:
                    errors.append((f'Proxy #{index}', discovery_error(error)))
        return models, running, errors

    def check_running_models(self):
        if not self._closed:
            self._probe_residency()
            self.root.after(5000, self.check_running_models)

    def _probe_residency(self):
        revision = self._inventory_revision
        if (self.model_mode_var.get() != 'ollama' or self._residency_probe == revision
                or self._service_cancel is not None or self.quitting):
            return
        self._residency_probe = revision
        config, owned = self._inventory_settings()

        def probe():
            try:
                api = self._inventory_api(config, owned)
                running = api.running() if api else set()
                error = None
            except (OSError, HTTPException, ValueError, RuntimeError, KeyError) as exc:
                running, error = set(), discovery_error(exc)
            self._post_ui(self._finish_residency_probe, revision, running, error)

        threading.Thread(target=probe, daemon=True).start()

    def _finish_residency_probe(self, revision, running, error):
        if self._residency_probe == revision:
            self._residency_probe = None
        if self.quitting or revision != self._inventory_revision:
            return
        if running != self.running_models:
            self.running_models = running
            self.update_model_colors()
            self._update_service_controls()
        self.update_running_label()
        if error:
            self.running_label.config(text=self._text('驻留状态不可用', 'Residency unavailable'), foreground='red')
    
    def update_running_label(self):
        names = sorted(self.running_models)
        suffix = f' +{len(names)-2}' if len(names) > 2 else ''
        self.running_label.config(text=f"● {', '.join(names[:2])}{suffix}" if names else '', foreground='green')
    
    def update_model_colors(self):
        mode = self.model_mode_var.get()
        for item in self.model_tree.get_children():
            values = self.model_tree.item(item)['values']
            if len(values) >= 2:
                model_name = values[1]
                if mode == 'proxy':
                    self.model_tree.item(item, tags=())
                else:
                    if model_name in self.running_models:
                        self.model_tree.item(item, tags=('running',))
                    else:
                        self.model_tree.item(item, tags=('idle',))
        
        self.model_tree.tag_configure('running', background='#90EE90', foreground='darkgreen')
        self.model_tree.tag_configure('idle', background='#D3D3D3', foreground='gray')
    
    def load_models(self, *, refresh_prices=False):
        self._inventory_revision += 1
        revision = self._inventory_revision
        config, owned = self._inventory_settings()
        source = 'Ollama' if config['model_mode'] == 'ollama' else 'Proxy'
        status = self._text('正在刷新 {source} 模型列表…', 'Refreshing {source} model list…', source=source)
        self.status_label.config(text=status, foreground='gray')
        self.starfire_log(status)
        tree = self.model_price_tree if refresh_prices else None
        request = object()
        if tree is not None:
            self._price_request = request

        def load():
            models, running, errors = self._read_inventory(config, owned)
            self._post_ui(self._render_inventory, revision, config, models, running, errors)
            if tree is not None:
                self._post_ui(self._render_model_price_list, revision, request, tree, config, models, [])

        threading.Thread(target=load, daemon=True).start()

    def _render_inventory(self, revision, config, models, running, errors):
        if self.quitting or revision != self._inventory_revision:
            return
        # Legacy selections without custom prices had no owner. Only migrate names a source actually lists.
        resolved = {}
        changed_primary = False
        proxies = [] if errors else [proxy_formats(b) for b in config.get('proxy_backends', []) if b.get('enabled', True)]
        for name in self.config.get('registered_models', []):
            owner = model_engine(self.config, name)
            sources = [engine for engine, items in models.items() if name in items]
            if not owner and sources:
                resolved[name] = sources[0]
            elif len(proxies) == 1 and owner not in sources:
                # Without the pre-edit configuration, a secondary format cannot identify one of several proxies.
                formats = proxies[0]
                if owner in formats and formats[0] in sources:
                    resolved[name] = formats[0]
                    changed_primary = True
        if resolved:
            self._set_model_owners(self.config, resolved, update_prices=changed_primary)
            self.save_config(backup=False)
            if changed_primary and (applied := self._editable_registration()) is not None:
                self._apply_live_configuration(applied, ('model_engines', 'model_prices'), 'model_prices')
        selection = self.model_tree.selection()
        selected = self.model_tree.item(selection[0], 'values')[1] if selection else None
        if rows := self.model_tree.get_children():
            self.model_tree.delete(*rows)
        entries = {}
        for engine, items in models.items():
            if (engine == 'ollama') == (config['model_mode'] == 'ollama'):
                entries.update(items)
        for name, item in sorted(entries.items()):
            category = self.get_model_category(name)
            size = item.get('size')
            row = self.model_tree.insert('', tk.END, values=(
                f'{self.get_category_icon(category)} {self.get_category_name(category)}', name,
                f'{size / 1024**3:.2f} GiB' if isinstance(size, int) else '-', item.get('modified_at', '-')))
            if name == selected:
                self.model_tree.selection_set(row)
        self.running_models = running
        self.update_model_colors()
        self.update_running_label()
        self._update_service_controls()
        source = 'Ollama' if config['model_mode'] == 'ollama' else 'Proxy'
        status = self._text('{source} 可用模型 {n} 个。', '{source} models available: {n}.', source=source, n=len(entries))
        if errors:
            status += self._text(' 有来源读取失败，详见运行日志。', ' Some sources could not be read. See Runtime Log.')
        elif not entries and config['model_mode'] == 'proxy' and not config['proxy_backends']:
            status += self._text(' 请先添加并启用代理后端。', ' Add and enable a proxy backend first.')
        color = 'orange' if errors or not entries else 'green'
        self.status_label.config(text=status, foreground=color)
        self.starfire_log(status, color)
        self._log_inventory_errors(errors)

    def _log_inventory_errors(self, errors):
        for source, reason in errors:
            self.starfire_log(self._text('{source} 模型发现失败：{reason}', '{source} model discovery failed: {reason}',
                                         source=source, reason=self.i18n.translate_source(reason)), 'red')

    def run_model(self):
        self._change_model_residency(True)

    def stop_model(self):
        if self._service_action == 'managed_model' and self._service_cancel is not None:
            self.starfire_log(self._text('正在取消单独预热…', 'Cancelling standalone warm-up…'))
            self._service_cancel.set()
            self._update_service_controls()
        else:
            self._change_model_residency(False)

    def _change_model_residency(self, resident):
        if self._service_cancel is not None or self.quitting or not self._can_change_residency():
            return
        selection = self.model_tree.selection()
        if not selection:
            self._message('showwarning', '提示', 'Notice', '请先选择一个模型', 'Select a model first.')
            return
        name = str(self.model_tree.item(selection[0], 'values')[1])
        self._sync_form_to_config()
        try:
            endpoint, parallel = self._ollama_settings(self.config)
        except ValueError as error:
            self._report_service_error(error)
            return
        self.save_config(backup=False)
        self.starfire_log(self._text('正在加载 {model}…', 'Loading {model}…', model=name) if resident else
                          self._text('正在卸载 {model}…', 'Unloading {model}…', model=name))
        self._begin_service_action('managed_model' if parallel and resident else 'model',
                                   self._set_model_residency, endpoint, parallel, name, resident)

    def _set_model_residency(self, cancelled, endpoint, parallel, name, resident):
        if parallel and not resident:
            owned = self._owned_ollama
            if owned is None or not owned.is_running():
                raise RuntimeError('Managed Ollama is not running.')
            api = owned.api
        else:
            api = self._prepare_ollama(endpoint, parallel, cancelled)
        if api is None or cancelled.is_set():
            return None
        if parallel and resident:
            self._run_managed_warmup(cancelled, lambda: api.set_resident(name, True, cancelled))
        else:
            api.set_resident(name, resident, cancelled)
        return name, resident
    
    def open_starfire(self):
        """打开Starfire官网（使用配置中的服务器地址）"""
        host = self.host_entry.get().strip()
        
        if not host:
            self._message('showwarning', "提示", "Notice", "请先填写服务器地址！", "Enter the server URL first.")
            return
        
        # 动态拼接URL
        if host.startswith('http://') or host.startswith('https://'):
            url = host
        else:
            url = f"http://{host}/"
        
        webbrowser.open(url)
        self.starfire_log(self._text('已打开 StarFire 官网。', 'Opened the StarFire website.'))


def main():
    """主函数 - 优化启动画面"""
    splash = SplashScreen()
    
    splash.update_status("Initializing...")
    splash.root.after(300)
    splash.root.update()
    
    splash.update_status("Loading components...")
    splash.root.after(300)
    splash.root.update()
    
    splash.update_status("Ready...")
    splash.root.after(200)
    splash.root.update()
    
    splash.close()
    
    root = tk.Tk()
    app = StarFireAPP(root)
    root.mainloop()


if __name__ == "__main__":
    main()
