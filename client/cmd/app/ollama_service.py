"""Ollama HTTP operations and ownership of the desktop's optional server."""

import ctypes
from ctypes import wintypes
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import threading
import time
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener, urlopen


MANAGED_ADDRESS = '127.0.0.1:11435'
MANAGED_URL = f'http://{MANAGED_ADDRESS}'
CREATE_NO_WINDOW = getattr(subprocess, 'CREATE_NO_WINDOW', 0)


def external_url(config):
    address = (os.environ.get('OLLAMA_HOST') or config.get('ollama_host') or 'http://localhost:11434').strip().strip('"\'')
    if '://' not in address:
        host, sep, path = address.partition('/')
        if host.count(':') > 1 and not host.startswith('['):
            host = f'[{host}]'
        parts = urlsplit(f'http://{host}{sep}{path}')
        if parts.port is None:
            parts = parts._replace(netloc=f'{parts.netloc}:11434')
    else:
        parts = urlsplit(address)
    if (parts.scheme not in ('http', 'https') or not parts.hostname or parts.port == 0
            or parts.query or parts.fragment):
        raise ValueError('Invalid Ollama API address.')
    return parts.geturl().rstrip('/')


def pool_target(manual: int, parallel: int) -> int:
    return min(manual or parallel, parallel) if parallel else manual


def parse_parallel(value: str) -> int:
    value = value.strip()
    if not value:
        return 1
    value = value.lstrip('0')
    if len(value) <= 10 and value.isascii() and value.isdecimal() and int(value) <= 2**31 - 1:
        return int(value)
    raise ValueError('Ollama concurrency must be a positive integer (1–2147483647).')


def model_kind(name, capabilities):
    if 'completion' in capabilities:
        return 'completion'
    if 'embedding' in capabilities:
        return 'embedding'
    if capabilities:
        raise ValueError(f'{name}: Ollama did not report completion or embedding capability.')
    # Older /api/show responses did not include capabilities. Match the Go fallback.
    keywords = ('bge-large', 'bge-base', 'bge-small', 'bge-m3', 'all-minilm', 'all-mpnet',
                'paraphrase-multilingual', 'multilingual-e5', 'e5-large', 'e5-base', 'e5-small',
                'embed', 'sentence', 'semantic', 'similarity', 'retrieval', 'rerank', 'vector', 'encode')
    return 'embedding' if any(key in name.lower() for key in keywords) else 'completion'


class _NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class OllamaAPI:
    def __init__(self, url: str):
        self.url = url
        self._open = build_opener(ProxyHandler({}), _NoRedirect()).open if url == MANAGED_URL else urlopen

    def _request(self, path, data=None, timeout=3):
        body = json.dumps(data).encode('utf-8') if data is not None else None
        request = Request(self.url + path, data=body, headers={'Content-Type': 'application/json'})
        with self._open(request, timeout=timeout) as response:
            result = json.load(response)
        if not isinstance(result, dict):
            raise ValueError(f'{path}: expected an Ollama JSON object.')
        if 'error' in result:
            raise RuntimeError(result['error'])
        return result

    def version(self):
        return self._request('/api/version', timeout=1)['version']

    def models(self):
        return self._model_list('/api/tags')

    def running(self):
        return {item['name'] for item in self._model_list('/api/ps')}

    def _model_list(self, path):
        models = self._request(path)['models']
        if models is None:
            return []
        if not isinstance(models, list) or any(
                not isinstance(item, dict) or not isinstance(item.get('name'), str) for item in models):
            raise ValueError(f'{path}: invalid Ollama model list.')
        return models

    def capabilities(self, name):
        return self._request('/api/show', {'model': name, 'name': name}, timeout=10).get('capabilities') or []

    def _load_completion(self, name):
        self._request('/api/generate', {'model': name, 'stream': False, 'keep_alive': '24h'}, timeout=180)

    def set_resident(self, name, resident, cancelled: threading.Event):
        if cancelled.is_set():
            return
        if not resident:
            # Ollama's own stop command uses this path for every model type.
            self._request('/api/generate', {'model': name, 'stream': False, 'keep_alive': 0}, timeout=10)
            deadline = time.monotonic() + 5
            while not cancelled.is_set() and name in self.running():
                if time.monotonic() >= deadline:
                    raise RuntimeError(f'{name}: Ollama did not unload the model.')
                cancelled.wait(0.2)
        else:
            kind = model_kind(name, self.capabilities(name))
            if cancelled.is_set():
                return
            if kind == 'embedding':
                self._request('/api/embed', {'model': name, 'input': [], 'keep_alive': '24h'}, timeout=180)
            else:
                self._load_completion(name)
            if not cancelled.is_set() and name not in self.running():
                raise RuntimeError(f'{name}: Ollama did not keep the model loaded.')

    def require_selected_resident(self, names, cancelled: threading.Event):
        completion = set()
        for name in names:
            if cancelled.is_set():
                return
            if model_kind(name, self.capabilities(name)) == 'completion':
                completion.add(name)
        if completion and not cancelled.is_set():
            missing = completion - self.running()
            if missing:
                raise RuntimeError(f'Run these models on external Ollama first: {", ".join(sorted(missing))}.')

    def warm_selected(self, names, cancelled: threading.Event, on_load=None):
        completion_models = []
        for name in names:
            if cancelled.is_set():
                return
            kind = model_kind(name, self.capabilities(name))
            if cancelled.is_set():
                return
            if kind == 'completion':
                if on_load is not None:
                    on_load(name)
                self._load_completion(name)
                completion_models.append(name)
        if completion_models and not cancelled.is_set():
            missing = set(completion_models) - self.running()
            if missing:
                raise RuntimeError(f'Models did not stay loaded: {", ".join(sorted(missing))}. Select fewer models or reduce concurrency.')


