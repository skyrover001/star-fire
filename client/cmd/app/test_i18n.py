import io
import json
import os
from pathlib import Path
import socket
import tempfile
import threading
import unittest
from queue import Queue
from unittest import mock

import i18n
import ollama_service
import star_fire


class I18nTests(unittest.TestCase):
    def test_save_config_discards_legacy_join_token_but_keeps_account(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.starfire_log = mock.Mock()

        with tempfile.TemporaryDirectory() as temp_dir:
            app.config_file = os.path.join(temp_dir, 'starfire_config.json')
            with open(app.config_file, 'w', encoding='utf-8') as config_file:
                json.dump({'token': 'consumed', 'host': 'http://example.test', 'username': 'alice',
                           'jwt_token': 'session'}, config_file)

            app.load_config()
            app.save_config(backup=False)

            with open(app.config_file, 'r', encoding='utf-8') as config_file:
                saved = json.load(config_file)

        self.assertNotIn('token', saved)
        self.assertEqual(app._jwt_for(saved), 'session')

    def test_legacy_proxy_requires_saved_endpoint(self):
        app = object.__new__(star_fire.StarFireAPP)
        with tempfile.TemporaryDirectory() as directory:
            app.config_file = os.path.join(directory, 'config.json')
            path = Path(app.config_file)
            path.write_text(json.dumps({'proxy_api_key': 'fixture'}), encoding='utf-8')
            app.load_config()
            self.assertEqual(app.config['proxy_backends'], [])
            path.write_text(json.dumps({'proxy_api_key': 'fixture', 'proxy_base_url': 'https://proxy.test/v1'}), encoding='utf-8')
            app.load_config()
            self.assertEqual(app.config['proxy_backends'][0]['base_url'], 'https://proxy.test/v1')

    def test_income_message_currency_is_normalized_to_rmb(self):
        self.assertEqual(
            star_fire.parse_income_message('income: 1.25 USD'),
            (True, '1.25', '¥'),
        )

    def test_node_output_distinguishes_gateway_confirmation_and_hides_payloads(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app._process_generation = 2
        app.user_stopped = app._gateway_online = False
        app.starfire_log = mock.Mock()
        app._on_node_exit = mock.Mock()
        app._post_ui = lambda callback, *args: callback(*args)
        states = []
        app._update_service_controls = lambda: states.append(app._gateway_online)

        def read(generation, *lines):
            stdout = ''.join(f'2026/01/02 03:04:05 {line}\n' for line in lines)
            app._read_starfire_output(mock.Mock(stdout=io.BytesIO(stdout.encode())), generation)

        read(1, 'gateway registration confirmed by heartbeat')
        read(2, 'client register success', 'received replacement registration credential',
             '[TRACE] client received chat request body={"content":"private prompt income: 99 CNY"}')
        self.assertEqual(states, [False])
        self.assertEqual(app.starfire_log.call_count, 1)
        read(2, 'gateway registration confirmed by heartbeat', 'node dispatch: openai chat',
             'handle inference request-id error: private upstream response', '连接断开，3s后重连...')
        self.assertEqual(states, [False, True, False])
        messages = [call.args[0] for call in app.starfire_log.call_args_list]
        self.assertIn('Forwarding request to Proxy (openai).', messages)
        self.assertIn('Node could not process the request.', messages)
        self.assertNotIn('private', '\n'.join(messages))

    def test_tcp_income_uses_reported_total_then_applies_legacy_increments_once(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app.total_income = 40.0
        app.total_income_label, app.latest_income_label = mock.Mock(), mock.Mock()
        app.starfire_log, app.show_income_toast = mock.Mock(), mock.Mock()

        app.handle_tcp_message('message', '{"amount":2,"total_income":20,"model":"demo","usage":{"total_tokens":7}}')
        app.show_income_toast.assert_called_once_with(2, '¥', 'demo', {'total_tokens': 7})
        app.handle_tcp_message('message', '{"type":"income","amount":"0.5"}')
        app.handle_tcp_message('message', 'income: 1.25 CNY')
        app.handle_tcp_message('message', 'unknown payload income: 50 CNY')
        self.assertEqual(app.total_income, 21.75)
        self.assertEqual(app.show_income_toast.call_count, 3)
        app.total_income_label.config.assert_called_with(text='21.750000 ¥')
        app.latest_income_label.config.assert_called_with(text='1.250000 ¥')
        self.assertNotIn('unknown payload', str(app.starfire_log.call_args_list))

    def test_current_inventory_logs_results_for_both_modes(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app._inventory_revision, app.quitting = 2, False
        app.config = {'registered_models': ['remote', 'old-unpriced']}
        app.save_config = mock.Mock()
        app.model_categories = {}
        app.model_tree = mock.Mock()
        app.model_tree.selection.return_value = app.model_tree.get_children.return_value = ()
        app.status_label, app.starfire_log = mock.Mock(), mock.Mock()
        app._update_service_controls, app.update_model_colors, app.update_running_label = mock.Mock(), mock.Mock(), mock.Mock()

        models = {'ollama': {'local': {}}, 'openai': {'remote': {}}}
        app._render_inventory(1, {'model_mode': 'proxy'}, models, set(), [])
        app.starfire_log.assert_not_called()
        app._render_inventory(2, {'model_mode': 'ollama'}, {'ollama': models['ollama']}, set(), [])
        app._render_inventory(2, {'model_mode': 'proxy'}, {'openai': models['openai']}, set(), [('Proxy #2', 'HTTP 401')])
        app._render_inventory(2, {'model_mode': 'proxy', 'proxy_backends': []}, {}, set(), [])
        self.assertEqual(app.config['model_engines'], {'remote': 'openai'})
        app.save_config.assert_called_once_with(backup=False)
        messages = [call.args[0] for call in app.starfire_log.call_args_list]
        self.assertIn('Ollama models available: 1.', messages)
        self.assertTrue(any('Proxy models available: 1.' in message for message in messages))
        self.assertIn('Proxy #2 model discovery failed: HTTP 401', messages)
        self.assertTrue(any('Proxy models available: 0.' in message for message in messages))

    def test_calculate_income_record_supports_go_json_fields(self):
        item = {
            'ippm': 4, 'oppm': 8, 'cippm': 1,
            'input_tokens': 1000, 'output_tokens': 500, 'cached_tokens': 200,
        }
        self.assertAlmostEqual(star_fire.calculate_income_record(item), 0.0074)

    def test_calculate_income_record_supports_legacy_fields_and_caps_cached_tokens(self):
        item = {
            'IPPM': 4, 'OPPM': 8, 'CIPPM': 1,
            'InputTokens': 100, 'OutputTokens': 50, 'CachedTokens': 200,
        }
        self.assertAlmostEqual(star_fire.calculate_income_record(item), 0.0005)

    def test_start_requires_model_configuration_before_requesting_token(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.user_stopped = True
        app.restart_attempt = 0
        app.restart_after_id = None
        app.host_entry = mock.Mock()
        app.host_entry.get.return_value = 'http://example.test'
        app.config = {'registered_models': []}
        app.get_register_token = mock.Mock()
        app._message = mock.Mock()

        app.start_starfire()

        app.get_register_token.assert_not_called()
        app._message.assert_called_once()
        self.assertEqual(app._message.call_args.args[1], '请先配置模型')

    def test_legacy_vllm_config_migrates_to_ollama(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.config_file = 'unused.json'
        with mock.patch.object(star_fire.os.path, 'exists', return_value=False):
            app.load_config()
        app.config['model_mode'] = 'vllm'
        with mock.patch.object(star_fire.os.path, 'exists', return_value=True), \
             mock.patch('builtins.open', mock.mock_open(read_data=json.dumps({'model_mode': 'vllm'}))):
            app.load_config()
        self.assertEqual(app.config['model_mode'], 'ollama')

    def test_normalizes_supported_locale_variants(self):
        self.assertEqual(i18n.normalize_language("zh-CN"), "zh_CN")
        self.assertEqual(i18n.normalize_language("en_GB"), "en_US")
        self.assertIsNone(i18n.normalize_language("fr_FR"))

    def test_configured_language_overrides_detection(self):
        with mock.patch.object(i18n, "detect_system_language", return_value="zh_CN"):
            translator = i18n.I18n("en_US")

        self.assertEqual(translator.language, "en_US")
        self.assertEqual(translator("common.success"), "Success")

    def test_detected_language_is_used_without_override(self):
        with mock.patch.object(i18n, "detect_system_language", return_value="en_US"):
            translator = i18n.I18n()

        self.assertEqual(translator.language, "en_US")

    def test_missing_translation_falls_back_to_chinese_then_key(self):
        i18n.TRANSLATIONS["zh_CN"]["test.fallback"] = "回退文本"
        try:
            translator = i18n.I18n("en_US")
            self.assertEqual(translator("test.fallback"), "回退文本")
            self.assertEqual(translator("test.unknown"), "test.unknown")
        finally:
            del i18n.TRANSLATIONS["zh_CN"]["test.fallback"]

    def test_rejects_unsupported_manual_language(self):
        translator = i18n.I18n("zh_CN")
        with self.assertRaises(ValueError):
            translator.set_language("fr_FR")

    def test_process_restart_delay_is_bounded_exponential(self):
        self.assertEqual(
            [star_fire.calculate_restart_delay(attempt) for attempt in range(7)],
            [3, 6, 12, 24, 48, 60, 60],
        )

    def test_process_restart_schedule_respects_user_stop(self):
        root = mock.Mock()
        root.after.return_value = "timer-id"
        app = object.__new__(star_fire.StarFireAPP)
        app.root = root
        app.user_stopped = False
        app.restart_after_id = None
        app.restart_attempt = 0
        app.starfire_started_at = None
        app.starfire_running = False
        app.starfire_log = mock.Mock()

        app._schedule_starfire_restart()
        root.after.assert_called_once()
        self.assertEqual(root.after.call_args.args[0], 3000)
        self.assertEqual(app.restart_after_id, "timer-id")

        stopped = object.__new__(star_fire.StarFireAPP)
        stopped.root = mock.Mock()
        stopped.user_stopped = True
        stopped.restart_after_id = None
        stopped.restart_attempt = 0
        stopped.starfire_started_at = None
        stopped.starfire_running = False
        stopped.starfire_log = mock.Mock()
        stopped._schedule_starfire_restart()
        stopped.root.after.assert_not_called()

    def test_stale_tcp_generation_cannot_write_to_new_node(self):
        server = star_fire.IncomeTCPServer()
        server.set_session(1)
        old, new = mock.Mock(), mock.Mock()
        server.clients.append(old)
        server.set_session(2)
        old.close.assert_called_once()
        server.clients.append(new)
        self.assertEqual(server.send_to_all_clients('abc', 1), 0)
        self.assertEqual(server.send_to_all_clients('abc', 2), 1)
        new.sendall.assert_called_once_with(b'\x00\x00\x00\x03abc')

    def test_reconnect_replays_latest_enabled_backends_then_prices_and_pool(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app.tcp_server = mock.Mock(session=2)
        app._process_generation = 2
        app.starfire_log = mock.Mock()
        app.config = {'model_mode': 'proxy', 'registered_models': ['proxy-model'], 'max_connections': 3,
                      'proxy_backends': [{'base_url': 'https://example.test', 'api_key': 'fixture'}]}
        settings = star_fire.RegistrationSettings('', {**app.config, 'proxy_backends': []}, None, 0)
        app._apply_live_configuration(settings, ('proxy_backends',), 'proxy_backends')
        self.assertEqual(len(app._applied.config['proxy_backends']), 1)
        app.config['proxy_backends'][0]['enabled'] = False
        app._apply_live_configuration(app._applied, ('proxy_backends',), 'proxy_backends')
        send = app.tcp_server.send_to_all_clients
        send.reset_mock()
        app._apply_tcp_event(1, 'connect', '')
        send.assert_not_called()
        app._apply_tcp_event(2, 'connect', '')
        frames = [json.loads(call.args[0]) for call in send.call_args_list]
        self.assertEqual([f['type'] for f in frames], ['proxy_backends', 'model_prices', 'max_connections'])
        self.assertEqual(frames[0]['data'], [])
        self.assertEqual(frames[1]['data'][0]['model'], 'proxy-model')
        self.assertEqual(frames[2]['data'], {'max_connections': 3})

    def test_pool_follows_managed_concurrency_and_manual_preference(self):
        for parallel, manual, expected in [('4', 0, 4), ('2', 4, 2), ('4', 2, 2), ('', 0, 1)]:
            config = {'model_mode': 'ollama', 'ollama_managed': True, 'ollama_num_parallel': parallel,
                      'max_connections': manual}
            endpoint, n = star_fire.StarFireAPP._ollama_settings(config)
            self.assertEqual(endpoint, ollama_service.MANAGED_URL)
            self.assertEqual(star_fire.RegistrationSettings('', config, endpoint, n).pool, expected)
            config['ollama_managed'] = False
            endpoint, n = star_fire.StarFireAPP._ollama_settings(config)
            self.assertEqual(star_fire.RegistrationSettings('', config, endpoint, n).pool, manual)

    def test_legacy_proxy_uses_only_selected_proxy_sources_unless_mixed_is_explicit(self):
        app = object.__new__(star_fire.StarFireAPP)
        legacy = {'model_mode': 'proxy', 'proxy_backends': [], 'ollama_managed': False,
                  'registered_models': ['local', 'remote', 'other-api', 'unidentified'],
                  'model_prices': {'local': {'engine': 'ollama'}, 'remote': {'engine': 'openai'}},
                  'model_engines': {'other-api': 'anthropic'}}
        with tempfile.TemporaryDirectory() as tmp:
            app.config_file = Path(tmp) / 'config.json'
            app.config_file.write_text(json.dumps(legacy), encoding='utf-8')
            app.load_config()
        for flag, expected in [(None, ['remote', 'other-api']), (True, ['remote', 'other-api']),
                               (False, ['local', 'remote', 'other-api'])]:
            with self.subTest(openai_only=flag), mock.patch.object(star_fire, 'OllamaAPI') as api:
                config = dict(app.config) if flag is None else {**legacy, 'openai_only': flag}
                if flag is None:
                    self.assertIs(config['openai_only'], True)
                    del config['openai_only']  # Snapshots lacking the field must use the same default.
                app._read_inventory(config, None)
                app._select_registration_models(config)
                endpoint, n = app._ollama_settings(config)
                settings = star_fire.RegistrationSettings('node', {**config, 'host': 'http://fixture'}, endpoint, n)
                command = settings.command('fixture', Path('runtime.json'), 1234)
                self.assertEqual(config['registered_models'], expected)
                self.assertEqual(command[command.index('-engine') + 1], 'all' if flag is False else 'openai')
                self.assertEqual('-ollama-host' in command, flag is False)
                self.assertEqual(settings.ollama_models, ['local'] if flag is False else [])
                self.assertEqual(api.call_count, int(flag is False))
        self.assertEqual(app.config['registered_models'], legacy['registered_models'])

    def test_launch_config_applies_proxy_only_per_process(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.starfire_process = None
        app.tcp_server = mock.Mock(port=1234)
        app._stop_node = app._progress = mock.Mock()
        app._owned_ollama = mock.Mock()
        app._prepare_ollama = mock.Mock()
        app._run_managed_warmup = lambda cancelled, warmup: warmup()
        app.get_register_token = mock.Mock(return_value=('fixture', 'session'))
        for mode, managed in [('proxy', False), ('ollama', True)]:
            with self.subTest(mode=mode), mock.patch.object(star_fire.subprocess, 'Popen') as launch:
                config = {'host': 'http://fixture', 'model_mode': mode, 'openai_only': True,
                          'ollama_managed': managed, 'ollama_num_parallel': '4', 'registered_models': ['selected'],
                          'model_engines': {'selected': 'ollama' if managed else 'openai'}}
                settings = star_fire.RegistrationSettings('node', config, *app._ollama_settings(config))
                app._launch_starfire(threading.Event(), settings, 1)
                with app._runtime_config:
                    cmd = launch.call_args.args[0]
                    runtime = json.loads(Path(cmd[cmd.index('-config') + 1]).read_text(encoding='utf-8'))
                    self.assertIs(runtime['openai_only'], not managed)
                    self.assertEqual(cmd[cmd.index('-ollama-capacity') + 1], '4' if managed else '0')
                    self.assertIs(config['openai_only'], True)

    def test_external_connection_refusal_names_endpoint_before_requesting_credentials(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app._owned_ollama = None
        app._stop_node = app._progress = mock.Mock()
        app.get_register_token = mock.Mock()
        config = {'model_mode': 'ollama', 'registered_models': ['local']}
        with socket.socket() as unavailable:
            unavailable.bind(('127.0.0.1', 0))  # Reserve the port without listening.
            address = '127.0.0.1:%d' % unavailable.getsockname()[1]
            settings = star_fire.RegistrationSettings('node', config, 'http://' + address, 0)
            with mock.patch.dict(os.environ, {'NO_PROXY': '127.0.0.1'}), self.assertRaises(RuntimeError) as error:
                app._launch_starfire(threading.Event(), settings, 1)
        for expected in (address, 'ollama serve', 'OLLAMA_HOST'):
            self.assertIn(expected, str(error.exception))
        app.get_register_token.assert_not_called()

    def test_window_close_offers_cancel_minimize_or_quit_at_any_stage(self):
        for state in ('idle', 'registering', 'online'):
            with self.subTest(state=state):
                app = object.__new__(star_fire.StarFireAPP)
                app.quitting = False
                app.starfire_running = state == 'online'
                app._service_cancel = threading.Event() if state == 'registering' else None
                app.root, app.stop_starfire = mock.Mock(), mock.Mock()
                app._tray_ready, app.tray_icon = threading.Event(), None
                app._message = mock.Mock(side_effect=[None, True, True, False])
                app.on_closing()
                app.root.iconify.assert_not_called()
                app.root.withdraw.assert_not_called()
                app.on_closing()
                app.root.iconify.assert_called_once()
                app.tray_icon = mock.Mock(visible=False)
                app._tray_ready.set()
                with mock.patch.object(star_fire, '_tray_icon_registered', return_value=True):
                    app.on_closing()
                app.root.withdraw.assert_called_once()
                self.assertTrue(app.tray_icon.visible)
                app.stop_starfire.assert_not_called()
                app._restore_from_tray()
                app.root.deiconify.assert_called_once()
                self.assertFalse(app.tray_icon.visible)
                app.on_closing()
                self.assertTrue(app.quitting)
                app.stop_starfire.assert_called_once()
                self.assertEqual([call.args[0] for call in app._message.call_args_list], ['askyesnocancel'] * 4)

    def test_rejected_tray_icon_minimizes_to_taskbar_and_allows_retry(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app.root, app.starfire_log = mock.Mock(), mock.Mock()
        app.tray_icon = mock.Mock(visible=False)
        app._tray_ready = threading.Event()
        app._tray_ready.set()
        with mock.patch.object(star_fire, '_tray_icon_registered', side_effect=[False, True]):
            app._minimize_to_tray()
            app.root.iconify.assert_called_once()
            app.root.withdraw.assert_not_called()
            self.assertFalse(app.tray_icon.visible)
            self.assertIn('taskbar', app.starfire_log.call_args.args[0])
            app._minimize_to_tray()
            app.root.withdraw.assert_called_once()
            self.assertTrue(app.tray_icon.visible)

    def test_external_registration_checks_residency_without_loading(self):
        api = ollama_service.OllamaAPI('http://localhost:11434')
        with mock.patch.object(api, '_request', side_effect=[{'capabilities': ['embedding']},
                               {'capabilities': ['completion']}, {'models': []}]) as request:
            with self.assertRaisesRegex(RuntimeError, 'chat-model'):
                api.require_selected_resident(['vector-model', 'chat-model'], threading.Event())
            self.assertEqual([call.args[0] for call in request.call_args_list], ['/api/show', '/api/show', '/api/ps'])

    def test_cancel_completed_warmup_and_retry_failed_stop(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app.starfire_log = mock.Mock()
        app._applied = app.starfire_process = app._runtime_config = app.restart_after_id = None
        app.user_stopped, app.quitting = True, False
        app._inventory_revision = 0
        owned = app._owned_ollama = mock.Mock(parallel=4)
        owned.stop.side_effect = [TimeoutError('still running'), None]
        app.tcp_server = mock.Mock()
        app._update_service_controls = mock.Mock()
        app._report_service_error = mock.Mock()
        app._watch_owned_ollama = mock.Mock()
        app.load_models = mock.Mock()
        app._probe_residency = mock.Mock()
        events = Queue()
        app._post_ui = lambda callback, *args: events.put((callback, args))

        def next_callback():
            callback, args = events.get(timeout=3)
            return lambda: callback(*args)

        app._begin_service_action('managed_model', app._set_model_residency,
                                  ollama_service.MANAGED_URL, 4, 'chat-model', True)
        finish_warmup = next_callback()
        # The HTTP call has returned, but Tk still shows the cancel button.
        app.stop_model()
        finish_warmup()
        self.assertEqual(app._service_action, 'stop')
        next_callback()()
        app._report_service_error.assert_called_once()
        self.assertIs(app._owned_ollama, owned)
        app.stop_starfire()
        next_callback()()
        self.assertIsNone(app._owned_ollama)
        self.assertEqual(owned.stop.call_count, 2)

    def test_daemon_exit_recovers_only_the_current_registration(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app._owned_ollama = app._watched_ollama = mock.Mock()
        app._service_cancel = None
        app._applied = star_fire.RegistrationSettings('', {'model_mode': 'ollama'}, ollama_service.MANAGED_URL, 2)
        app.user_stopped = app.quitting = False
        app.starfire_running = True
        app.starfire_log = mock.Mock()
        app._begin_service_action = mock.Mock()
        app._on_ollama_exit(mock.Mock(), 1)
        app._begin_service_action.assert_not_called()
        app._on_ollama_exit(app._owned_ollama, 1)
        self.assertFalse(app.starfire_running)
        app._begin_service_action.assert_called_once_with('daemon_exit', app._stop_services)

    def test_expired_registration_token_retries_once_before_backoff(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app._process_generation = 2
        app.user_stopped = app._fast_token_retry_used = False
        app._service_action, app._service_cancel = '', None
        app.starfire_process = mock.Mock()
        app.tcp_server = mock.Mock()
        app.starfire_log = mock.Mock()
        app._launch_applied = mock.Mock()
        app._schedule_starfire_restart = mock.Mock()
        app._on_node_exit(1, mock.Mock(), 2)
        app._on_node_exit(2, app.starfire_process, 2)
        app._launch_applied.assert_called_once_with(automatic=True)
        app._schedule_starfire_restart.assert_not_called()
        app._process_generation = 3
        app.starfire_process = mock.Mock()
        app._on_node_exit(3, app.starfire_process, 2)
        app._launch_applied.assert_called_once()
        app._schedule_starfire_restart.assert_called_once()

    def test_source_translation_switches_back_to_original_chinese(self):
        translator = i18n.I18n("en_US")
        self.assertEqual(translator.translate_source("🔄 刷新模型列表"), "🔄 Refresh Models")
        translator.set_language("zh_CN")
        self.assertEqual(translator.translate_source("🔄 刷新模型列表"), "🔄 刷新模型列表")

    def test_selects_and_formats_runtime_template(self):
        translator = i18n.I18n("en_US")
        self.assertEqual(
            translator.select("已保存 {count} 个", "Saved {count}", count=3),
            "Saved 3",
        )

    def test_widget_refresh_preserves_canonical_source_text(self):
        class FakeWidget:
            def __init__(self, text, children=()):
                self.text = text
                self.children = children

            def cget(self, option):
                return self.text

            def configure(self, **options):
                self.text = options["text"]

            def winfo_children(self):
                return self.children

        child = FakeWidget("🔄 刷新模型列表")
        root = FakeWidget("", [child])
        translator = i18n.I18n("en_US")

        i18n.refresh_widget_texts(root, translator)
        self.assertEqual(child.text, "🔄 Refresh Models")
        translator.set_language("zh_CN")
        i18n.refresh_widget_texts(root, translator)
        self.assertEqual(child.text, "🔄 刷新模型列表")

    def test_widget_refresh_does_not_restore_stale_dynamic_text(self):
        class FakeWidget:
            def __init__(self):
                self.text = " ○ 未登录 "

            def cget(self, option):
                return self.text

            def configure(self, **options):
                self.text = options["text"]

            def winfo_children(self):
                return ()

        widget = FakeWidget()
        translator = i18n.I18n("zh_CN")
        i18n.refresh_widget_texts(widget, translator)
        widget.text = "125.50 ¥"
        translator.set_language("en_US")
        i18n.refresh_widget_texts(widget, translator)
        self.assertEqual(widget.text, "125.50 ¥")


if __name__ == "__main__":
    unittest.main()