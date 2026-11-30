#!/usr/bin/env python3
"""Opt-in, single-page SharePoint library metadata check."""
import argparse
import json
import re
import sys
import uuid
from urllib.error import HTTPError, URLError
from urllib.request import HTTPRedirectHandler, Request, build_opener

SCOPE = ['https://graph.microsoft.com/Lists.SelectedOperations.Selected']


def guid(value):
    try:
        return str(uuid.UUID(value))
    except (ValueError, AttributeError):
        raise argparse.ArgumentTypeError('must be a GUID') from None


def drive_id(value):
    if not re.fullmatch(r'[A-Za-z0-9_!~-]{1,512}', value):
        raise argparse.ArgumentTypeError('invalid Graph drive ID')
    return value


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def fetch(token, drive, opener=None):
    url = ('https://graph.microsoft.com/v1.0/drives/' + drive +
           '/root/children?$select=id,name,file&$top=5')
    request = Request(url, headers={'Authorization': 'Bearer ' + token, 'Accept': 'application/json'})
    with (opener or build_opener(NoRedirect())).open(request, timeout=20) as response:
        data = json.load(response)
    if not isinstance(data, dict) or not isinstance(data.get('value'), list):
        raise ValueError('unexpected Graph response')
    items = []
    for item in data['value'][:5]:
        if not isinstance(item, dict) or not isinstance(item.get('id'), str) or not item['id'] or not isinstance(item.get('name'), str) or not item['name']:
            raise ValueError('malformed Graph entry')
        items.append({'id': item['id'], 'name': item['name']})
    return items, bool(data.get('@odata.nextLink'))


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--tenant', required=True, type=guid, help='Entra tenant ID (GUID)')
    parser.add_argument('--client', required=True, type=guid, help='public app client ID (GUID)')
    parser.add_argument('--drive', required=True, type=drive_id, help='chosen library Graph drive ID')
    args = parser.parse_args(argv)
    try:
        import msal
        app = msal.PublicClientApplication(args.client, authority='https://login.microsoftonline.com/' + args.tenant, exclude_scopes=['offline_access'])
        flow = app.initiate_device_flow(scopes=SCOPE)
        if 'user_code' not in flow:
            print('Could not start device sign-in. Check app registration and tenant policy.', file=sys.stderr)
            return 1
        print(flow['message'], file=sys.stderr)
        result = app.acquire_token_by_device_flow(flow)
        token = result.get('access_token')
        if not token:
            print('Sign-in failed or expired. Check consent and tenant policy.', file=sys.stderr)
            return 1
        items, more = fetch(token, args.drive)
        print(json.dumps({'items': items, 'more_available': more}, ensure_ascii=True))
        return 0
    except (HTTPError, URLError, TimeoutError, OSError, ValueError):
        print('Access check failed. Verify the chosen library, selected read grant, user access, and network.', file=sys.stderr)
        return 1
    except ImportError:
        print('Install MSAL as documented in README.md.', file=sys.stderr)
        return 1
    except Exception:
        # Authentication libraries can include sensitive server details in exceptions.
        print('Sign-in or access check failed. Check configuration and tenant policy.', file=sys.stderr)
        return 1


if __name__ == '__main__':
    sys.exit(main())
