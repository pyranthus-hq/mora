import contextlib
import io
import json
import unittest
from unittest.mock import patch
from urllib.error import HTTPError
import check


class Response:
    def __init__(self, body):
        self.body = json.dumps(body).encode()
    def __enter__(self):
        return io.BytesIO(self.body)
    def __exit__(self, *args):
        pass


class Opener:
    def __init__(self, body):
        self.body = body
        self.requests = []
    def open(self, req, timeout):
        self.requests.append((req, timeout))
        return Response(self.body)


class PilotTests(unittest.TestCase):
    def test_bounded_request_and_output(self):
        opener = Opener({'value': [{'id': str(i), 'name': 'file', 'secret': 'ignored'} for i in range(10)], '@odata.nextLink': 'https://evil.example/steal'})
        items, more = check.fetch('token', check.drive_id('b!abc_-'), opener)
        self.assertEqual(len(opener.requests), 1)
        request, timeout = opener.requests[0]
        self.assertEqual(request.full_url, 'https://graph.microsoft.com/v1.0/drives/b!abc_-/root/children?$select=id,name,file&$top=5')
        self.assertEqual(timeout, 20)
        self.assertEqual(len(items), 5)
        self.assertEqual(set(items[0]), {'id', 'name'})
        self.assertTrue(more)
        self.assertEqual(check.SCOPE, ['https://graph.microsoft.com/Lists.SelectedOperations.Selected'])
        self.assertIsNone(check.NoRedirect().redirect_request(None, None, 302, '', {}, 'https://evil.example'))

    def test_empty_and_malformed(self):
        self.assertEqual(check.fetch('token', 'abc', Opener({'value': []})), ([], False))
        with self.assertRaises(ValueError):
            check.fetch('token', 'abc', Opener({}))
        for entry in ({'id': '1'}, {'name': 'file'}, {'id': '', 'name': 'file'}, None):
            with self.subTest(entry=entry), self.assertRaises(ValueError):
                check.fetch('token', 'abc', Opener({'value': [entry]}))

    def test_validation(self):
        self.assertEqual(check.guid('48f1898f-77d9-4a1b-bddc-1f49bb6dc134'), '48f1898f-77d9-4a1b-bddc-1f49bb6dc134')
        for bad in ('', '../x', 'https://evil.example', 'abc?x', 'abc/def'):
            with self.assertRaises(Exception):
                check.drive_id(bad)
        with contextlib.redirect_stderr(io.StringIO()):
            with self.assertRaises(SystemExit):
                check.main([])

    def test_no_response_or_token_in_error(self):
        import types
        constructor_args = {}
        def client(*args, **kwargs):
            constructor_args.update(kwargs)
            return types.SimpleNamespace(initiate_device_flow=lambda **kw: {'user_code': 'x', 'message': 'login'}, acquire_token_by_device_flow=lambda flow: {'access_token': 'SECRET'})
        fake = types.SimpleNamespace(PublicClientApplication=client)
        err = io.StringIO()
        with patch.dict('sys.modules', {'msal': fake}), patch.object(check, 'fetch', side_effect=HTTPError('https://secret', 403, 'SECRET', {}, None)), contextlib.redirect_stderr(err):
            rc = check.main(['--tenant', '48f1898f-77d9-4a1b-bddc-1f49bb6dc134', '--client', '48f1898f-77d9-4a1b-bddc-1f49bb6dc134', '--drive', 'b!abc'])
        self.assertEqual(rc, 1)
        self.assertEqual(constructor_args['exclude_scopes'], ['offline_access'])
        self.assertNotIn('SECRET', err.getvalue())


if __name__ == '__main__':
    unittest.main()