def local_model_manifests():
    """Read names of downloaded models before the owned API has been started."""
    directory = os.environ.get('OLLAMA_MODELS', '').strip().strip('"\'')
    root = (Path(directory) if directory else Path.home() / '.ollama' / 'models') / 'manifests'
    models = []
    for manifest in root.glob('*/*/*/*'):
        if not manifest.is_file():
            continue
        host, namespace, model, tag = manifest.relative_to(root).parts
        prefix = f'{host}/{namespace}/' if host.lower() != 'registry.ollama.ai' else (
            f'{namespace}/' if namespace.lower() != 'library' else ''
        )
        models.append({'name': f'{prefix}{model}:{tag}'})
    return models


class _JobLimits(ctypes.Structure):
    _fields_ = [
        ('PerProcessUserTimeLimit', ctypes.c_int64), ('PerJobUserTimeLimit', ctypes.c_int64),
        ('LimitFlags', wintypes.DWORD), ('MinimumWorkingSetSize', ctypes.c_size_t),
        ('MaximumWorkingSetSize', ctypes.c_size_t), ('ActiveProcessLimit', wintypes.DWORD),
        ('Affinity', ctypes.c_size_t), ('PriorityClass', wintypes.DWORD),
        ('SchedulingClass', wintypes.DWORD),
    ]


class _ExtendedJobLimits(ctypes.Structure):
    _fields_ = [('BasicLimitInformation', _JobLimits), ('IoInfo', ctypes.c_uint64 * 6),
                ('MemoryLimits', ctypes.c_size_t * 4)]


class _JobAccounting(ctypes.Structure):
    _fields_ = [('Times', ctypes.c_int64 * 4), ('TotalPageFaultCount', wintypes.DWORD),
                ('TotalProcesses', wintypes.DWORD), ('ActiveProcesses', wintypes.DWORD),
                ('TotalTerminatedProcesses', wintypes.DWORD)]


class _ThreadEntry(ctypes.Structure):
    _fields_ = [('dwSize', wintypes.DWORD), ('cntUsage', wintypes.DWORD),
                ('th32ThreadID', wintypes.DWORD), ('th32OwnerProcessID', wintypes.DWORD),
                ('tpBasePri', wintypes.LONG), ('tpDeltaPri', wintypes.LONG), ('dwFlags', wintypes.DWORD)]


