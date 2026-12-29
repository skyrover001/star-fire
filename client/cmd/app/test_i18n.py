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
            backend = app.config['proxy_backends'][0]
            self.assertEqual(backend['base_url'], 'https://proxy.test/v1')
            self.assertEqual((backend['format'], backend['formats']), ('openai', ['openai']))

    def test_proxy_formats_round_trip_legacy_and_ordered_backends(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.config_file = 'unused.json'
        endpoint = {'base_url': 'https://proxy.test/v1', 'api_key': 'fixture'}
        config = {'proxy_backends': [
            {**endpoint, 'format': 'anthropic', 'enabled': False},
            {**endpoint, 'format': ' OpenAI-Responses ', 'formats': []},
            {**endpoint, 'route_id': 'route-a', 'format': 'openai',
             'formats': [' Responses ', 'anthropic', 'openai-responses', 'OpenAI-Chat'],
             'model_formats': {'GPT-5': [' OpenAI-chat ', 'openai', 'OPENAI-RESPONSES'],
                               'gpt-5': [' Anthropic ']}},
        ]}
        files = mock.mock_open(read_data=json.dumps(config))
        with mock.patch.object(star_fire.os.path, 'exists', return_value=True), mock.patch('builtins.open', files):
            app.load_config()
            app.save_config(backup=False)
        saved = json.loads(''.join(call.args[0] for call in files().write.call_args_list))
        self.assertEqual([b['formats'] for b in saved['proxy_backends']],
                         [['anthropic'], ['responses'], ['responses', 'anthropic', 'openai']])
        enabled = app.get_proxy_backends(enabled_only=True, config=saved)
        self.assertEqual([b['format'] for b in enabled], ['responses', 'responses'])
        self.assertEqual(enabled[1]['route_id'], 'route-a')
        expected = {'GPT-5': ['openai', 'responses'], 'gpt-5': ['anthropic']}
        self.assertEqual(saved['proxy_backends'][2]['model_formats'], expected)
        self.assertEqual(enabled[1]['model_formats'], expected)
        self.assertNotIn('model_formats', enabled[0])

    def _proxy_editor(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app.config = {'proxy_backends': [{'name': 'one', 'base_url': 'https://proxy.test/v1',
                                          'api_key': 'fixture', 'route_id': 'route-a',
                                          'formats': ['anthropic', 'responses', 'openai'],
                                          'model_formats': {'Claude': ['anthropic']}}]}
        app.proxy_backend_tree = mock.Mock()
        app._fit_proxy_backend_columns = mock.Mock()
        app.proxy_backend_tree.selection.return_value = ('0',)
        app.proxy_backend_tree.get_children.return_value = ()
        app.proxy_name_entry, app.proxy_base_url_entry, app.proxy_api_key_entry = mock.Mock(), mock.Mock(), mock.Mock()
        app.proxy_name_entry.get.return_value = 'one'
        app.proxy_base_url_entry.get.return_value = 'https://proxy.test/v1'
        app.proxy_api_key_entry.get.return_value = 'fixture'
        tcl = star_fire.tk.Tcl()
        app.proxy_enabled_var = star_fire.tk.BooleanVar(tcl)
        app.proxy_primary_var = star_fire.tk.StringVar(tcl)
        app.proxy_model_formats_var = star_fire.tk.StringVar(tcl)
        app.proxy_primary_combo = {}
        app.proxy_format_vars = {fmt: star_fire.tk.BooleanVar(tcl) for fmt in star_fire.PROXY_FORMATS}
        app._proxy_backends_changed, app._message = mock.Mock(), mock.Mock()
        app.model_price_tree = None
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        app.config_file = Path(directory.name) / 'starfire_config.json'
        app.save_config = mock.Mock(side_effect=lambda **kw: star_fire.StarFireAPP.save_config(app, backup=False))
        app.on_proxy_backend_select()
        return app

    def _format_form(self):
        app = self._proxy_editor()
        del app._proxy_backends_changed
        app.config['proxy_backends'][0].update(format='openai', formats=['openai'], enabled=True)
        app.on_proxy_backend_select()
        app.config.update(model_mode='proxy', host='https://gateway.test', username='user',
                          jwt_identity=['https://gateway.test', 'user'], jwt_token='fixture',
                          registered_models=['M', 'local'], model_engines={'M': 'openai', 'local': 'ollama'},
                          model_prices={'M': {'engine': 'openai', 'ippm': '2.4', 'oppm': '14', 'cippm': '0.12'}})
        for field, value in {'host_entry': app.config['host'], 'username_entry': 'user', 'password_entry': '',
                             'model_mode_var': 'proxy', 'ollama_num_parallel_entry': '1', 'ollama_managed_var': False}.items():
            setattr(app, field, mock.Mock(**{'get.return_value': value}))
        app._applied = app._service_cancel = app.model_price_tree = None
        app.quitting = app.user_stopped = False
        app._process_generation = 1
        app.tcp_server = mock.Mock(running=True)
        app.tcp_server.send_to_all_clients.return_value = 1
        app.load_models, app.starfire_log = mock.Mock(), mock.Mock()
        app._launch_applied, app.fetch_membership_data = mock.Mock(), mock.Mock()
        self.enterContext(mock.patch.object(star_fire, 'get_resource_path', return_value=star_fire.__file__))
        return app

    def test_proxy_global_save_commits_formats_and_pushes_live(self):
        app = self._format_form()
        app.start_starfire()
        app.proxy_format_vars['responses'].set(True)
        app.proxy_model_formats_var.set('{"M":["responses"]}')
        app.save_config_action()
        saved = json.loads(app.config_file.read_text(encoding='utf-8'))
        backend, = saved['proxy_backends']
        self.assertEqual(backend['formats'], ['openai', 'responses'])
        self.assertEqual(backend['model_formats'], {'M': ['responses']})
        self.assertEqual(backend['route_id'], 'route-a')
        self.assertEqual(saved['model_engines']['M'], 'openai')
        app.tcp_server.send_to_all_clients.assert_called_once()
        frame = json.loads(app.tcp_server.send_to_all_clients.call_args.args[0])
        self.assertEqual(frame['data'], [backend])
        app.save_config_action()
        app.tcp_server.send_to_all_clients.assert_called_once()

    def test_proxy_register_commits_replacement_before_snapshot(self):
        app = self._format_form()
        app.proxy_format_vars['openai'].set(False)
        app.proxy_format_vars['responses'].set(True)
        app.proxy_model_formats_var.set('')
        app.start_starfire()
        app._launch_applied.assert_called_once()
        settings = app._applied.config
        self.assertEqual(settings['proxy_backends'][0]['formats'], ['responses'])
        self.assertNotIn('model_formats', settings['proxy_backends'][0])
        self.assertEqual(settings['registered_models'], ['M'])
        self.assertEqual(star_fire.model_price_payload(settings), [
            {'model': 'M', 'engine': 'responses', 'ippm': '2.4', 'oppm': '14', 'cippm': '0.12'}])
        saved = json.loads(app.config_file.read_text(encoding='utf-8'))
        self.assertEqual(saved['model_prices']['M']['engine'], 'responses')
        self.assertEqual(saved['model_engines'], {'M': 'responses', 'local': 'ollama'})

    def test_proxy_update_replaces_live_owner_and_reports_unsent_changes(self):
        app = self._format_form()
        app.start_starfire()
        app.proxy_format_vars['openai'].set(False)
        app.proxy_format_vars['responses'].set(True)
        app.add_or_update_proxy_backend()
        frames = [json.loads(call.args[0]) for call in app.tcp_server.send_to_all_clients.call_args_list]
        self.assertEqual([f['type'] for f in frames], ['proxy_backends', 'model_prices'])
        self.assertEqual(frames[1]['data'][0]['engine'], 'responses')
        app.tcp_server.send_to_all_clients.return_value = 0
        app.proxy_model_formats_var.set('{"M":["anthropic"]}')
        app.save_config_action()
        self.assertEqual(app._message.call_args.args[0], 'showwarning')
        self.assertEqual(json.loads(app._node_messages['proxy_backends'])['data'][0]['model_formats'],
                         {'M': ['anthropic']})

    def test_proxy_invalid_edits_block_save_and_start(self):
        for action in ('save_config_action', 'start_starfire'):
            with self.subTest(action=action):
                app = self._format_form()
                app.proxy_format_vars['openai'].set(False)
                getattr(app, action)()
                app.save_config.assert_not_called()
                app._launch_applied.assert_not_called()
                self.assertEqual(app._message.call_args.args[0], 'showwarning')

    def test_proxy_save_after_bulk_disable_respects_latest_checkbox(self):
        app = self._format_form()
        app.set_selected_proxy_backends_enabled(False)
        self.assertFalse(app.config['proxy_backends'][0]['enabled'])
        app.proxy_enabled_var.set(True)
        app.save_config_action()
        self.assertTrue(app.config['proxy_backends'][0]['enabled'])

    def test_proxy_failed_save_keeps_edits_pending_without_changing_node(self):
        app = self._format_form()
        app.start_starfire()
        app.proxy_format_vars['responses'].set(True)
        app.proxy_primary_var.set('responses')
        with mock.patch.object(app, 'save_config', return_value=False):
            app.save_config_action()
        self.assertEqual(app.config['proxy_backends'][0]['formats'], ['openai'])
        self.assertEqual(app.config['model_engines']['M'], 'openai')
        app.tcp_server.send_to_all_clients.assert_not_called()
        app.save_config_action()
        self.assertEqual(app._applied.config['model_engines']['M'], 'responses')

    def test_proxy_invalid_registration_does_not_save_or_start_discovery(self):
        app = self._format_form()
        app.config['jwt_token'] = ''
        app.proxy_format_vars['responses'].set(True)
        app.start_starfire()
        app.save_config.assert_not_called()
        app.load_models.assert_not_called()
        app._launch_applied.assert_not_called()

    def test_proxy_primary_change_includes_unsaved_price_row_in_live_update(self):
        app = self._format_form()
        app.start_starfire()
        app.model_price_window = mock.Mock()
        app.model_price_tree = mock.Mock()
        app.model_price_tree.winfo_children.return_value = ()
        app._model_price_rows = ['row']
        app.model_price_tree.item.side_effect = lambda row, field: {
            'values': ('Selected', 'M', 'openai', '2.7', '14', '0.12', 'Configured'),
            'tags': ('registered', 'configured'),
        }[field]
        app.proxy_format_vars['openai'].set(False)
        app.proxy_format_vars['responses'].set(True)
        app.save_config_action()
        frames = [json.loads(call.args[0]) for call in app.tcp_server.send_to_all_clients.call_args_list]
        self.assertEqual([f['type'] for f in frames], ['proxy_backends', 'model_prices'])
        self.assertEqual(frames[1]['data'], [
            {'model': 'M', 'engine': 'responses', 'ippm': '2.7', 'oppm': '14', 'cippm': '0.12'}])
        self.assertFalse(app._model_price_rows)

    def test_proxy_save_preserves_other_routes_and_does_not_restore_removed_row(self):
        app = self._format_form()
        other = dict(app.config['proxy_backends'][0], name='two', route_id='route-b')
        app.config['proxy_backends'].append(other.copy())
        app.proxy_format_vars['openai'].set(False)
        app.proxy_format_vars['responses'].set(True)
        app.save_config_action()
        self.assertEqual(app.config['proxy_backends'][0]['formats'], ['responses'])
        self.assertEqual(app.config['proxy_backends'][1], other)
        self.assertEqual(app.config['model_engines']['M'], 'openai')
        app.remove_proxy_backend()
        app.proxy_backend_tree.selection.return_value = ()
        app.save_config_action()
        self.assertEqual(app.config['proxy_backends'], [other])

    def test_proxy_refresh_does_not_transfer_ambiguous_owner_to_another_proxy(self):
        app = self._format_form()
        for name, formats in [('two', ['responses']), ('three', ['anthropic', 'openai'])]:
            app.config['proxy_backends'].append({
                'name': name, 'base_url': f'https://{name}.test/v1', 'api_key': 'fixture', 'formats': formats,
            })
        app.start_starfire()
        app.proxy_format_vars['openai'].set(False)
        app.proxy_format_vars['responses'].set(True)
        app.save_config_action()
        app._inventory_revision = 1
        app.model_categories = {}
        app.model_tree = mock.Mock()
        app.model_tree.selection.return_value = app.model_tree.get_children.return_value = ()
        app.status_label, app._update_service_controls = mock.Mock(), mock.Mock()
        app.update_model_colors, app.update_running_label = mock.Mock(), mock.Mock()
        models = {'responses': {'M': {}}, 'anthropic': {'M': {}}}
        app._render_inventory(1, app.config, models, set(), [])
        self.assertEqual(app.config['model_engines']['M'], 'openai')
        self.assertEqual(app._applied.config['model_prices']['M']['engine'], 'openai')
        app.tcp_server.send_to_all_clients.assert_called_once()

    def test_proxy_editor_selects_primary_and_rejects_empty_formats(self):
        app = self._proxy_editor()
        self.assertEqual(app.proxy_primary_var.get(), 'anthropic')
        self.assertEqual(json.loads(app.proxy_model_formats_var.get()), {'Claude': ['anthropic']})
        self.assertTrue(all(var.get() for var in app.proxy_format_vars.values()))
        app.proxy_format_vars['anthropic'].set(False)
        app._sync_proxy_formats()
        self.assertEqual(app.proxy_primary_var.get(), 'responses')
        app.proxy_primary_var.set('openai')
        app.add_or_update_proxy_backend()
        backend, = app.config['proxy_backends']
        self.assertEqual((backend['route_id'], backend['format'], backend['formats']),
                         ('route-a', 'openai', ['openai', 'responses']))
        app.refresh_proxy_backend_tree()
        self.assertIn('openai, responses', app.proxy_backend_tree.insert.call_args.kwargs['values'])
        self.assertEqual(backend['model_formats'], {'Claude': ['anthropic']})
        for var in app.proxy_format_vars.values():
            var.set(False)
        app.add_or_update_proxy_backend()
        app._message.assert_called_once()
        app._proxy_backends_changed.assert_called_once()

    def test_proxy_backend_status_and_scrollbars(self):
        app = self._proxy_editor()
        del app._fit_proxy_backend_columns
        try:
            root = star_fire.tk.Tk()
        except star_fire.tk.TclError as error:
            self.skipTest(str(error))
        self.addCleanup(root.destroy)
        root.attributes('-alpha', 0)
        root.geometry('460x240')
        app.config['proxy_backends'] = [
            {'name': f'backend-{i}', 'base_url': 'https://proxy.test/' + 'a' * 80, 'enabled': i % 2 == 0}
            for i in range(20)
        ]
        app._create_proxy_backend_tree(root)
        root.update()
        tree = app.proxy_backend_tree
        self.assertEqual((tree.item('0', 'text'), tree.item('1', 'text')), ('Enabled', 'Disabled'))
        icons = [tree.tag_configure(tree.item(i, 'tags')[0], 'image') for i in ('0', '1')]
        self.assertTrue(all(icons))
        self.assertNotEqual(*icons)
        self.assertTrue(tree.bbox('5'))
        self.assertFalse(tree.bbox('19'))
        for bar in tree.master.winfo_children():
            if isinstance(bar, star_fire.ttk.Scrollbar):
                bar.tk.call(bar['command'], 'moveto', 1)
        root.update_idletasks()
        self.assertTrue(tree.bbox('19'))
        self.assertGreater(tree.xview()[0], 0)
        tree.selection_set('18', '19')
        app.set_selected_proxy_backends_enabled(False)
        app.refresh_proxy_backend_tree()
        self.assertEqual(tree.item('18', 'text'), 'Disabled')
        self.assertEqual(tree.item('18', 'tags'), tree.item('19', 'tags'))

    def test_proxy_format_dialog_inherits_and_saves_only_explicit_models(self):
        app = self._proxy_editor()
        try:
            app.root = star_fire.tk.Tk()
        except star_fire.tk.TclError as error:
            self.skipTest(str(error))
        self.addCleanup(app.root.destroy)
        app.root.withdraw()
        app._text = lambda zh, en, **kwargs: en.format(**kwargs)
        app._ui_events = Queue()
        app.config['proxy_backends'][0].pop('formats')
        app.on_proxy_backend_select()
        app.root.report_callback_exception = lambda _, exc, tb: self.fail(str(exc))

        def widgets(parent):
            for child in parent.winfo_children():
                yield child
                yield from widgets(child)

        def open_dialog():
            with mock.patch.object(app, '_read_inventory', return_value=({'openai': {'A': {}, 'B': {}}}, set(), [])) as read:
                app.edit_proxy_model_formats()
                callback, args = app._ui_events.get(timeout=3)
                callback(*args)
                backend, = read.call_args.args[0]['proxy_backends']
                self.assertEqual((backend['base_url'], backend['formats']), ('https://proxy.test/v1', ['openai']))
            controls = list(widgets(app.root))
            buttons = {w['text']: w for w in controls if isinstance(w, star_fire.ttk.Button)}
            rows = {w['text']: w for w in controls if isinstance(w, star_fire.ttk.Label) and w['text'] in ('Claude', 'A', 'B')}
            return buttons, rows

        def checkbox(label, column):
            return label.master.grid_slaves(row=label.grid_info()['row'], column=column)[0]

        buttons, rows = open_dialog()
        self.assertTrue(checkbox(rows['A'], 1).instate(['selected']))
        checkbox(rows['A'], 2).invoke()
        buttons['Cancel'].invoke()
        self.assertEqual(json.loads(app.proxy_model_formats_var.get()), {'Claude': ['anthropic']})
        buttons, rows = open_dialog()
        checkbox(rows['Claude'], 4).invoke()
        checkbox(rows['A'], 1).invoke()
        buttons['OK'].invoke()
        self.assertTrue(buttons['OK'].winfo_exists())
        checkbox(rows['A'], 2).invoke()
        checkbox(rows['A'], 3).invoke()
        buttons['OK'].invoke()
        app.add_or_update_proxy_backend()
        self.assertEqual(app.config['proxy_backends'][0]['model_formats'], {'A': ['responses', 'anthropic']})

    def test_proxy_editor_validates_replaces_and_clears_model_formats(self):
        app = self._proxy_editor()
        for raw in ('{', 'null', '[]', '{"M":[]}', '{"M":"openai"}', '{"M":["openai","unknown"]}',
                    '{"M":[null]}', '{"":["openai"]}', '{" M ":["openai"]}'):
            with self.subTest(raw=raw):
                app.proxy_model_formats_var.set(raw)
                app.add_or_update_proxy_backend()
                app._message.assert_called_once()
                app._message.reset_mock()
                app._proxy_backends_changed.assert_not_called()
                self.assertEqual(app.config['proxy_backends'][0]['model_formats'], {'Claude': ['anthropic']})

        app.proxy_model_formats_var.set('{"M":[" OpenAI-Responses ","responses"]}')
        app.add_or_update_proxy_backend()
        app.set_selected_proxy_backends_enabled(False)
        self.assertEqual(app.get_proxy_backends(enabled_only=True), [])
        app.set_selected_proxy_backends_enabled(True)
        self.assertEqual(app.get_proxy_backends(enabled_only=True)[0]['model_formats'], {'M': ['responses']})
        app.proxy_model_formats_var.set('')
        app.add_or_update_proxy_backend()
        self.assertNotIn('model_formats', app.config['proxy_backends'][0])
        self.assertEqual(app.config['proxy_backends'][0]['route_id'], 'route-a')

    def test_invalid_manual_proxy_formats_are_preserved_but_not_applied(self):
        app = self._proxy_editor()
        app.config_file = 'unused.json'
        endpoint = {'name': 'one', 'base_url': 'https://proxy.test/v1', 'api_key': 'fixture'}
        for invalid in ({'model_formats': {'M': []}}, {'formats': ['openai', 'unknown']}, {'format': 'invalid'}):
            with self.subTest(invalid=invalid):
                backend = {**endpoint, **invalid}
                config = {'model_mode': 'proxy', 'proxy_backends': [backend]}
                files = mock.mock_open(read_data=json.dumps(config))
                with mock.patch.object(star_fire.os.path, 'exists', return_value=True), mock.patch('builtins.open', files):
                    app.load_config()
                    app.refresh_proxy_backend_tree()
                    app.on_proxy_backend_select()
                    app.save_config(backup=False)
                saved = json.loads(''.join(call.args[0] for call in files().write.call_args_list))
                self.assertEqual(saved['proxy_backends'], [backend])
                with self.assertRaises(ValueError):
                    app.get_proxy_backends(enabled_only=True)
                with mock.patch.object(star_fire, 'urlopen') as open_url:
                    _, _, errors = app._read_inventory(app.config, None)
                self.assertTrue(errors)
                open_url.assert_not_called()
                app.add_or_update_proxy_backend()
                app._proxy_backends_changed.assert_not_called()

    def test_proxy_inventory_uses_primary_once_for_discovery_and_owner(self):
        config = {'model_mode': 'proxy', 'proxy_backends': [{
            'base_url': 'https://proxy.test/v1', 'api_key': 'fixture', 'format': 'openai',
            'formats': ['anthropic', 'responses', 'openai'],
            'model_formats': {'proxy-model': ['responses'], 'not-discovered': ['openai']},
        }]}
        response = io.BytesIO(b'{"data":[{"id":"proxy-model"}]}')
        with mock.patch.object(star_fire, 'urlopen', return_value=response) as open_url:
            models, _, errors = star_fire.StarFireAPP._read_inventory(config, None)
        open_url.assert_called_once()
        headers = open_url.call_args.args[0].headers
        self.assertEqual(headers['X-api-key'], 'fixture')
        self.assertNotIn('Authorization', headers)
        self.assertEqual(errors, [])
        self.assertEqual(models, {'anthropic': {'proxy-model': {}}})

    def test_proxy_inventory_sends_explicit_user_agent(self):
        config = {
            'model_mode': 'proxy',
            'proxy_backends': [
                {'base_url': 'https://proxy.test/v1', 'api_key': 'fixture', 'format': 'openai'},
            ],
        }
        response = io.BytesIO(b'{"data":[{"id":"proxy-model"}]}')
        with mock.patch.object(star_fire, 'urlopen', return_value=response) as open_url:
            models, _, errors = star_fire.StarFireAPP._read_inventory(config, None)

        request = open_url.call_args.args[0]
        self.assertEqual(request.headers['User-agent'], star_fire.PROXY_MODELS_USER_AGENT)
        self.assertEqual(request.headers['Authorization'], 'Bearer fixture')
        self.assertEqual(errors, [])
        self.assertIn('proxy-model', models['openai'])

    def test_primary_change_updates_one_proxy_owner_and_keeps_prices(self):
        app = object.__new__(star_fire.StarFireAPP)
        app.i18n = i18n.I18n('en_US')
        app._inventory_revision, app.quitting = 1, False
        app.config = {'model_mode': 'proxy', 'registered_models': ['remote', 'local'],
                      'model_prices': {'remote': {'engine': 'openai', 'ippm': '2.5'}},
                      'model_engines': {'local': 'ollama'},
                      'proxy_backends': [{'formats': ['responses', 'openai']}]}
        app.save_config = mock.Mock()
        app.model_categories = {}
        app.model_tree = mock.Mock()
        app.model_tree.selection.return_value = app.model_tree.get_children.return_value = ()
        app.status_label, app.starfire_log = mock.Mock(), mock.Mock()
        app._update_service_controls, app.update_model_colors, app.update_running_label = mock.Mock(), mock.Mock(), mock.Mock()
        app._applied = star_fire.RegistrationSettings('node', {**app.config, 'registered_models': ['remote']}, None, 0)
        app._editable_registration = lambda: app._applied
        app.tcp_server, app._process_generation = mock.Mock(), 1
        app._render_inventory(1, app.config, {'responses': {'remote': {}, 'local': {}}}, set(), [])
        self.assertEqual(app.config['model_engines'], {'remote': 'responses', 'local': 'ollama'})
        self.assertEqual(app.config['model_prices']['remote'], {'engine': 'responses', 'ippm': '2.5'})
        frame = json.loads(app.tcp_server.send_to_all_clients.call_args.args[0])
        self.assertEqual(frame['type'], 'model_prices')
        price, = frame['data']
        self.assertEqual((price['model'], price['engine'], price['ippm']), ('remote', 'responses', '2.5'))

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

    def test_node_request_errors_show_only_the_stage_and_http_status(self):
        app = object.__new__(star_fire.StarFireAPP)
        app._process_generation, app.user_stopped, app._gateway_online = 2, False, True
        app.starfire_log = mock.Mock()
        prefix = '2026/01/02 03:04:05 handle inference error: ts_ms=123 side=node fp=private event=inference_error '
        cases = [
            ('apply proxy backends error: private', 'config_error'),
            ('init proxy backend "private" error: private', 'config_error'),
            ('refresh selected models error: private', 'config_error'),
            ('open response connection for private: websocket connect error: wss://private?token=private', 'response_error'),
            (prefix + 'err="context deadline exceeded"', 'request_timeout'),
            (prefix + 'err="context canceled"', 'request_cancelled'),
            (prefix + 'err="upstream request failed"', 'upstream_connection_error'),
            (prefix + 'err="upstream failed, code=private"', 'upstream_error'),
            (prefix + 'err="read chat stream: unexpected EOF"', 'stream_incomplete'),
            (prefix + r'err="upstream stream: unexpected EOF\nprivate"', 'stream_incomplete'),
            (prefix + 'err="read upstream stream failed"', 'stream_error'),
            (prefix + 'err="invalid upstream event"', 'stream_error'),
            (prefix + 'err="decode chat stream failed"', 'stream_error'),
            (prefix + 'err="API error: status=4290 private"', 'request_error'),
            (prefix + 'err="private API error: status=401"', 'request_error'),
        ]
        for line, kind in cases:
            with self.subTest(kind=kind, line=line):
                self.assertEqual(star_fire.node_log_event(line), (kind, ''))
        self.assertIsNone(star_fire.node_log_event('ts_ms=123 side=node fp=private event=inference_cancel reason=response_ws_read_return'))
        for language in ('zh_CN', 'en_US'):
            app.i18n = i18n.I18n(language)
            for status in ('400', '401', '402', '403', '423', '429', '503'):
                event = star_fire.node_log_event(prefix + f'err="API error: status={status} (private), code=private"')
                self.assertEqual(event, ('upstream_http', status))
                app._apply_node_event(2, *event)
                message, color = app.starfire_log.call_args.args
                self.assertIn(f'HTTP {status}', message)
                self.assertNotIn('private', message)
                self.assertEqual(color, 'red')
        self.assertTrue(app._gateway_online)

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
        formats = ['openai', 'anthropic', 'responses']
        app.config = {'model_mode': 'proxy', 'registered_models': ['proxy-model'], 'max_connections': 3,
                      'proxy_backends': [{'base_url': 'https://example.test', 'api_key': 'fixture',
                                          'route_id': 'route-a', 'formats': formats,
                                          'model_formats': {'proxy-model': ['OpenAI-Responses']}}]}
        settings = star_fire.RegistrationSettings('', {**app.config, 'proxy_backends': []}, None, 0)
        app._apply_live_configuration(settings, ('proxy_backends',), 'proxy_backends')
        backend, = json.loads(app.tcp_server.send_to_all_clients.call_args.args[0])['data']
        self.assertEqual((backend['route_id'], backend['format'], backend['formats']), ('route-a', 'openai', formats))
        self.assertEqual(app._applied.config['proxy_backends'], [backend])
        self.assertEqual(backend['model_formats'], {'proxy-model': ['responses']})
        self.assertEqual(json.loads(app._node_messages['model_prices'])['data'][0]['engine'], 'openai')
        self.assertEqual(app._applied.pool, 3)
        app.config['proxy_backends'][0]['model_formats']['proxy-model'] = ['anthropic']
        app._apply_live_configuration(app._applied, ('proxy_backends',), 'proxy_backends')
        updated, = json.loads(app.tcp_server.send_to_all_clients.call_args.args[0])['data']
        self.assertEqual(updated['model_formats'], {'proxy-model': ['anthropic']})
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
