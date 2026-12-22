import contextlib
import io
import json
from pathlib import Path
import types
import unittest
from unittest.mock import patch
from urllib.error import HTTPError
import check

GUID = '48f1898f-77d9-4a1b-bddc-1f49bb6dc134'
SITE = 'contoso.sharepoint.com,' + GUID + ',' + GUID
ARGS = ['--tenant', GUID, '--client', GUID, '--site', SITE, '--list', GUID]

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

def entry(i):
    return {'id': str(i), 'fields': {'FileLeafRef': 'file', 'secret': 'ignored'}}

class PilotTests(unittest.TestCase):
    def test_offline_registration_request(self):
        body = json.loads((Path(__file__).parent / 'application.json').read_text())
        self.assertEqual(body, {
            'displayName': 'Mora SharePoint pilot',
            'signInAudience': 'AzureADMyOrg',
            'isFallbackPublicClient': True,
            'requiredResourceAccess': [{
                'resourceAppId': '00000003-0000-0000-c000-000000000000',
                'resourceAccess': [{'id': '033b51ee-d6fa-4add-b627-ee680c7212b5', 'type': 'Scope'}],
            }],
        })

    def test_bounded_request_and_output(self):
        opener = Opener({'value': [entry(i) for i in range(10)]})
        items, more = check.fetch('token', SITE, GUID, opener)
        self.assertEqual(len(opener.requests), 1)
        request, timeout = opener.requests[0]
        self.assertEqual(request.full_url, 'https://graph.microsoft.com/v1.0/sites/' + SITE + '/lists/' + GUID + '/items?$select=id&$expand=fields($select=FileLeafRef)&$top=5')
        self.assertEqual(request.get_header('Authorization'), 'Bearer token')
        self.assertEqual(timeout, 20)
        self.assertEqual(len(items), 5)
        self.assertEqual(set(items[0]), {'id', 'name'})
        self.assertTrue(more)
        self.assertTrue(check.fetch('token', SITE, GUID, Opener({'value': [], '@odata.nextLink': 'https://evil.example/steal'}))[1])
        self.assertEqual(check.SCOPE, ['https://graph.microsoft.com/Lists.SelectedOperations.Selected'])
        self.assertIsNone(check.NoRedirect().redirect_request(None, None, 302, '', {}, 'https://evil.example'))

    def test_empty_malformed_and_large(self):
        self.assertEqual(check.fetch('token', SITE, GUID, Opener({'value': []})), ([], False))
        for body in ({}, {'value': [{'id': '1'}]}, {'value': [{'fields': {'FileLeafRef': 'x'}}]}, {'value': [None]}, {'value': [], 'padding': 'x' * (1024 * 1024)}):
            with self.subTest(body=str(body)[:80]), self.assertRaises(ValueError):
                check.fetch('token', SITE, GUID, Opener(body))

    def test_validation(self):
        self.assertEqual(check.site_id(SITE), SITE)
        self.assertEqual(check.site_id(GUID), GUID)
        for bad in ('', '../x', 'https://evil.example', 'abc?x', 'a/b,' + GUID + ',' + GUID):
            with self.assertRaises(Exception):
                check.site_id(bad)
        with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
            check.main([])

    def test_auth_failures(self):
        for flow, result, expected in (({}, {}, 'Could not start'), ({'user_code': 'x', 'message': 'login'}, {}, 'Sign-in failed')):
            app = types.SimpleNamespace(initiate_device_flow=lambda **kw: flow, acquire_token_by_device_flow=lambda _: result)
            fake = types.SimpleNamespace(PublicClientApplication=lambda *a, **kw: app)
            err = io.StringIO()
            with self.subTest(expected=expected), patch.dict('sys.modules', {'msal': fake}), contextlib.redirect_stderr(err):
                self.assertEqual(check.main(ARGS), 1)
                self.assertIn(expected, err.getvalue())

    def test_main_success_and_wrong_grant(self):
        constructor_args = {}
        def client(*args, **kwargs):
            constructor_args.update(kwargs)
            return types.SimpleNamespace(initiate_device_flow=lambda **kw: {'user_code': 'x', 'message': 'login'}, acquire_token_by_device_flow=lambda flow: {'access_token': 'SECRET'})
        fake = types.SimpleNamespace(PublicClientApplication=client)
        out, err = io.StringIO(), io.StringIO()
        with patch.dict('sys.modules', {'msal': fake}), patch.object(check, 'fetch', return_value=([{'id': '1', 'name': 'file'}], False)) as fetch, contextlib.redirect_stderr(err), contextlib.redirect_stdout(out):
            self.assertEqual(check.main(ARGS), 0)
        fetch.assert_called_once_with('SECRET', SITE, GUID)
        self.assertEqual(json.loads(out.getvalue()), {'items': [{'id': '1', 'name': 'file'}], 'more_available': False})
        self.assertEqual(constructor_args['exclude_scopes'], ['offline_access'])
        out, err = io.StringIO(), io.StringIO()
        with patch.dict('sys.modules', {'msal': fake}), patch.object(check, 'fetch', side_effect=HTTPError('https://secret', 403, 'SECRET', {}, None)), contextlib.redirect_stderr(err), contextlib.redirect_stdout(out):
            self.assertEqual(check.main(ARGS), 1)
        self.assertEqual(out.getvalue(), '')
        self.assertIn('selected read grant', err.getvalue())
        self.assertNotIn('SECRET', err.getvalue())

if __name__ == '__main__':
    unittest.main()
