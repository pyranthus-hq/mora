# SharePoint selected-library pilot

A manual, opt-in access check for the **global Microsoft cloud**. It uses Microsoft Authentication Library (MSAL) device sign-in and requests one page of at most five library list entries (names and IDs only). It does not index, download bodies, or change SharePoint. A selected `read` grant itself permits reading content; the check deliberately does not exercise that access. The grant applies to the app and the signed-in user must also have access. List results can include folders as well as files, and can span the library rather than only its root. MSAL uses an in-memory token cache for this process; no persistent token cache is configured. The check explicitly excludes the `offline_access` scope. Do not commit IDs or output from real tenants.

## Setup by a tenant administrator

1. In Microsoft Entra admin center, **App registrations > New registration**, choose accounts in this organizational directory only. Record the Directory (tenant) ID and Application (client) ID. In **Authentication > Advanced settings**, enable **Allow public client flows**. No client secret or certificate is needed.
2. Under **API permissions**, add Microsoft Graph **Delegated** `Lists.SelectedOperations.Selected` and grant admin consent. Remove any other permission, including a default `User.Read`, unless separately needed. Selected consent alone grants access to no library. Do not add `Sites.Read.All` or `Sites.ReadWrite.All` to the pilot app.
3. Identify the exact target document library's Graph **site ID** and **list ID**. The site ID may be the full `hostname,site-collection-guid,web-guid` Graph ID; list ID is a GUID. Using an administrator's separate Graph Explorer or administrative tool with its own appropriate permissions, resolve the site and list (for example `GET /v1.0/sites/{hostname}:/sites/{site-path}` then `GET /v1.0/sites/{site-id}/lists` and locate the document library in the response). Confirm the list is the intended document library. Discovery access is separate from the pilot's runtime permissions; avoid recording tokens.
4. In that separate administrative tool, grant the pilot app `read` on **only** the selected list. [Microsoft documents](https://learn.microsoft.com/en-us/graph/api/list-post-permissions?view=graph-rest-1.0#permissions) `Sites.ReadWrite.All` as the least privileged delegated permission for the grant API; the administrator also needs sufficient SharePoint rights and consent for that separate tool. Substitute the exact IDs and app name into the following Graph request:

   ```http
   POST https://graph.microsoft.com/v1.0/sites/{site-id}/lists/{list-id}/permissions
   Content-Type: application/json

   {"grantedToV2":{"application":{"id":"{client-id}","displayName":"Mora SharePoint pilot"}},"roles":["read"]}
   ```

   A successful response is `201 Created`. Record the permission ID for later review or revocation. Review existing permissions so this app has no other grants. [Creating a list permission breaks inheritance](https://learn.microsoft.com/en-us/graph/permissions-selected-overview#how-selected-scopes-work-with-sharepoint-and-onedrive-permissions) at that list; assess tenant policy first. Disconnect the separate admin tool when finished. Do not give this broad setup permission to the pilot app.
5. Have an authorized user with access to this library run the check below. The delegated user's effective access is constrained by both their own access and the app's grant. Device code sign-in may be restricted by tenant policy. Never share the code or token with anyone.

## Alternative: offline application registration draft

[application.json](application.json) is a Microsoft Graph **create application request body** for an administrator to review and submit using their own separately authorized tool to `POST https://graph.microsoft.com/v1.0/applications` with `Content-Type: application/json`. It is not a complete manifest for replacing an existing app. Submission creates an app registration; this repository does not submit it. See Microsoft's [create application](https://learn.microsoft.com/en-us/graph/api/application-post-applications?view=graph-rest-1.0) documentation for the separate administrative privileges and role required. The request uses `AzureADMyOrg` for one tenant and `isFallbackPublicClient: true` for public client flows, including device code sign-in; see Microsoft's [device-code registration example](https://learn.microsoft.com/en-us/graph/tutorials/javascript).

The sole requested Microsoft Graph delegated permission is [`Lists.SelectedOperations.Selected`](https://learn.microsoft.com/en-us/graph/permissions-reference#listsselectedoperationsselected), ID `033b51ee-d6fa-4add-b627-ee680c7212b5`, represented as `Scope`. It does not grant consent or access. After creation, record the returned **appId** as the client ID, distinct from the application's object **id**, and the tenant ID. Graph-created registrations may need a corresponding service principal; follow Microsoft's [service principal creation guidance](https://learn.microsoft.com/en-us/graph/api/serviceprincipal-post-serviceprincipals?view=graph-rest-1.0) and its separate administrative permission requirements. Then continue at steps 2–5 above: grant delegated admin consent, identify the chosen library, and assign that library alone a `read` grant. Do not attach broad setup privileges to this app. No tenant ID, client secret, consent or resource grant is included in the draft.

## Run

Requires Python 3.9+ and network access to `login.microsoftonline.com` and `graph.microsoft.com`. Install Microsoft's MSAL in a disposable environment:

```sh
cd examples/sharepoint-pilot
python3 -m venv .venv
.venv/bin/python -m pip install 'msal>=1.30,<2'
.venv/bin/python check.py --tenant TENANT_GUID --client CLIENT_GUID --site 'SITE_ID' --list LIST_GUID
```

Follow the device login prompt. JSON contains `items` and `more_available`; an empty array means no entries were returned on this page. Only the first page is read, and returned next links are never followed. Errors are intentionally generic so bearer tokens and server responses are not printed. A 403 can mean missing consent, selected grant, or user access; check those in the tenant. The exact list-items operation with a delegated list-selected grant and tenant configuration must be confirmed in a test tenant; the [list-items operation table](https://learn.microsoft.com/en-us/graph/api/listitem-list?view=graph-rest-1.0#permissions) lists broader scopes while the [selected permissions model](https://learn.microsoft.com/en-us/graph/permissions-selected-overview) describes list-scoped access. Do not broaden access to make a failed test pass without an explicit decision.

Run synthetic tests without MSAL or a tenant:

```sh
python3 -m unittest discover -s examples/sharepoint-pilot -p 'test_*.py' -v
```

References: [Selected permissions](https://learn.microsoft.com/en-us/graph/permissions-selected-overview), [create list permission](https://learn.microsoft.com/en-us/graph/api/list-post-permissions?view=graph-rest-1.0), [list items](https://learn.microsoft.com/en-us/graph/api/listitem-list?view=graph-rest-1.0), [MSAL device flow](https://learn.microsoft.com/en-us/entra/msal/python/getting-started/acquiring-tokens#device-code-flow).
