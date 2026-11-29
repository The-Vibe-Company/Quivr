"""Provider transport owns endpoint admission, DNS caching, keep-alive and deadline cleanup."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import socket
import subprocess
import threading
import time
import unittest
from unittest.mock import patch

from quivr_plugin import system_one
from quivr_plugin.system_one import MODEL, SystemOne


class Transport(unittest.TestCase):
    def tearDown(self):
        system_one._close_pool()
        with system_one._DNS_LOCK:
            system_one._DNS_CACHE.clear()

    def test_dns_timeout_retains_no_paid_work_or_concurrency_slot(self):
        client = SystemOne('fixture-key', 'https://example.invalid/v1/systemone')
        lookups = []
        def timeout(*args, **kwargs):
            lookups.append((args, kwargs))
            raise subprocess.TimeoutExpired(args[0], kwargs['timeout'])
        with patch('subprocess.run', side_effect=timeout), \
             patch('quivr_plugin.system_one.socket.getaddrinfo', side_effect=AssertionError('DNS must be cancellable')):
            for _ in range(9):
                result = client.judge({}, {'q': {}}, time.monotonic() + 1)
                self.assertEqual(result.reason, 'deadline')
                self.assertTrue(result.retryable)
                self.assertEqual((result.scores, result.paid_calls, result.cost_cents), ({}, 0, 0))
        self.assertEqual(len(lookups), 9)
        for args, kwargs in lookups:
            self.assertGreater(kwargs['timeout'], 0)
            self.assertLessEqual(kwargs['timeout'], 1)
            self.assertNotIn('fixture-key', repr((args, kwargs)))
        # A subsequent request must still be admitted after timed-out hostname lookups.
        with patch('quivr_plugin.system_one.http.client.HTTPConnection.connect', side_effect=OSError):
            result = SystemOne('fixture-key', 'http://127.0.0.1').judge({}, {'q': {}}, time.monotonic() + 1)
        self.assertEqual(result.reason, 'transport failure')

    def test_bearer_credentials_require_https_or_numeric_loopback(self):
        for endpoint, allowed in [
            ('http://example.invalid', False), ('http://192.0.2.1', False),
            ('http://localhost', False), ('ftp://example.invalid', False),
            ('https://user:password@example.invalid', False),
            ('https://example.invalid', True), ('http://127.0.0.1', True), ('http://[::1]', True),
        ]:
            with self.subTest(endpoint=endpoint), \
                 patch('quivr_plugin.system_one.http.client.HTTPConnection.connect', side_effect=OSError) as connect:
                result = SystemOne('fixture-key', endpoint).judge({}, {'q': {}}, time.monotonic() + 1)
                self.assertEqual(result.reason, 'transport failure' if allowed else 'invalid endpoint')
                self.assertEqual(connect.call_count, int(allowed))
                self.assertEqual(result.paid_calls, 0)

    def test_dns_cache_reuses_successful_lookup_and_evicts_on_connect_failure(self):
        listener = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        listener.bind(('127.0.0.1', 0))
        listener.listen(4)
        self.addCleanup(listener.close)
        port = listener.getsockname()[1]
        resolved = [[int(socket.AF_INET), int(socket.SOCK_STREAM), 0, '', ['127.0.0.1', port]]]

        def fake_dns(*args, **kwargs):
            return subprocess.CompletedProcess(args[0], 0, stdout=json.dumps(resolved), stderr='')

        with patch('subprocess.run', side_effect=fake_dns) as run_dns:
            s1 = system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            peer1, _ = listener.accept()
            s1.close()
            peer1.close()
            s2 = system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            peer2, _ = listener.accept()
            s2.close()
            peer2.close()
            self.assertEqual(run_dns.call_count, 1)

            # Once connecting to the cached address fails, the entry is evicted and re-resolved.
            listener.close()
            with self.assertRaises(OSError):
                system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            self.assertEqual(run_dns.call_count, 1)
            with self.assertRaises(OSError):
                system_one.connect_socket(('cached.example.invalid', port), time.monotonic() + 2, [])
            self.assertEqual(run_dns.call_count, 2)

    def test_keep_alive_reuses_connection_discards_closed_idle_socket_and_never_resends_post(self):
        accepted = []
        received_posts = []
        drop_after_read = threading.Event()

        class KeepAliveServer(ThreadingHTTPServer):
            def get_request(self):
                conn, addr = super().get_request()
                accepted.append(conn)
                return conn, addr

        class Handler(BaseHTTPRequestHandler):
            protocol_version = 'HTTP/1.1'

            def log_message(self, *args):
                pass

            def do_POST(self):
                length = int(self.headers.get('Content-Length') or 0)
                body = json.loads(self.rfile.read(length))
                received_posts.append(body)
                if drop_after_read.is_set():
                    self.close_connection = True
                    return
                answers = {qid: {'type': 'noul', 'noul': 0.75} for qid in body['questions']}
                payload = json.dumps({'model': MODEL, 'answers': answers, 'usage': {'input_tokens': 10}}).encode()
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

        server = KeepAliveServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=server.serve_forever, kwargs={'poll_interval': 0.02}, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        self.addCleanup(system_one._close_pool)
        url = f'http://127.0.0.1:{server.server_address[1]}/v1/systemone'

        # Separate SystemOne instances share the pooled keep-alive socket.
        for _ in range(3):
            res = SystemOne('fixture-key', url).judge({'article': {'text': 'hi'}}, {'q0': {}}, time.monotonic() + 5)
            self.assertEqual(res.reason, '')
            self.assertEqual(res.scores, {'q0': 0.75})
            self.assertEqual(res.paid_calls, 1)
        self.assertEqual(len(accepted), 1)

        # Force the server side to close the idle socket before the next call:
        # _checkout_connection detects the peer FIN before sending and opens a fresh socket.
        accepted[0].shutdown(socket.SHUT_RDWR)
        accepted[0].close()
        deadline = time.monotonic() + 1.0
        pool_key = ('http', '127.0.0.1', server.server_address[1])
        while time.monotonic() < deadline:
            with system_one._POOL_LOCK:
                bucket = system_one._POOL.get(pool_key)
                alive = bool(bucket) and system_one._is_socket_alive(bucket[-1][1])
            if not alive:
                break
            time.sleep(0.005)
        res = SystemOne('fixture-key', url).judge({'article': {'text': 'hi'}}, {'q0': {}}, time.monotonic() + 5)
        self.assertEqual(res.reason, '')
        self.assertEqual(res.scores, {'q0': 0.75})
        self.assertEqual(res.paid_calls, 1)
        self.assertEqual(len(accepted), 2)

        # If the server drops the pooled connection AFTER reading the POST body,
        # SystemOne must never resend the paid POST or hide paid_calls/input_tokens.
        posts_before = len(received_posts)
        drop_after_read.set()
        res = SystemOne('fixture-key', url).judge({'article': {'text': 'hi'}}, {'q0': {}}, time.monotonic() + 5)
        self.assertEqual(res.reason, 'transport failure')
        self.assertTrue(res.retryable)
        self.assertEqual(res.paid_calls, 1)
        self.assertEqual(res.input_tokens, system_one.MAX_TOKENS)
        self.assertEqual(len(received_posts) - posts_before, 1)