class _WindowsJob:
    def __init__(self):
        dll = ctypes.WinDLL('kernel32', use_last_error=True)
        handle = wintypes.HANDLE
        dword = wintypes.DWORD
        pointer = ctypes.c_void_p

        def bind(name, result, *args):
            call = getattr(dll, name)
            call.restype = result
            call.argtypes = args
            return call

        create = bind('CreateJobObjectW', handle, pointer, wintypes.LPCWSTR)
        set_info = bind('SetInformationJobObject', wintypes.BOOL, handle, ctypes.c_int, pointer, dword)
        self._open = bind('OpenProcess', handle, dword, wintypes.BOOL, dword)
        self._assign = bind('AssignProcessToJobObject', wintypes.BOOL, handle, handle)
        self._terminate = bind('TerminateJobObject', wintypes.BOOL, handle, wintypes.UINT)
        self._query = bind('QueryInformationJobObject', wintypes.BOOL, handle, ctypes.c_int, pointer, dword, pointer)
        self._close = bind('CloseHandle', wintypes.BOOL, handle)
        self._snapshot = bind('CreateToolhelp32Snapshot', handle, dword, dword)
        self._thread_first = bind('Thread32First', wintypes.BOOL, handle, ctypes.POINTER(_ThreadEntry))
        self._thread_next = bind('Thread32Next', wintypes.BOOL, handle, ctypes.POINTER(_ThreadEntry))
        self._open_thread = bind('OpenThread', handle, dword, wintypes.BOOL, dword)
        self._resume = bind('ResumeThread', dword, handle)
        self._handle = create(None, None)
        if not self._handle:
            raise ctypes.WinError(ctypes.get_last_error())
        limits = _ExtendedJobLimits()
        limits.BasicLimitInformation.LimitFlags = 0x2000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
        if not set_info(self._handle, 9, ctypes.byref(limits), ctypes.sizeof(limits)):
            error = ctypes.WinError(ctypes.get_last_error())
            self.close()
            raise error

    def assign(self, pid):
        process = self._open(0x0100 | 0x0001, False, pid)  # PROCESS_SET_QUOTA | PROCESS_TERMINATE
        if not process:
            raise ctypes.WinError(ctypes.get_last_error())
        try:
            if not self._assign(self._handle, process):
                raise ctypes.WinError(ctypes.get_last_error())
        finally:
            self._close(process)

    def resume(self, pid):
        # Popen closes the primary thread handle. A suspended child has just one thread.
        snapshot = self._snapshot(0x00000004, 0)  # TH32CS_SNAPTHREAD
        if snapshot == ctypes.c_void_p(-1).value:
            raise ctypes.WinError(ctypes.get_last_error())
        try:
            entry = _ThreadEntry()
            entry.dwSize = ctypes.sizeof(entry)
            found = self._thread_first(snapshot, ctypes.byref(entry))
            while found and entry.th32OwnerProcessID != pid:
                found = self._thread_next(snapshot, ctypes.byref(entry))
            if not found:
                raise ctypes.WinError(ctypes.get_last_error())
            thread = self._open_thread(0x0002, False, entry.th32ThreadID)  # THREAD_SUSPEND_RESUME
            if not thread:
                raise ctypes.WinError(ctypes.get_last_error())
            try:
                if self._resume(thread) == 0xffffffff:
                    raise ctypes.WinError(ctypes.get_last_error())
            finally:
                self._close(thread)
        finally:
            self._close(snapshot)

    def terminate(self):
        if not self._terminate(self._handle, 1):
            raise ctypes.WinError(ctypes.get_last_error())
        deadline = time.monotonic() + 5
        accounting = _JobAccounting()
        while self._query(self._handle, 1, ctypes.byref(accounting), ctypes.sizeof(accounting), None):
            if accounting.ActiveProcesses == 0:
                return
            if time.monotonic() >= deadline:
                raise TimeoutError('Timed out stopping the managed Ollama process tree.')
            time.sleep(0.05)
        raise ctypes.WinError(ctypes.get_last_error())

    def close(self):
        self._close(self._handle)


def _windows_listener_owned(pid):
    # TCP_TABLE_OWNER_PID_LISTENER, AF_INET. The table is count followed by six DWORDs per row.
    get_table = ctypes.WinDLL('iphlpapi').GetExtendedTcpTable
    get_table.argtypes = (ctypes.c_void_p, ctypes.POINTER(wintypes.DWORD), wintypes.BOOL,
                          wintypes.ULONG, ctypes.c_int, wintypes.ULONG)
    get_table.restype = wintypes.DWORD
    size = wintypes.DWORD()
    result = get_table(None, ctypes.byref(size), False, socket.AF_INET, 3, 0)
    while result == 122:  # ERROR_INSUFFICIENT_BUFFER
        table = (wintypes.DWORD * ((size.value + 3) // 4))()
        result = get_table(table, ctypes.byref(size), False, socket.AF_INET, 3, 0)
        if result == 0:
            return any(address == socket.htonl(0x7f000001) and socket.ntohs(port & 0xffff) == 11435 and owner == pid
                       for _, address, port, _, _, owner in zip(*(iter(table[1:1 + 6 * table[0]]),) * 6))
    raise ctypes.WinError(result)


class ManagedOllama:
    def __init__(self, parallel: int):
        self.parallel = parallel
        self.api = OllamaAPI(MANAGED_URL)
        self._process: subprocess.Popen[str] | None = None
        self._job: _WindowsJob | None = None
        self._lock = threading.Lock()
        self._bound = threading.Event()
        self._ready = False

    def is_running(self) -> bool:
        process = self._process
        return self._ready and process is not None and process.poll() is None

    def wait_for_exit(self) -> int | None:
        process = self._process
        return process.wait() if process is not None else None

    def start(self, cancelled: threading.Event):
        try:
            self._start(cancelled)
        except Exception:
            self.stop()
            raise
        if cancelled.is_set():
            self.stop()

    def _start(self, cancelled: threading.Event):
        with self._lock:
            if cancelled.is_set() or self.is_running():
                return
            if self._process is not None:
                raise RuntimeError('Stop the previous managed Ollama before starting a new one.')
            with socket.socket() as probe:
                if os.name == 'nt':
                    probe.setsockopt(socket.SOL_SOCKET, socket.SO_EXCLUSIVEADDRUSE, 1)
                else:
                    probe.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
                try:
                    probe.bind(('127.0.0.1', 11435))
                except OSError as error:
                    raise RuntimeError(f'Managed Ollama address {MANAGED_ADDRESS} is unavailable: {error}') from error

            env = {**os.environ, 'OLLAMA_HOST': MANAGED_ADDRESS, 'OLLAMA_NUM_PARALLEL': str(self.parallel)}
            job = _WindowsJob() if os.name == 'nt' else None
            process = None
            try:
                process = subprocess.Popen(
                    ['ollama', 'serve'], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                    stderr=subprocess.STDOUT, text=True, encoding='utf-8', errors='replace',
                    env=env, start_new_session=os.name != 'nt',
                    creationflags=CREATE_NO_WINDOW | (0x00000004 if job else 0),  # CREATE_SUSPENDED
                )
                if job:
                    job.assign(process.pid)
                    job.resume(process.pid)
            except (OSError, subprocess.SubprocessError):
                if job:
                    job.close()
                if process:
                    process.kill()
                    process.wait(timeout=5)
                    if process.stdout:
                        process.stdout.close()
                raise
            self._job = job
            self._process = process
            threading.Thread(target=self._read_startup_log, args=(process,), daemon=True).start()

        deadline = time.monotonic() + 60
        while not cancelled.is_set() and time.monotonic() < deadline:
            if process.poll() is not None:
                raise RuntimeError(f'Ollama exited during startup at {MANAGED_ADDRESS} (exit code {process.returncode}).')
            # Ollama emits this line from the process that successfully called listen().
            if self._bound.is_set():
                try:
                    version = self.api.version() if os.name != 'nt' or _windows_listener_owned(process.pid) else None
                except (OSError, ValueError, KeyError, RuntimeError):
                    version = None
                with self._lock:
                    if version and not cancelled.is_set() and self._process is process and process.poll() is None:
                        self._ready = True
                        return
            cancelled.wait(0.2)
        if not cancelled.is_set():
            raise TimeoutError(f'Ollama did not become ready at {MANAGED_ADDRESS} within 60 seconds.')

    def _read_startup_log(self, process):
        if process.stdout is not None:
            with process.stdout as output:
                for line in output:
                    if f'Listening on {MANAGED_ADDRESS} (version ' in line:
                        self._bound.set()

    def stop(self):
        with self._lock:
            process = self._process
            if process is None:
                return
            self._ready = False
            if self._job is not None:
                self._job.terminate()
                self._job.close()
                self._job = None
            else:
                try:
                    os.killpg(process.pid, signal.SIGTERM)
                except ProcessLookupError:
                    pass
                else:
                    deadline = time.monotonic() + 3
                    while True:
                        process.poll()
                        try:
                            os.killpg(process.pid, 0)
                        except ProcessLookupError:
                            break
                        if time.monotonic() >= deadline:
                            try:
                                os.killpg(process.pid, signal.SIGKILL)
                            except ProcessLookupError:
                                pass
                            break
                        time.sleep(0.05)
            process.wait(timeout=5)
            self._process = None
            self._bound.clear()
