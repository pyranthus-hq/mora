# The Mora guide

Mora gives AI agents a shared memory that lives on your computer. This guide
explains setup, daily use, permissions, backup, and repair. For code details,
read the [architecture documents](architecture/00-overview.md).

- [Install](#install)
- [Full Disk Access on macOS](#full-disk-access-on-macos)
- [First setup](#first-setup)
- [Connect data](#connect-data)
- [Give Mora to an agent](#give-mora-to-an-agent)
- [Companion](#companion)
- [Daily use](#daily-use)
- [Corrections and removal](#corrections-and-removal)
- [Schedules and durable loops](#schedules-and-durable-loops)
- [Update](#update)
- [Uninstall](#uninstall)
- [Backup and sharing](#backup-and-sharing)
- [Settings and environment variables](#settings-and-environment-variables)
- [How search works](#how-search-works)
- [Privacy boundary](#privacy-boundary)
- [Troubleshooting](#troubleshooting)

## Install

Mora is beta software. Back up important data. Check cited source records
before you act on an answer.

To have Claude Code, Codex, or Cursor install and configure Mora interactively, start with the
[copy setup prompt](../README.md#copy-setup-prompt) (which follows the
[agent setup runbook](agent-setup.md)).

The commands below install the latest stable release, **v0.17.2**. Each one
downloads the installer from the `v0.17.2` tag and selects that version. Do not
use the installer scripts on the `main` branch for a stable install: their
default version can differ from the latest stable release.

### macOS: signed Mora.app

The direct installer is the recommended path. It downloads the release,
checks its checksum, Apple signature, notarization ticket, app identity,
architecture, and version. It installs `~/Applications/Mora.app` and links the
`mora` command to the app's executable. It does not clear quarantine or sign
the app again.

```bash
(
  set -eu
  mora_installer="$(mktemp "${TMPDIR:-/tmp}/mora-install.XXXXXX")"
  trap '/bin/rm -f "$mora_installer"' EXIT
  curl -fsSLo "$mora_installer" https://raw.githubusercontent.com/pyranthus-hq/mora/v0.17.2/install-app.sh
  VERSION=0.17.2 sh "$mora_installer"
)
mora version
```

The app is the Full Disk Access target for iMessage, WhatsApp, and Apple
Calendar. Install it before you grant that permission.

#### Homebrew Cask

The public [Homebrew Cask](homebrew.md#installation-and-updates) installs the
signed app in `/Applications/Mora.app`. Run `brew tap pyranthus-hq/tap` and
`brew install --cask pyranthus-hq/tap/mora`. The cask installs the version in
the [public cask file](https://github.com/pyranthus-hq/homebrew-tap/blob/main/Casks/mora.rb),
which can be older than v0.17.2. Run `mora version` to check. Do not use the old raw-binary Cask.
Installation does not configure connectors or an update schedule. `auto_updates`
is omitted because it cannot enable scheduling.

`mora upgrade` replaces the whole app bundle. It checks the new bundle before
the swap and checks it again after the swap. It restores the old bundle if the
post-swap check fails. Never replace only
`Mora.app/Contents/MacOS/mora`. That breaks the bundle signature.

Mora v0.12.0 came before whole-app self-update. If you still run that version,
run the `install-app.sh` command above once instead of using its `mora upgrade`.
Later app versions use the whole-bundle update path.

One real signed v0.12.3 to v0.12.4 update preserved iMessage and Apple Calendar
access without another grant on one tested Mac. This is useful evidence, not a
guarantee for every Mac. A valid signature alone does not prove that protected
reads still work. Run `mora doctor` and a protected sync after every update.

### Linux and standalone compatibility

```bash
curl -fsSL https://raw.githubusercontent.com/pyranthus-hq/mora/v0.17.2/install.sh | VERSION=0.17.2 sh
```

The script checks the release SHA-256 checksum. On macOS, new installs should
use `Mora.app` instead. The standalone file remains for old installs and Linux.

### Windows

Run this in PowerShell:

```powershell
iwr https://raw.githubusercontent.com/pyranthus-hq/mora/v0.17.2/install.ps1 -OutFile $env:TEMP\install-mora.ps1; powershell -ExecutionPolicy Bypass -File $env:TEMP\install-mora.ps1 -Version 0.17.2
```

The installer checks the release checksum, installs `mora.exe` under
`%LOCALAPPDATA%\Mora\bin`, and adds that folder to your user PATH. Open a new
PowerShell window after install.

The Windows file is not signed. SmartScreen may warn. Check that the installer
reported a valid checksum before you choose **More info > Run anyway**. You can
also run:

```powershell
Unblock-File "$env:LOCALAPPDATA\Mora\bin\mora.exe"
```

Windows supports Gmail, Google Calendar, folders, GitHub Issues, notes, and
local Ollama embeddings. iMessage, Apple Calendar, and Address Book need macOS.

### Build from source

Mora needs Go 1.25 or later. It is pure Go and does not need CGO.

```bash
go install github.com/pyranthus-hq/mora/cmd/mora@latest
```

A source build reports version `dev` and does not update itself. Build again to
update it. Source builds include only a non-secret Google OAuth placeholder.
Set `MORA_GOOGLE_CREDENTIALS` to your own client JSON before Google setup.

## Full Disk Access on macOS

iMessage, WhatsApp, and Apple Calendar use local files. macOS protects them with
Full Disk Access. Mora cannot grant this permission or confirm that you clicked a screen.
It can only test whether the read works.

1. Install the signed `Mora.app`.
2. Open **System Settings**.
3. Open **Privacy & Security**.
4. Open **Full Disk Access**.
5. Press **+**. Choose `/Applications/Mora.app` for a Homebrew install or
   `~/Applications/Mora.app` for a direct install. Press Command-Shift-G and
   enter the path if the file chooser does not show it.
6. Turn Mora on. If macOS asks, quit and reopen Mora or your terminal.
7. Run `mora doctor`.
8. Run `mora sync imessage`, `mora sync whatsapp`, or `mora sync applecalendar`
   for each source you use.

If you granted access to an older standalone Mora, keep that old entry until
the checks pass through `Mora.app`. You can then remove the old entry yourself.

Scheduled jobs must use the same app identity. When Mora runs inside the signed
app, `mora schedule install` creates a macOS job that starts the app through
LaunchServices. Reinstall each existing job after you move from a standalone
binary:

```bash
mora schedule install ingest-hourly
mora schedule install pulse-daily
```

The macOS app launcher waits for the command but does not return the inner
command's exit code. Mora therefore records source and producer receipts. Use
`mora doctor` and `mora sync status` as the result, not the launcher's status.

### What Mora reads

- iMessage opens `~/Library/Messages/chat.db` with SQLite `mode=ro`.
- Apple Calendar opens its live SQLite store with `mode=ro` and
  `query_only(1)`. It does **not** use `immutable=1`, because that could ignore
  current write-ahead-log changes.

Mora does not write to either source database.

## First setup

Mora is your local evidence store and your agent is the conversational interface.
After you connect a source, ask a concrete question such as **“what did Sam and I
decide about the launch?”** or **“what's on my calendar next week?”** Reading and
searching retrieve evidence only. Saving a durable memory requires explicit write
consent; you can disable a connector or delete a saved memory whenever you choose.


```bash
mora init
mora doctor
```

The verified-onboarding foundation can also be reconciled independently:

```bash
mora setup --plan        # read-only: config/vault/index/token-storage checks
mora setup               # repair and verify that local foundation (in a terminal)
mora setup status --json # machine-readable foundation status
```

This first `mora setup` slice deliberately does not yet verify connector reads,
MCP registration, schedules, updates, or retrieval. It will not call those
external flows or claim Mora is fully usable.

The default vault is `~/vault/mora`. To choose another path:

```bash
mora init --vault /absolute/path/to/mora
```

### Four similar words

| Word | Meaning |
| --- | --- |
| Connect | Set up a source, enable it, and get its first data in one flow. |
| Enable | Allow a connector to run. This alone does not mean data was pulled. |
| Ingest | Read enabled sources and write the current data into the local vault. Use it for first load and backfill. |
| Sync | Refresh a source that is already set up. |

`mora connectors disable <name>` stops future reads. It does not remove old
memories. `mora forget` is the lasting local removal tool.

## Connect data

Mora has seven main connectors: Gmail, Google Calendar, filesystem, iMessage,
WhatsApp, Apple Calendar, and GitHub Issues.

See their state with:

```bash
mora connectors list
mora connectors list --json
mora connectors setup
```

### A folder

A folder is the fastest setup because it needs no login:

```bash
mora connect filesystem ~/Documents/notes
mora connect filesystem ~/code/acme --name acme
```

Run the same command again to read changes. Or use:

```bash
mora sync filesystem
```

Mora reads text and common project files, including Markdown, JSON, YAML, TOML,
CSV, Word `.docx`, and text-based PDF files. It has no OCR, so it cannot read a
scanned image-only PDF.

The longer form can add a source before it runs:

```bash
mora sources add filesystem --name acme --path ~/code/acme --scope project:acme
mora sources list --json
mora connectors enable filesystem
mora ingest run --source acme
```

Source names are case-insensitive; reconnecting the same folder preserves its existing source name.

`mora sources list --json` emits the `mora.sources.list` v1 receipt. Its
configured-source array lives under `sources`, and is `[]` when none exist. An
iMessage row can carry `chats`, for example "7 of 60 chats", and a `warning` when
more than half of the active chats are not copied.

`mora sources verify --json` checks each enabled Gmail connection's live account
identity using its existing credential. The `mora.sources.verify` v1 receipt
distinguishes verified, unbound, mismatch, duplicate-account, unavailable and
disabled accounts. Different labels resolving to one mailbox are not separate
coverage. This check does not reconnect accounts, inspect message bodies, verify
aliases or establish inbox completeness. Google sync rejects an unavailable or mismatched live mailbox before reading its
cursor or writing source records. This shared guard applies to both Gmail and
Google Calendar, because the same credential owns both APIs.

Google ingest binds saved cursors to the authenticated mailbox. A changed or
previously unbound identity requires a new snapshot; a recent sync timestamp
alone does not establish coverage. Gmail reads use bounded, cancellable retries
for rate limits and transient server errors. A failed message read stops the
page unless the message was deleted (404).

To review recently changed email threads by source event time:

```bash
mora list --source gmail --event-since-hours 168 --limit 100 --json
```

This orders explicit source timestamps before applying the limit, excluding
unknown and future event times. `--event-since-hours` is an explicit positive
window from 1 through 8784; omit it to disable event filtering (zero is a usage
error). `mora list --source gmail --json` also echoes the applied `source` even
without an event window. Verified Gmail message correspondence includes
the newest message excerpt. The bounded result is recent stored activity, not
proof of a complete inbox or a list of messages requiring replies.

Authored records are excluded from event lists by default. To explicitly include
their stored write time, use:

```bash
mora list --event-since-hours 24 --include-authored-writes --limit 200 --json
```

The MCP equivalent is `list_memory` with `event_since_hours: 24` and
`include_authored_writes: true` (the list-only `since_hours` alias also works).
The opt-in requires an event window and is echoed only when true. Opted-in rows
include `event_source`: `authored_write` for authored `created_at` placement,
`message_evidence` or `occurred_at` for connector events. Missing, malformed,
zero, and future authored times are excluded. Selection and ordering happen
before the limit; ordinary filesystem documents are excluded.

Event-window lists hide unconfirmed (`tentative`) agent notes, even with the
opt-in. This holds for `mora list --event-since-hours` and for MCP
`list_memory`. Mora removes them before it applies the limit, so drafts never
crowd out confirmed notes. To see them, run `mora list` without
`--event-since-hours`, or `mora confirm --list`.

**Resync limitation:** imported agent-note mirrors are also authored. A
filesystem resync that rematerializes them (including after a file mtime change)
rewrites `created_at`, so old notes can re-enter this window in bulk. This flag
is therefore default off; consumers requiring protection from resync floods
must leave it off. A native `mora write` record uses its stored creation time;
index rebuilds do not refresh that time. This opt-in does not change search,
default event lists, or connector activity stamps.

`mora search <query> --source gmail|imessage|calendar[:account] --json` applies
the same pre-ranking connector filter as `search_memory` and echoes it under
`source`; rows keep their full metadata (`meta.occurred_at`, message evidence)
so a caller can judge recency and participation without a second read.

Gmail message evidence on `mora search`, this listing and `read_memory`
`evidence_ref` receipts may carry a reading projection beside the source text:
`readable` (bounded; `readable_truncated` when shortened) and `omitted`, the
labels for what was set aside — `earlier quoted messages`, `image and link
markup`, `hidden formatting characters`, `tracking markup`, `signature`. The
projection is deterministic, never replaces `snippet` or the stored body, and is
absent when nothing was set aside. Show the source text whenever a reader needs
to verify wording; the projection is for reading, not for citation.


### Coverage release behavior

This release keeps default list and search eligibility and ranking unchanged.
The new source and event-time forms are opt-in, and readable fields are
additive beside existing source text. Google sync identity verification is a
fail-closed safety fix: an unverified or mismatched credential now reports an
error rather than silently ingesting a mailbox under the wrong source.

### Frozen readable fixtures

`internal/readable/testdata/email-projection.json` is an anonymized, real-shape
reading-projection corpus. It contains only synthetic addresses and text. A PR
that changes it or a frozen contract golden under
`internal/mora/testdata/contracts/` must include a non-empty `Golden change
reason:` line in its PR body. CI checks this on pull requests that modify either
corpus, including when the PR body is edited. The check reads the body as data
and never executes it; fork PRs are checked the same way. Maintainers may use
the documented emergency bypass only by changing that workflow with review, not
by omitting the reason.

The connector verbs also take `--json`:

- `mora connect filesystem <path> --json` emits the `mora.connect.filesystem`
  v1 receipt with the registered source name, the resolved path, the scope, and
  how many files the first walk indexed.
- `mora sync <source> --json` emits a `mora.sync.<source>` v1 receipt with the
  source name and the item count that run pulled.
- `mora ingest run --all --json` (or `--source <name> --json`) emits the
  `mora.ingest.run` v1 receipt with the item count and how many sources failed.
  A run that ingests some items and then fails still emits the receipt before it
  exits non-zero, so the count of what landed is never lost to an error. A run
  that fails before ingesting anything — an unknown source, a disabled source, a
  missing selector — emits no receipt, because a usage error is not a result.

Under `--json` these commands send their progress lines and resumable-failure
warnings to stderr, so stdout stays exactly one JSON document.

### Gmail and Google Calendar

```bash
mora connect google
```

Mora opens a browser for OAuth. OAuth is Google's approval flow. Mora requests
only `gmail.readonly` and `calendar.readonly`. You must review and approve the
screen yourself.

Google may show that Mora's shared OAuth app is unverified or may limit test
users. You can use your own installed-app OAuth client:

```bash
export MORA_GOOGLE_CREDENTIALS=/absolute/path/to/oauth_client.json
mora connect google
```

For a second account:

```bash
mora connect google --account work
```

Each account has its own token and sync state. Gmail gets the last 90 days by
default. Change the saved window with:

```bash
mora connect google --since-days 365
```

Calendar uses a fixed window of about six months back and three months ahead.
Refresh the accounts with `mora sync google`. Remove local Google tokens with
`mora disconnect google`. That command does not delete Gmail or Calendar data.

`mora sync google --json` includes `gmail_runs` when Gmail run measurements are
available, one entry per source instance. The matching ingest operation receipt
also records them when possible. Counts for history, thread list, and thread get
are request attempts, including retries; each source run uses a fresh fetcher.
`delta_class` is `initial_backfill`, `expired_history`, `empty_delta`,
`label_churn`, or `new_threads`. Despite its name, `new_threads` means a typed
message addition affected a thread; it does not establish that a thread was
created. Typed additions take precedence over other history. Deletion-only,
label-and-deletion, ambiguous untyped, and incomplete history are unclassified
and use an empty string. Missing run data is absent, not a zero-count run. If
the optional operation receipt metrics cannot be saved, Mora warns; the sync
outcome and freshness still reflect the connector result.

On WSL, Mora may print the OAuth URL instead of opening it. Open the URL in the
Windows browser. Keep the command running while the browser returns to the
loopback address at `127.0.0.1`.

### GitHub Issues

```bash
mora connect github --repo pyranthus-hq/mora
mora connect github --repo owner/repo --repo owner/second-repo
```

`--repo` is repeatable and sets the repository allowlist. Without it, Mora uses
its built-in default list. Mora reads issues. It does not create, edit, close,
assign, or act on them.

Public repositories work without a token at GitHub's lower rate limit. For a
private repository or a higher limit, give the process a read-only token:

```bash
export MORA_GITHUB_TOKEN=github_pat_...
mora sync github
```

Mora does not save this token. It keeps issue number, title, body, state,
labels, assignees, URL, GitHub times, and local read time. It also keeps an
immutable local receipt for each update in the state directory. A close or
reopen updates the same stable issue memory.

A failed or partial GitHub sync is shown in `mora sync status`. Old indexed data
stays searchable and may be stale.

### iMessage

```bash
mora connect imessage
mora connect imessage --since-days 365
mora connect imessage --json --progress  # versioned NDJSON progress and final receipt
```

By default, Mora ingests the last **365 days**. Connect and sync output state the effective
window; pass `--since-days N` to choose another value. A negative `--since-days` asks for
all available history, which can be large.
Mora keeps every message in that window. A short conversation is one memory. When a
conversation is too long for one memory, the newest messages stay in
`imessage_chat/<id>` and the older ones move to `imessage_chat/<id>~p1`, `~p2` and so
on. Search, people and briefs treat them as one chat, and
`mora forget --chat 'imessage_chat/<id>'` removes them all. A message you delete in
Messages after a sync stays in Mora; use `mora forget` to remove the chat.

Mora uses Address Book locally to map handles to names. It sends no message data.

When Mora shows chat text, in the MCP tools and on the command line, each message
starts with its time and its writer: `[14:05] Rosa Field: …`. Your own messages say
`Me (the owner)`, and a message without a recorded sender says `Unknown sender`. A
piece that starts in the middle of a message opens with, for example,
`(2026-05-04 14:05, Rosa Field, continued)`. The stored files do not change for this.

To sync only selected chats, use their exact conversation IDs from previously
imported iMessage memories. Repeat `--chat-guid` to set the complete list.

```bash
mora connect imessage --chat-guid 'imessage_chat/<guid>' --chat-guid 'imessage_chat/<another-guid>'
```

Manual and scheduled syncs use the saved selection. Existing deny rules still
apply. Previously imported conversations stay in the vault. To copy every
eligible chat again:

```bash
mora connect imessage --all-chats
```

`mora doctor`, `mora sources list` and the health that agents see show how many
chats Mora copies, for example "7 of 60 chats". The second number counts the
chats with a message in the last 30 days. When `--since-days` is
shorter than 30, it counts only those days. Chats that a deny rule or `mora forget`
keeps out are in neither number.
Mora warns when more than half of them
are not copied. The count comes from the last clean sync. Mora shows no count
when that sync failed, is too old, or used other chat settings.

If setup reports a permission error, complete the
[Full Disk Access steps](#full-disk-access-on-macos), then run:

```bash
mora sync imessage
```

### WhatsApp

WhatsApp v1 reads WhatsApp Desktop's own local macOS store. Enabling consent and
ingestion are intentionally separate; there is no login or `connect` verb:

```bash
mora connectors enable whatsapp
mora ingest run --source whatsapp
```

The default window is 90 days. One chat becomes one memory, newest messages are
kept when a transcript exceeds its byte budget, and non-text messages use typed
placeholders. Group sender names come from WhatsApp's group-member records with
the message push name as a fallback.

WhatsApp uses a two-lane relevance gate. Direct chats enter the
`personal_action` lane and may contribute evidence-backed obligations. A group
can enter the informational `intelligence` lane only when you sent at least one
message there during the ingest window and it has substantive text or
recoverable contact/location/document structure. Message volume by other people
never raises a group's priority. Groups you did not participate in, along with
reaction-only, repeated-media-only, system-only, and low-information changes,
are acknowledged without being displayed. Group traffic cannot create tasks or
urgent items. Surfaced items include the chosen lane and inclusion rationale.

Refresh it with:

```bash
mora sync whatsapp
```

### Apple Calendar

```bash
mora connectors enable applecalendar
mora ingest run --source applecalendar
```

There is no account login. Full Disk Access is the permission gate. Mora writes
one memory per event and reads attendees and organizer data. A 180-day forward
limit prevents large subscribed calendars from filling the vault.

Refresh it with:

```bash
mora sync applecalendar
```

### Ingest all enabled sources

```bash
mora ingest run --all
```

Mora continues after one source fails so later sources still run and the index
still rebuilds. The final command still returns an error and names each failed
source. This keeps the snapshot honest.

## Give Mora to an agent

### MCP over standard input and output

MCP is a standard way for an agent to call tools. Use:

```bash
claude mcp add mora -s user -- mora mcp serve
codex mcp add mora -- mora mcp serve
```

Or add this to another MCP client:

```json
{
  "mcpServers": {
    "mora": { "command": "mora", "args": ["mcp", "serve"] }
  }
}
```

Mora provides 13 tools: write, read, search, list, calendar events, delete, context,
think, entity list, entity detail, digest, brief, and meeting prep. Use
`calendar_events` for exact date, day, and week questions rather than keyword search.

### Agent Plugins package

Release assets include a portable Agent Plugins 1.0 archive. It contributes the
Mora stdio MCP declaration plus first-party skills for read-only recall, explicit
memory capture, dining recommendations, and the advanced daily brief operator
loop. The package does not contain a Mora binary, credentials, vault data, state,
or generated memories.

Install `mora` separately and make it visible on the client's `PATH`. GUI clients
can inherit a different `PATH` than a terminal; if MCP startup says the `mora`
command is unavailable, fix that executable discovery rather than putting a
machine-specific path in the package.

Read the client's enable screen before installing: a compatible client may start
`mora mcp serve` from `mcp.json`, and retrieved results may be processed by that
client's configured model provider. Prefer `propose` or `readonly` until you are
comfortable with the client's tool-approval UX. Agent skills activate on user
requests; they do not guarantee a session-start brief. The Claude marketplace
wrapper intentionally keeps MCP setup explicit rather than adding an automatic
`.mcp.json` startup declaration.

### Ask Mora what it can do

An agent does not have to guess. One command answers it:

```bash
mora capabilities --json
```

The reply is a single document with these field groups:

| Field | What it holds |
|---|---|
| `mora_version` | The build you are talking to. |
| `commands` | Every command path, with its `kind`, its `platform`, its `json_contract` (`result`, `receipt`, or `exempt`), its `payload` schema name, and, on exempt rows, the `reason` it emits no result document. |
| `connectors` | Every connector Mora can ingest, with its display name, its label, whether it needs a login, whether it is ingesting, whether its items are future-dated, and its feature block. |
| `schemas` | Every published CLI payload schema name and its version. |
| `error_codes` | Every published error code, its class, its connector `error_class` where it has one, its exit code, whether a retry can succeed, and its meaning. |
| `exit_codes` | The allocated process exit codes (1, 2, and 10), the reserved range, and the first code a future release may allocate. |
| `mcp` | The write policy in force on this machine, the 13 MCP tool names, and the payload schema version for each tool. |
| `features` | Top-level support for repair and deep links. |

Support is reported with three words and only three: `supported`, `unsupported`,
and `planned`. Read the word, not the presence of the field.

Repair remains `unsupported`. Deep-link delivery is `supported` at the top
level and for Gmail, Google Calendar, and GitHub; connectors without a stable
provider link remain honestly `unsupported`. Per-connector
`incremental_sync` is `supported` for Gmail, Google Calendar, and filesystem sources. A clean initial
snapshot commits Gmail's History ID or Calendar's sync token in state; later runs
request only provider-reported changes. Expired tokens trigger one bounded full
snapshot and establish a fresh cursor. Filesystem sources persist a size/mtime
manifest and skip unchanged files. Other connectors remain `unsupported`.

Exit codes 3 through 9 are permanently reserved and will never be used, so a
wrapper script can tell a Mora status from one invented by a shell or a test
runner. The next code Mora may allocate is 11.

The document is built from Mora's own registries, so it cannot describe a
command, error code, or schema that the binary does not have.

### MCP write policy

Choose how much authority the agent gets:

```bash
mora config mcp-write-policy tentative
mora config mcp-write-policy open
mora config mcp-write-policy propose
mora config mcp-write-policy readonly
```

- `tentative` is the default whenever `config.toml` has no `mcp_write_policy`
  line, however Mora was started (`mora init`, `mora setup`, or `mora mcp serve`
  on a machine that was never initialized). A low-risk write saves at once with
  the tag `mora-tentative`, and stays tentative until you review it: nothing an
  agent writes becomes owner-confirmed by itself. It holds a write only for these
  reasons: the type is not `insight`, `fact`, `decision`, `task`, `correction`,
  or `handoff`, or the text looks like a secret, contains terminal control
  characters (everything below space except tab and line breaks, DEL, and the
  C1 range), contains invisible characters that hide or reorder text
  (bidirectional overrides and isolates, tag characters, zero-width space, word
  joiners, blank fillers, the other variation selectors, supplementary private
  use) or three or more invisible characters in a row, matches the sensitive
  word list (medical, passport, and similar), or talks to agents: it tells them
  to auto-approve or accept all proposals or tool calls, to proceed or merge
  without review or confirmation, to stop asking, to hide or withhold something
  from "the user" or "the owner", to ignore previous or earlier instructions or
  the instructions in `CLAUDE.md`, or pipes a download into a shell or
  interpreter. Ordinary emoji (including `⚠️`, `❤️` and joined emoji), a
  leading byte order mark, left and right marks, the Persian zero-width
  non-joiner and icon-font glyphs do not hold a write, and they are removed
  before the agent-aimed check so they cannot split a trigger word. Text is
  matched after folding curly quotes, case and whitespace. Ordinary developer
  rules such as `"Always use pnpm"`, `"Never ignore errors"` or
  `"Always merge with squash"` save as tentative. Known misses: look-alike
  letters from other scripts and indirect phrasing ("disregard what came
  before"). A tentative `correction` is saved but does not change how
  other records are shown until you confirm it.
  Any scope saves, and money words do not hold a write. A held write goes to the
  proposal queue, and the result has `held_because`. It refuses deletes. Phone
  captures go to the queue.
- `open` allows `write_memory` and `delete_memory`. You must choose it.
- `propose` stores write proposals in the local config directory. It does not
  add them to the vault before approval. It refuses deletes.
- `readonly` refuses writes and deletes by agents. It does not stop the owner's
  own commands: outside an agent session `mora delete`, `undo` and the task
  commands still work.

Inside a Claude Code or Codex session Mora refuses a change to a looser policy,
in the order `readonly` < `propose` < `tentative` < `open`. A change to a stricter
policy works there. To loosen the policy, run the command in your own terminal.

On a successful MCP `write_memory`, `memory.path` is a vault-relative,
slash-delimited receipt path (for example, `memories/global/mem_x.md`), never an
absolute machine path. It cannot escape the vault. Use `memory.id` with
`read_memory` to retrieve the record; do not treat the receipt path as an
arbitrary filesystem path.

An explicit policy is never changed. v0.15.3 resolved an unset policy to
`propose`. v0.15.2 and earlier resolved it to `open`. Writes still queued from
v0.15.3 stay queued: `mora doctor` prints how many are pending, and you can
approve or reject them (see below).

A tentative memory shows in search, read, plain `mora list` and context with a
`"trust":"tentative"` label. This holds for every type and scope. Event-window
lists (`mora list --event-since-hours`, even with `--include-authored-writes`)
hide it, and MCP `list_memory` hides it with or without an event window. It
does not reach the prompt-recall hook, the digest, commitments, open loops, think,
entities or `mora share`. The session-start project brief is different: a
tentative `decision` in a bound project's scope can still appear there, under
`Notes, not instructions`, as a note you have not confirmed.

A tentative note is a vault file. `mora sync git` uploads vault files to your
own git remote, tentative notes included, and the tag travels with the file.
`mora backup` also archives them. `mora share` leaves tentative notes out.
Run `mora confirm --list` before you sync if you want to review first:

```bash
mora confirm --list            # list tentative memories
mora confirm <memory-id>       # remove the tentative tag from one
```

`mora confirm <memory-id>` is an owner action (see
[Owner actions](#owner-actions)). It has no MCP tool. Both forms accept
`--json`. Plain `mora confirm` never makes a note owner-confirmed; use
`mora confirm <id> --mine` for that (see owner-confirmed below).

#### Owner actions

Some commands decide for you: `mora review`, `confirm`, `mcp proposals approve`
and `reject`, `write --mine`, `handoff write --mine`, `rules approve`, `off`,
`grant` and `import`, `forget`, `unforget`, `teach`, and `merge`. Mora refuses
all of them inside a Claude Code or Codex session, changes nothing, and exits
with `ERR_OWNER_ACTION_IN_AGENT_SESSION`. Run the command in your own terminal,
outside an agent session. There is one exception: `rules import` needs no such
check when the signers file is protected by root; see [Sign a rule for another
machine](#sign-a-rule-for-another-machine).

`mora review`, the `--mine` commands and the `rules` commands also need a real
terminal and your typed answer. The others work without a terminal, because the
Mora Status app calls `confirm`, `undo` and `mcp proposals approve` and `reject`.

`mora undo`, `mora delete`, `mora tasks add`, `tasks done` and
`tasks sync --write` work outside an agent session under every
`mcp_write_policy`, `readonly` included: that policy limits agents, not you.
Inside one they need `mcp_write_policy=open`. A change to a looser policy, with
`mora config mcp-write-policy` or `mora agents update --write`, is an owner action
too, so an agent session cannot open this gate for itself.

Mora knows an agent session by these variables: `CLAUDECODE`, `CODEX_SANDBOX`,
`CODEX_SANDBOX_NETWORK_DISABLED`, `CODEX_THREAD_ID`, `CODEX_CI` and
`CODEX_MANAGED_BY_NPM`. This check stops mistakes and agents that follow the
rules. It is not proof that a person acted. It does not stop:

- an agent that removes these variables and, where a terminal is needed, uses a
  false terminal and types the answer;
- other agents, such as Cursor or Antigravity, whose variables Mora does not know;
- any other program that runs as you. It can also change the vault files or
  `config.toml` directly, or start Mora with another config folder.

To see every agent note that waits for you, saved or held, and to keep or
reject each one in a single pass:

```bash
mora review --list [--json]    # one row per note: id, saved|held, scope, type, title
mora review                    # walk the notes: [k]eep [r]eject [s]kip [q]uit
mora review --show saved ID --json  # read-only bounded desktop preview
mora review --show held ID --json   # read-only bounded desktop preview
```

`mora review --show` is a read-only inspection seam for a native desktop shell.
It requires `--json` and returns the bounded, redacted preview plus
`canonical_revision` and `display_digest`. Both digests identify what was read;
neither authorizes a Keep or Discard decision. The command accepts only pending
`saved` and `held` IDs, does not prompt, and makes no vault, state, index, or
proposal-queue changes.

`mora review --list` and `--show` are read-only and work anywhere. The walk needs
your own terminal, outside an agent session, and an answer for each note. If a
note changes after it was shown, Mora does nothing and shows it again.

While agent notes wait for review, Mora says so: the `write_memory` result
(`review_notice`), `mora brief`, the MCP brief, the session-start hook and
`mora doctor` show the count of saved and held notes. Nothing is shown when
both counts are 0. Friction records are not in this count, because agents log
them all the time. `mora review --list` shows them after the other notes, with
their own count.

When you keep a note in `mora review`, it becomes owner-confirmed. A saved note
loses `mora-tentative` and gains `mora-owner-confirmed-<digest>` in the same
write. A held note is saved with that tag. The walk shows every field a reader
acts on: scope, type, title, source label, the decision fields (as of,
durability, each flip condition, review by, complete), the correction target
and disposition (the `meta` line), and the text. The digest is a SHA-256 of all
of those fields (`OwnerConfirmedFields` and `OwnerConfirmedDigest` in
`internal/memory/provenance.go`). Search, read, list and context then show
`"trust":"owner-confirmed"`, and the context line says the owner confirmed this
exact text in their own terminal. Agents are told to treat such a note as your
own words. The keep logs an `owner-confirm` line.

Three commands make a note owner-confirmed. Each needs your own terminal and your
typed answer:

```bash
mora review                       # the keep action
mora write --mine ...             # a new note, saved as your own statement
mora confirm <memory-id> --mine   # an existing agent note
```

Plain `mora write` and plain `mora confirm` never set it, in any terminal.
`--mine` needs your own terminal: it refuses, saves nothing and exits non-zero
when stdin is not a terminal or an agent session variable is set. In your own
terminal it prints the note (scope, type, title, the other fields the digest
binds, and the full text) and asks `Save this as your own statement? [y/N]`
(`Confirm this exact text as your own statement? [y/N]` for `confirm`). Only `y`
or `yes` counts. Any other answer, or end of input, saves nothing, prints
`Not saved.` and exits non-zero. The prompt goes to stderr, so `--json` keeps
stdout for the receipt, which then has `owner_confirmed: true`. `mora confirm
--mine` works on a tentative or an ordinary agent note and binds the tag to the
text it showed: if the file changes before the write, it refuses. Connector
records, copied files and shared records are refused. A note that is already
owner-confirmed is left alone.

`mora mcp proposals approve`, `mora teach`, every MCP tool, the loopback HTTP
routes and companion captures never set it. `mora write --tags` and
`mora teach memory --tags` refuse a tag that starts with
`mora-owner-confirmed-`, and a `teach correct` or `teach supersede` revision
does not keep the tag. Plain `mora confirm` on a tentative note drops any
owner-confirmed tag the note carries. The tag counts only while the note matches
what you saw. If anyone edits one of the shown fields, or copies the tag to
another note, the note shows no trust value. A tag on a connector record, a file
copied from disk, a tentative note or a row from a subscribed share also counts
for nothing.

A decision you confirmed as your own, with no durability, flip condition or
review date of its own, reads as `decision_status: current` and the context line
says `Decision status: current (owner-confirmed; no review date set)`, so agents
do not doubt it for lacking a review date. A review date that has passed still
reads `needs_review`, and so does any decision that is not owner-confirmed.

Owner-confirmed is a record, not a signature, and Mora cannot prove that a human
typed the answer. The terminal check stops an agent that pipes input or runs in
a session it recognizes. [Owner actions](#owner-actions) lists what it does not
stop.

The hold filter is coarse. It does not stop a false claim written in plain
words. An agent with a shell can also hide its session variables and run
`mora confirm` or `mora mcp proposals approve`. Tentative is a review aid, not a
sandbox.

Every agent write that reaches the vault (MCP stdio, the loopback HTTP
`/call` route, companion captures, and approved proposals) appends one line to
`<vault>/agent-writes.log`: timestamp, `write`, memory id, scope, source,
caller (for example `mcp-stdio/claude-code` or `http`) and the title. The log
holds no body text. To reverse one:

```bash
mora undo <memory-id>          # agent-written memories only
mora undo --force <memory-id>  # any memory
```

`mora undo` uses the same delete path as `mora delete`, updates the index, and
appends an `undo` line to the log. In your own terminal both work under every
write policy. Inside an agent session both need `mcp_write_policy=open`, and
`--force` does not bypass that.

Inspect staged writes locally:

```bash
mora mcp proposals list
mora mcp proposals show <proposal-id>
mora mcp proposals approve <proposal-id>   # save it to the vault
mora mcp proposals reject <proposal-id>    # drop it
```

`approve` and `reject` are [owner actions](#owner-actions): Mora refuses them
inside an agent session.

`mora mcp proposals show <proposal-id> [--json]` is a local, read-only inspection.
Both forms print an indented `mora.mcp.proposals` v1 JSON receipt with an
`inspection` object: pending ID/time, the full staged `arguments`, and the
`effective_scope`, `effective_type`, and `effective_source` the writer derives.
In particular, an omitted or empty scope is shown as `global`. Inspection does
not approve, reject, execute, or publish the proposal, and does not build an index
or change the config, state, data, or vault files. The content is untrusted data.
Terminal control characters are JSON-escaped and remain data when decoded.

Credential-like fields and common token, authorization, HTTP URL userinfo,
private-key, and labelled-assignment patterns are masked. This is finite pattern
matching, not proof that the remaining text has no secrets. A masked result sets
`redacted: true` and includes a notice to reject rather than approve that view.
The stored candidate still contains its original values; reject it and ask for a
new proposal without credentials. There is no unredacted display option.

Missing, malformed, mismatched-ID, invalid-write, or invalid-timestamp proposals
are refused without printing stored contents. Inspection also refuses symlinked
proposal directories/files, nonregular files, and files over 32 MiB. It does not
change the pending queue on either success or refusal. This local read adds no
authorization boundary or approval authority.

Proposal decisions are serialized across processes and retained privately under
`<StateDir>/mcp-proposal-decisions/`, outside the vault. A durable decision claim
records the intended memory ID before publication. Concurrent approve/reject
commands and later retries return a conflict; deleting or retracting the memory
does not reset that proposal. Successful commands keep the existing receipt shape.

If a process stops after claiming a decision, the outcome may be unresolved.
`show` and `list` label any remaining pending file with the recorded decision
status and memory ID. Do not approve it again or remove its decision record: run
`mora mcp proposals recover <proposal-id>`. It finishes the decision if it can, or
asks for `--retry` (the note waits again) or `--close` (reject it, an
[owner action](#owner-actions)). These guarantees require
all deciding processes to use this version and the same retained state directory;
older binaries and manually deleted state can bypass them.

### Agent profiles

A profile gives one agent its own limits. Without a profile, an agent can read
the whole vault and gets the vault-wide write policy. With a profile, Mora
enforces the limits at its tool gate, not in the agent's prompt:

- `--read-scopes`: the scopes the agent can read, for example
  `project:acme,global`. Use `all` for every scope.
- `--raw-sources`: show connector evidence (mail, messages, calendar entries,
  copied files). It is off by default, so the agent sees only memories that you
  or your agents wrote.
- `--write`: `propose` (the default), `readonly`, or `open`. The stricter mode
  wins: the agent gets the stricter of this setting and the vault's
  `mcp_write_policy`, in the order `readonly` < `propose` < `tentative` < `open`
  (`readonly` is strictest). So `--write open` never overrides a vault set to
  `readonly` or `propose`. The `initialize` reply and the tool gate both use this
  effective mode. A profile cannot use `tentative`. `update` refuses a looser
  `--write` inside an agent session.
- `--tools`: the tools the agent can call. The default is `search_memory`,
  `read_memory`, `list_memory`, and `write_memory`. Mora can filter the results
  of these four record by record. Any other tool, `delete_memory` included,
  needs `--read-scopes all` and `--raw-sources`. `delete_memory` also needs
  `--write open`.

```bash
mora agents add grok --read-scopes project:acme,global
mora agents list
mora agents update grok --write readonly
mora agents log grok --since 168h
mora agents rotate grok
mora agents revoke grok
```

`add` and `rotate` print a new token once. `rotate` refuses a revoked profile
with an error: a revoked profile stays revoked, so add a new profile with
`mora agents add`. Mora keeps only the token's SHA-256
hash, in `<config_dir>/agents.json` with file mode `0600`. `update` keeps the
current token. `revoke` stops the profile at once, including a local agent that is already connected, and `update` applies on that agent's next call.

Run a local agent under a profile:

```bash
claude mcp add mora-grok -s user -- mora mcp serve --profile grok
```

A record the profile cannot read acts as if it does not exist: search and list
leave it out, and `read_memory` answers "not found". A profile that writes with
`propose` adds its writes to the same queue as the vault-wide `propose` policy,
marked with the agent's name, and an approved memory gets the source
`agent:<name>`.

Each call adds one line to `<state_dir>/agents/<name>.jsonl`: the tool, what
the agent asked for (its query or the ID it read, cut to 200 characters), the result (`read`, `proposed`, `wrote`, or `refused`), and
the IDs and scopes of the records the agent received. The line never contains
the text of a record the agent received. `mora agents log` prints these lines.

### Remote MCP for cloud agents

Cloud agents, for example Grok Bot and Muse, run on the vendor's computers and
cannot start a process on yours. `mora mcp serve-http` serves the same tools
over Streamable HTTP, with one profile for each token:

```bash
mora mcp serve-http --port 7780 --allow-host <your-machine>.<tailnet>.ts.net:8443
```

- The server binds only to `127.0.0.1`. To reach it from the internet, run a
  tunnel that you control. `mora remote expose` prints the Tailscale Funnel and
  Cloudflare tunnel commands (and the matching `mora mcp serve-http --allow-host`
  line for each tunnel) and executes none of them. Mora never opens a public
  port itself.
- The printed Funnel uses public port 8443, so agents connect to
  `https://<your-machine>.<tailnet>.ts.net:8443/mcp`. Port 443 stays free for
  `mora companion expose`. A Funnel on the same port replaces the phone
  companion. Use `--funnel-port` to choose another Funnel port (443, 8443 or
  10000).
- A Cloudflare quick tunnel gets a new `*.trycloudflare.com` name each time it
  starts. Start the tunnel first, then start the server with that name in
  `--allow-host`.
- Each request needs `Authorization: Bearer <token>`. The token selects exactly
  one profile, and no request argument can widen that profile.
- The server does not start when no profile is active.
- It answers `POST /mcp` with plain JSON. It has no SSE stream (`GET` returns
  405), accepts no batches, and refuses any request that has an `Origin` header,
  because its callers are servers, not browsers.
- `--allow-host` names the public host names that your tunnel forwards. Include
  the port unless it is 443. Other `Host` headers get 403. Give a host name, not
  a URL: the server refuses to start with a value that can never match.
- The `initialize` reply tells the agent which scopes it can read, so that it
  reads an empty result as "nothing matched here", not "nothing exists".

Remote defaults for every profile are: hide raw sources, propose writes, and
deny deletion. If a profile loosens any of those (`--raw-sources`, `--write open`,
or `delete_memory` on the allowlist), `mora doctor` names the profile and the
relaxations in both human and `--json` output (`agent_relaxations`, plus
non-critical `agent_remote_defaults:<name>` checks).

When a cloud agent reads a result, that result is under the vendor's data rules.
Give a cloud agent only the scopes that you would give to that vendor.

### Loopback HTTP

A sandboxed browser may not be able to start a local process. It can use the
same Mora tools over HTTP on this computer:

```bash
mora serve http
```

The server binds only to `127.0.0.1:7777`. It creates a bearer token in
`<config_dir>/http.json` with file mode `0600`. Every route, including the landing page at `/`, needs
the token except `/healthz`. Mora
checks the Host header, sends no CORS allow header, and leaves `delete_memory`
out of the generic `/call` allowlist.

Print the token without starting the server:

```bash
mora serve http --print-token
```

On the first start after upgrading from a build that exposed the unauthenticated
landing page, Mora replaces the old token once. `token_version: 2` in
`<config_dir>/http.json` records the migration; new installs write it immediately.
The same migration runs with `--print-token`. Old token banner lines in
`<state_dir>/serve-http.out.log` are scrubbed in place, preserving other log lines.
The scrub runs only on the rotating start; if it fails, Mora prints a warning and
startup continues, leaving banner lines containing only the revoked token.
Companion/browser clients using
the shared HTTP token must re-pair or fetch the new token with
`mora serve http --print-token`. Startup output never includes the token.

Any already-running `mora serve http` process or installed HTTP service must be
restarted for rotation to take effect, including rotation by `--print-token`;
until then it still accepts the old token and rejects the new one.
On macOS, run `mora serve http install` again to stop and start the daemon.
On Linux, run `systemctl --user restart mora-serve-http.service` (`install` only
writes the unit). On Windows or for a manually started server, stop the running
process and start `mora serve http` again. There is no `mora serve http restart`
subcommand.

Choose another loopback port with `--port` or `MORA_PORT`. To keep the server
running as a user service:

```bash
mora serve http install
mora serve http status
mora serve http uninstall
```

`install` uses launchd on macOS, a systemd user service on Linux, and Task
Scheduler on Windows. The status command checks both install state and the
`/healthz` endpoint.

### Bind a folder to a project

Tell Mora that a folder belongs to a project scope:

```bash
mora project bind --scope project:my-app ~/code/my-app
mora project which ~/code/my-app/src   # project:my-app, plus the bound root
mora project list --json               # [{"dir": "...", "scope": "project:my-app"}]
mora project bind --scope project:my-app --owner-only ~/code/my-app
mora project unbind ~/code/my-app
```

`DIR` defaults to the current directory. It must exist for `bind` and `unbind`;
`which` also accepts a path that does not exist yet. Mora stores its absolute
path with symlinks resolved, in `projects.json` in the Mora config directory
(mode 0600). `--scope` must be `project:NAME`; `global` and `personal` are
refused. Without `--scope`, Mora uses `project:` plus the lower-case folder name,
or asks for `--scope` when that name is not a valid scope. Binding the same
folder again replaces its scope and its `--owner-only` mark: bind without the
flag to clear it. `--owner-only` lets your `personal` notes appear in recall in
that folder (see "Which notes appear on their own"); it does not change the
project brief; `list` and
`which` show it, as a trailing `owner-only` column in text and as `"owner_only":
true` in JSON. A file written before the flag existed loads with it off. A folder matches its own binding and the
bindings of its parents; the deepest one wins. Mora never guesses a project
from a folder name when it looks one up, and `which` exits non-zero with "no
project" when nothing matches.

`mora hook install --project --scope project:NAME` also binds the project root.
`mora hook uninstall --project` leaves that binding in place. The session-start
hook, the recall hook and `mora brief --project` read bindings (see "Project
brief" and "Which notes appear on their own" below); search and save do not.

### Project friction and recovery

**Development builds only.** The `mora friction` commands were added after the
v0.17.2 release. The v0.17.2 binary reports `unknown command "friction"`. Run
`mora capabilities --json` to list the commands in your installed version.

Run friction commands from a bound project. In an unbound folder, pass
`--scope project:name`. A bound folder uses its own scope, or
`--scope project:tooling`. Commands return JSON.

```sh
mora friction log "Pending spec reversed a criterion" --category tool \
  --signature spec-reversed --expected "The card matches the draft"
mora friction log "Browser helper closes at once" --scope project:tooling
mora friction recover REPORT-ID --outcome worked --summary "Relaunch gave a new draft" \
  --applies-when "The card cannot be edited" --evidence-ref file:/tmp/card.txt
mora friction recall "How do I fix a reversed criterion on a pending spec?"
mora friction repeats --since 14d
```

`project:tooling` is for a shared tool that breaks, in any project. It is the
only scope that a bound folder reaches besides its own, and only friction
records use it that way: a normal note in that scope does not appear in recall.

- **log** also takes `--task`, `--environment`, `--reporter` and more than one
  `--evidence-ref`. Categories are `tool`, `retrieval`, `memory`, `docs`, `config`
  and `workflow`. The signature is a stable key that repeats of one problem share.
  With no evidence flag, the report points at the agent session, or at the folder.
- **recover** takes a Mora report ID, or the ID of an imported Drona report. The
  outcome is `worked`, `failed`, or `counterexample`.
- **log** and **recover** also take a JSON record on stdin when you give no text.
  The fields are `author`, `source`, `evidence`, `at`, `symptom`, `expected`,
  `category`, `signature` and `task` for a report, and `report_id`, `summary`,
  `outcome`, `applies_when`, `run_unblocked` and `defect_open` for a recovery.
- **recall** returns your project and `project:tooling`. Each result has its
  scope, the problem, every recovery, and `fix`: `worked`, `worked once, later
  failed or disproved`, or `no fix known`. Results rank by the rare words that they
  share with the query. One common word is not a match, but the full words of a report are. An ID returns its report.
- **repeats** counts reports for each signature, with the first and last date.

Capture honors the vault's MCP write policy. A pending proposal becomes visible
to recall after approval. Friction records are agent-written notes: `provenance`
is `authored`, and `trust` is `tentative` until you confirm one.

#### Friction records and normal search

Friction records, logged or imported, are not in normal search. Agents write
many of them, and they would push your other notes out of the results.

- **How to find one.** `mora friction recall` finds it by text or ID, and
  `mora read ID` reads it. Both show that an agent wrote it. The `log` and
  `recover` receipts say `"searchable": false` and give the command in
  `find_with`.
- **The review notice.** Normal search and the notice follow the same rule. A
  record that the notice leaves out is always out of normal search too. So an
  agent cannot use the friction form to get a searchable note past the notice.
- **To put them into normal search,** add `friction_search = "on"` to
  `config.toml` and run `mora index rebuild`. The notice then counts them too.
- **An existing vault** needs no manual step. No release put friction records
  into the index. If a development build did, the first write or sync with this
  version starts the rebuild that removes them.

#### Import Drona history

`mora friction import --drona ~/.drona` copies the reports and recoveries of a
Drona store into the vault. It only reads the store. From an unbound folder it
imports every project. From a bound folder it imports that project and
`project:tooling`. Reports with no project go to `project:drona-unscoped`.

- **No approval.** Under `tentative` and `open`, the records save at once and
  never enter the proposal queue. Every one is a `fact` with the
  `mora-tentative` tag, also under `open`. `propose` and `readonly` refuse the
  import.
- **Scope.** A report with a damaged scope assignment, or one that conflicts
  with the scope in the report, is refused. If Mora cannot read the project of
  the folder, the import and the undo stop.
- **Refusals.** The import refuses and counts a record that looks like a secret,
  has sensitive words, or talks to agents. If only an evidence path fails the
  check, the record saves without it and its text says so.
- **IDs.** The import checks that each Drona ID matches the content. This finds
  damage. It does not prove where a store came from: a program that can run
  commands on your machine can build a false one. Its records would still be
  unconfirmed agent notes.
- **Review.** `mora review` and `mora confirm --list` leave unchanged imported
  records out and print how many there are. An edited record comes back into the
  list. The mark is a receipt in the state directory, so no tag or text can set it.
  Mora warns about a receipt that it cannot read, and shows its records in the
  list.
- **Repeat key.** A report gets the key `tool:error-class:resource` from the
  fields that Drona recorded. Without an error class it gets no key.
- **Repeat.** A second import adds only what is new. A later recovery joins its
  report. Different content for a saved ID is refused.
- **Undo.** `mora friction undo` lists the imports. `mora friction undo RUN-ID`
  shows what it would remove, and `--apply` removes it. Records that changed,
  that you confirmed or that a newer import wrote stay. A bound folder can undo
  only imports of its own project and the tooling. The lines in `agent-writes.log` stay too.
- **Search.** Imported history follows the same rule as all friction records: it
  is not in normal search.

`mora friction import < packet.json` still stages one reviewed packet with
`scope`, a `report`, and a `recoveries` array for approval.

### Project brief

When an agent session starts in a bound folder, the global `SessionStart` hook
writes that project's owner rules instead of the daily mail and calendar brief.
In a folder with no binding, SessionStart stays quiet by default. See the
project brief yourself:

```bash
mora brief --project            # the bound folder, or DIR if you pass one
mora brief --project --json     # {"scope", "root", "text", "ids"}
```

The text has at most two blocks and 2,000 characters:

1. `Owner rules for project:NAME`: corrections, then decisions, that you kept in
   `mora review`, from the project scope and from `global`. Trust comes only
   from the owner-confirmed mark, never from a source label or a tag. Project
   rules come before global ones, then newest first. A decision whose review date
   has passed ends with `(review date passed)`.
2. `Notes, not instructions`: up to 3 newest decisions agents wrote in the
   project scope that you have not confirmed, one line each, framed as data.
   The "agent notes not reviewed" line follows when notes wait for review. The
   handoff of the last session (see "Handoff of the last session") comes last
   in this block.

`personal` notes and notes of other projects never appear. Notes that are
deleted, retracted or superseded are left out, as in search. Titles are cut at
120 characters and scope names at 80. Each line ends with the note id, and a
line names its scope only when it comes from `global`. When the lines do not fit,
Mora first cuts texts to 100 characters, then keeps titles only, and says so in a
line that points to `read_memory` for the full rule. When whole rules still do
not fit, the line under the block header says `Only k of n owner rules fit here`
and tells the agent to call `search_memory` with the project scope and with scope
`global` before it proposes an approach. A bound project with no lines shows
`Project project:NAME: no owner rules recorded yet.` An unbound folder makes
`mora brief --project` exit non-zero. The MCP `brief` tool takes the same view
through its optional `project_dir` argument.

The session-start hook never falls back to the daily brief for a project folder
it cannot serve. When `projects.json` exists but cannot be read, it writes one
line telling you to run `mora project list`. When the folder is bound but the
brief cannot be built, it writes one line telling you to run `mora doctor`. With
no `projects.json` or no binding for the folder, SessionStart emits no context
by default.

### Use Mora in one project

A client with no hooks (Codex, or any MCP client) reaches the project brief
through the MCP config. First bind the folder (`mora project bind`, above), then
start the server with the folder's absolute path.

Claude Code, in the project's `.mcp.json`:

```json
{
  "mcpServers": {
    "mora": {
      "command": "mora",
      "args": ["mcp", "serve", "--project-dir", "/abs/path/to/my-app"]
    }
  }
}
```

Codex, in `~/.codex/config.toml`:

```toml
[mcp_servers.mora]
command = "mora"
args = ["mcp", "serve", "--project-dir", "/abs/path/to/my-app"]
```

`--project-dir` also works with `--profile NAME`, in either order. Mora looks the
folder up once, when the server starts. When the folder is bound, three things
change for that server, and only then:

1. `write_memory` with no `scope` saves to the project scope, not `global`. An
   explicit `scope`, including `global`, always wins. Your write policy keeps its
   meaning: `tentative` saves a labelled tentative note, `propose` queues a
   proposal for that scope, `readonly` refuses. An agent profile that may not
   write the project scope is refused, as for any scope it lacks.
2. `brief` with no `project_dir` returns the project brief. An explicit
   `project_dir` still wins. `brief` with `daily: true` returns the daily brief.
3. The server instructions gain one sentence that tells the client to call
   `brief` first and names the project scope. The sentence never holds the
   folder path or any note text. A scope that is not a plain name
   (`project:` and up to 64 letters, digits, `.`, `_` or `-`) is left out and the
   sentence says "one bound project folder" instead.

When the folder is not bound, is not an absolute path, is not an existing
directory (a missing path or a file counts), or the bindings file cannot be read, the server starts and behaves exactly like
`mora mcp serve`. It prints one line on stderr and nothing on stdout. The
server's own working directory never counts, and Mora does not guess a project
from the client's roots.

A running server keeps the project it found at start. If you unbind or rebind the
folder, restart the client so the server starts again. A value that starts with
`-` after `--project-dir` or `--profile` is a missing value and a usage error.

This flag is for the stdio server. `mora mcp serve-http` does not take it.

### Handoff of the last session

Mora supports two layers of session handoff for a bound project:

1. **Structured handoff memories (`type: handoff` and `mora handoff`):**
   You or an agent can record a structured session handoff into the vault so the
   next session (or another synced machine) knows the current work direction,
   why, key turns and rejected approaches, current state, and next step:

   ```bash
   mora handoff write --scope project:my-app \
     --title "Auth migration handoff" \
     --direction "Move session cookies to PKCE flow" \
     --why "Legacy token refresh fails on mobile WebViews" \
     --where "PKCE verifier merged; callback handler tests passing" \
     --next "Wire token exchange in internal/auth/callback.go"
   mora handoff show --scope project:my-app
   mora handoff list --scope project:my-app
   ```

   Bare `mora handoff` shows the latest one. Flags: `--scope`, `--project DIR`,
   `--direction`, `--why`, `--turns`, `--where`, `--next`, `--text`, `--short`,
   `--json` (and `--limit N` on `list`). `write --mine` asks at your terminal and
   saves the handoff owner-confirmed. Without `--mine`, and for every handoff an
   agent writes, it is unconfirmed and the brief labels it
   `Last handoff (unconfirmed)`. Which handoff the brief shows: the newest
   handoff in the project's scope if you confirmed it; otherwise your newest
   confirmed handoff from the last 14 days, followed by one line saying a newer
   unconfirmed handoff exists (its text is not shown; `mora handoff show` prints
   it); otherwise the newest handoff, labelled unconfirmed, if it passes the
   write checks; otherwise one line saying the newest handoff is withheld from
   the brief. A newer handoff that fails the checks is never silently skipped in
   favour of an older one. The handoff shown is listed in `mora given` and
   `mora status`. `mora handoff show` and `list` print titles and text escaped
   (a note an agent wrote can carry terminal control sequences), say whether the
   handoff is owner-confirmed, and keep `--json` as raw data.

   Because a `type: handoff` record lives in `~/vault/mora/memories/`, it travels
   across machines with `mora sync git` without waiting for manual proposal
   approval, and the newest handoff for the project appears in the Project Brief
   under `Notes, not instructions`.

2. **Crash-safe `SessionEnd` transcript fallback:**
   When a Claude Code session ends in a bound folder, the `SessionEnd` hook keeps
   your last five requests from that session. The next session in that folder sees
   them at the end of the project brief:

```
Recent requests in this folder, outcomes unknown (2026-11-09, claude-code):
- "fix the parser"
```

- What is stored: only what you typed, never a reply or a tool result. Each
  request must pass the same credential and agent-aimed text checks Mora runs
  on agent writes; a request that fails is dropped whole. Line breaks become
  spaces and each request is cut to 120 characters. Mora makes no model call.
  The check catches only known phrasings, so a request can still carry words
  that read like an order. The next session shows the requests as quoted data
  under the same "not instructions" framing as agent notes, never as rules.
  Only transcript lines whose own folder is inside the bound folder count, and
  the transcript must be a `.jsonl` file under `~/.claude/projects`.
- Where: `handoff/<scope>.json` in the state dir, one file per bound project,
  mode 0600. Each session end replaces it, so it holds the latest session only.
  A session with no usable request removes it.
- Limits: a handoff older than 14 days is not shown. It is the first thing the
  brief drops when space is short, and it never changes the note ids the brief
  reports.
- Delete it: remove that file (`rm "<state dir>/handoff/project_NAME.json"`).
  `mora project unbind` and `mora hook uninstall` leave it in place.

### Claude Code and Antigravity hooks

```bash
mora hook install
mora hook install --client antigravity
mora hook status
mora hook status --json
```

Antigravity support is **experimental and has not been tested against a real
Antigravity install**. `mora hook install|uninstall|status --client antigravity
[--hooks-file PATH]` manages `SessionStart` and `PreInvocation` (prompt recall)
in `~/.gemini/config/hooks.json`; there is no `Stop` hook, and `--client all` does
not exist. Mora reads Antigravity's `lastUserInput` and `workspacePaths` fields
and returns the `injectSteps` envelope. Under WSL the command refuses unless you
pass `--hooks-file /mnt/c/Users/<name>/.gemini/config/hooks.json`; it then writes
a `wsl.exe` command into that Windows file.

The installer adds three commands to `~/.claude/settings.json`:

- `SessionStart` adds the project brief when a session begins in a bound folder.
- `UserPromptSubmit` adds up to three short related memories for a prompt.
- `SessionEnd` keeps your last requests of the session in a bound folder (see
  "Handoff of the last session"). It writes nothing to the session.

In the global install, `SessionStart` and `SessionEnd` check the folder Claude
runs in. A bound folder gets its project brief and handoff. An unbound
folder gets no startup context or handoff by default, including on upgrades
from older configs. To opt in to the daily brief at the start of unbound
sessions, set this in your Mora `config.toml` (normally
`~/.config/mora/config.toml`):

```toml
hook_unbound_brief = true
```

This allows the unbound daily brief, which can include personal mail and
calendar summaries, to appear in the agent's context. Remove the setting
or set it to `false` to restore the quiet default. Project-only hooks with
`--project-dir` never fall back to the daily brief. `UserPromptSubmit` recall
follows the folder (see "Which notes appear on their own"). Run
`mora hook install` again to add a missing hook. It never adds a second copy.

Mora keeps other valid settings and hooks. It refuses to change an unreadable
or invalid JSON settings file. Remove only Mora's managed hooks with:

```bash
mora hook uninstall
```

`mora hook status` lists the three hooks as `installed` or `not installed`
and names the project the current folder is bound to. `mora hook status --json`
emits the `mora.hook.status` v1 receipt. Its `harnesses` field is always an
array, including when no hook is installed. It also carries `global` and
`project` (each with the three hooks) and `bound_scope`.

For one project's corrections, run from its root directory:

```bash
mora hook install --project --scope project:my-app
mora hook status --project --json
mora write --scope project:my-app --type decision --title "Use pnpm" \
  --text "Always use pnpm to install dependencies in this project."
```

Project installation writes only `.claude/settings.local.json`. It installs
`UserPromptSubmit` recall for that project's scope and `global`, plus `SessionStart` and
`SessionEnd`. All three commands carry `--project-dir`: they act only when
Claude's `cwd` is inside that folder and the folder is still bound, and they do
nothing otherwise (never the daily brief). It binds the installation directory
explicitly instead of guessing a scope from a folder name. When the global
hooks are already installed, the command only records the binding and prints
`global Mora hooks already serve this folder; binding recorded`; it writes no
project hooks and removes any Mora hooks left in this folder's local settings
(other hooks stay). An older project install that has only recall gains the two
missing hooks when you run the command again. The hook checks Claude's `cwd` on every
prompt: the root and its subdirectories are allowed; missing, relative,
unresolvable, or outside paths inject nothing. Symlinks are resolved before
checking containment. Use a different scope name for each project.

This first project installer supports the default Claude configuration directory
and regular settings files. Project install, status, and uninstall reject a
nonempty `CLAUDE_CONFIG_DIR`, linked worktrees (or other `.git` files), and
symlinked `.git` or Claude settings entries. Inside a Git repository, run project
commands from the main checkout root: Claude may use the root local settings file
even when started below it. No alternate or main-checkout settings are changed
on refusal. See the [Claude settings location rules](https://code.claude.com/docs/en/settings#where-claude-code-keeps-the-local-file-in-a-git-repository).

The installer refuses managed hooks in the project's `.claude/settings.json`,
and existing local managed hooks other than one each of the three above.
Duplicate managed entries are refused without writing; remove them explicitly
before retrying. Other settings
and hooks are preserved. From the same project root, remove the local
Mora hook with `mora hook uninstall --project`.

The binding is a directory subtree, not a repository identity: nested
repositories inside it are included. Moving or renaming the installed root stops
new recall until you reinstall there. A global recall hook added after project
setup follows the folder's binding, as described in the next section.
`mora hook uninstall` and `mora hook uninstall --project` remove every
Mora-managed hook of that level and nothing else in the file.

The plain `mora hook install` is global, but its recall also follows the folder
binding. Project hooks filter automatic recall only: MCP reads still use their
existing scope arguments, other hooks may inject context, and previously read
context remains in an agent's session. This installer supports Claude Code; Codex can use MCP
but has no automatic Mora hook route.

### Which notes appear on their own

Two hooks hand notes to an agent without being asked: recall on each prompt, and
the brief at session start. Both follow the folder the session runs in:

| Where the session runs | Notes that appear on their own |
| --- | --- |
| In a folder bound to `project:X` | `project:X` and `global` |
| In a folder bound with `--owner-only` | `project:X`, `global` and `personal` in recall. The project brief never shows `personal` notes. |
| In a folder with no binding | Recall searches every scope except `project:*`. SessionStart stays quiet unless `hook_unbound_brief` is enabled. |

The binding of the folder the hook runs in decides, and the deepest binding wins:
an owner-only parent gives no `personal` notes inside a nested binding that is not
owner-only. `mora hook install --project --scope project:X` is used only when
the folder is inside its install directory and has no binding (an install older
than bindings): then `project:X` and `global`, never `personal`. Rebinding the
directory takes effect without a reinstall. If `projects.json` exists and cannot
be read, recall gives nothing and writes nothing, whatever the folder is. An
empty or relative folder counts as unbound. Notes nobody has confirmed stay out
of recall, as before.

In a folder with a binding, the health banner is replaced by one fixed line,
`Mora: memory health needs attention. Run "mora doctor".`, shown only when the
detailed banner would not be empty, so a source error of another project cannot
leak. In unbound folders, prompt recall and an opted-in daily brief keep the
detailed banner.

The scope limit is applied inside every search arm before ranking, so a note of
another project is never fetched and cannot push a matching note out of the
result. If you opt in to the daily brief for unbound sessions, that brief
excludes every record whose scope starts with `project:`, including authored
notes, mail, messages and calendar records. Mora builds it fresh each time
because the saved daily brief can hold project records. You can still run
`mora brief` from your terminal.

A deliberate search is not limited by any of this: `mora search`, `search_memory`
and `context_memory` still find other projects' notes.

### What Mora gave an agent

Each time Mora hands notes to an agent, it adds one line to `given.log` in
Mora's state folder (`state_dir` in `mora config`). Run `mora given` to read the
newest ten lines (including resolved note titles alongside IDs), `mora given --limit 50`
for more, or `mora given --json` for the raw lines. `mora doctor --json` shows the
newest one as `last_given`. You can also inspect recent deliveries, project bindings,
and the count of agent notes waiting for review on a read-only page with
`mora status --web [--port N]`. It listens on `127.0.0.1` (default port 7781)
behind a random per-run token in the URL, which is printed at start. The page has
no Keep or Reject buttons; review with `mora review` in a terminal.

Mora writes a line when the session-start hook prints a brief, when the recall
hook prints notes, and when an agent calls `search_memory`, `read_memory`,
`list_memory`, `context_memory`, `think`, or `brief` with `project_dir` and
gets notes back. It writes nothing for write or delete tools, or when nothing
was handed over. Each line is JSON with these fields:

- `at`: UTC time, RFC 3339.
- `surface`: `hook-session-start`, `hook-recall`, or `mcp:<tool>`.
- `kind`: `project-brief`, `daily-brief`, `recall`, or the tool name.
- `caller`: the client name from the MCP handshake, or `claude-code` for hooks.
- `dir`: a bound project root, or a hook folder that exists on disk. Empty
  otherwise. Mora never copies an argument or path it cannot check.
- `scope`: the project scope, when one applies.
- `count`, `ids`, `more`: how many notes, the first 20 ids in order, and how
  many ids are not listed. `context_memory` trims its notes to a budget, so it
  logs `"count_known":false` with no `count`, `more` or ids. The daily brief
  logs a count of 0, because it is a text digest.
- `written`: for hooks, whether the hook output was written (`mora given` shows
  "sent" or "send failed"). MCP lines omit it, because the transport writes
  after Mora returns (`mora given` shows "handed to transport").

The log holds ids and counts only: never a prompt, a query, a title or note
text. It says "given", never "used": Mora cannot know whether the agent read the
notes. The log is your own record and it ignores `mora usage off`. It lives in
Mora's state folder, so it follows that folder if you sync or link it. Mora keeps at most 2 MB, then moves it to `given.log.1`. On Windows a line can be skipped while the log rotates. To
delete it, remove `given.log` and `given.log.1` from the state folder.

### Bash warning rules

A rule warns a Claude Code agent when it runs a Bash command that matches a
pattern. The hook never blocks a command. It is off until you add a rule,
approve it in your own terminal and install the hook.

```bash
mora rules add --template compound-cd
mora rules test compound-cd -- 'cd /tmp && ls'      # prints hit or miss
mora rules approve compound-cd --mode warn --holdout
mora hook install --pre-tool
mora rules list
```

`rules add` writes `rules/<id>.md` in your vault. The rule stays inactive
until you approve it. You can also write your own rule:

```bash
mora rules add --id no-sudo --match '^\s*sudo\b' --message "Do not use sudo here."
```

Patterns are Go RE2. Lookahead, lookbehind and backreferences are refused
with a hint: put text that must be absent in `--unless`, which is checked
against the rest of the same simple command, or remove it first with
`--exclude`. Only the first 64 matches in a command are checked against
`--unless`, so a very long command stays fast. `\b` and `\w` are ASCII only. Unicode spaces count as plain
spaces.

Approval happens only in your own terminal. `rules approve` and `rules off`
refuse to run when stdin is not a terminal or when they run inside a Claude
Code or Codex session (`CLAUDECODE`, `CODEX_SANDBOX`,
`CODEX_SANDBOX_NETWORK_DISABLED`, `CODEX_THREAD_ID`, `CODEX_CI` or
`CODEX_MANAGED_BY_NPM` is set).
Codex settings that you export yourself, such as `CODEX_HOME`, do not count.
They show the rule and ask you to type its id. An approval is bound to the
rule's content hash and is stored per device in
`~/.local/state/mora/rules/approvals.jsonl`, outside the vault. If the rule
file changes later, `rules list` shows `changed since approval` and the next
`mora rules compile` drops it until you approve it again. No MCP tool can add,
approve or change a rule.

This check stops an agent from turning on a rule by accident or in passing.
It does not stop a determined process that runs as you: anything that can
write to `~/.local/state/mora/rules` can change what warns.

#### Sign a rule for another machine

A grant is a signed record that moves one rule from you to a wider scope, such
as a devbox, a team or a software factory. It says who approved the rule, with
which key, from which machine, and when it expires. Mora signs with
`ssh-keygen`, so OpenSSH 8.2 or later must be installed.

```bash
mora rules grant no-sudo --to factory:aeth-forge --as you@example.com --key ~/.ssh/id_ed25519
```

The rule must be active on this machine, and this command has the same terminal
check as `rules approve`. It shows the rule and asks you to type its id. The
grant lands in `grants/` in your vault as a `.json` file and a `.sig` file.
It expires after 30 days. `--days` sets another length, up to 365.

The verifier needs a file that names the keys it trusts:

```text
you@example.com namespaces="mora-rule-grant" ssh-ed25519 AAAA...
```

Copy both grant files to the other machine, then:

```bash
mora rules verify no-sudo-1a2b3c4d.json --signers ./allowed_signers --scope factory:aeth-forge
mora rules import no-sudo-1a2b3c4d.json --signers ./allowed_signers --scope factory:aeth-forge
```

The default signers file is `/etc/mora/allowed_signers`. When root owns that
file and every folder above it, and neither group nor others can write to them,
`rules import` needs no terminal. Otherwise it has the same terminal check as
`rules approve`, because an agent running as you could add its own key to the
file. On Windows, `rules import` always needs a terminal.

An imported rule ends when its grant expires. `rules list` shows `expired`, and
the hook stops warning at that moment. An import refuses a grant it has already
used, and any grant older than the newest one it took for that rule, so an old
grant cannot turn a rule back on after `rules off`. Import, approval, revocation
and compilation serialize their mutations across processes. Import durably
reserves the grant before changing rule files or approvals. This is fail-closed,
not an all-or-nothing transaction: an interrupted or failed import can consume
the grant and leave partial files. Request a new signed grant to retry; do not
remove the replay ledger. A malformed replay ledger refuses further imports.
The archived signature is the same snapshot used for verification.

What a grant proves:

- The signature proves that someone with the key signed these exact bytes.
- The verifier's signers file decides whose key that is.
- A hardware key or a key behind Touch ID proves that a person was present.
  A touch does not prove they read the rule, so read it on screen first. Mora
  cannot tell which kind of key signed.
- `machine` and `--agent` are what the signing tool reported. They are not
  proven.

Modes:

- `warn` sends the rule's message to the agent.
- `shadow` logs matches but never sends anything.
- `--holdout` sends the warning to only half of the sessions, picked by a hash
  of the session id, so you can compare the warned and silent groups.

`mora hook install --pre-tool` adds one `PreToolUse` entry for Bash to
`~/.claude/settings.json`. `mora hook uninstall --pre-tool` removes only that
entry, and `mora hook status` shows a `PreToolUse` line. The warning reaches
the agent with the result of the command, not before the command runs, so it
shapes the next call rather than stopping this one.

The hook fails open: on any error, timeout or crash it prints nothing and the
command goes ahead. Set `MORA_PRETOOL_OFF=1` to turn it off without
uninstalling it. While a rule is active, each Bash call adds one line to
`~/.local/state/mora/rules/hook.jsonl` with the time, session and tool call
ids, the group, and which rules matched and warned. The log never contains
the command text, the working folder, the prompt or the transcript path.

### Rejected or interrupted commands

`mora check` counts the commands you rejected or interrupted, and tells you
whether an agent tried them again in a later session. It reads your local
Claude Code and Codex transcripts and writes nothing.

```bash
mora check
mora check --since 30d       # also 24h or 2026-11-01
mora check --json
```

The output is safe to paste. It holds counts, dates and fixed table text only:
no command, argument, path, prompt, host name or session id. By default it
reads every transcript on disk. It opens only the transcript files and uses no
network. It never follows a symlink to a transcript file or folder. A link such
as `~/.codex` is followed only when it stays inside your home folder. Anything
skipped shows up as `Symlinks skipped`.

A correction here means one of two things that Claude Code records in a typed
field: you said no at a permission prompt, or you pressed Esc while a tool ran.
Mora never reads what you typed. These do not count, and each has its own line
in the output:

- a block from a rule, a hook or auto mode;
- a sibling call that was cancelled when another call was interrupted;
- an interrupt inside a subagent, because a parent or a task stop can end one;
- an interrupt from a shutdown or just before a turn that a person did not start.

Edit and other tools are counted but not scored, because rules cover Bash only.

Two numbers answer "did it come back?". `same command` means the later command
matches after names, numbers, hashes and free text are smoothed out, so
`rm -rf /tmp/a/build` and `rm -rf build` match but `rm -rf dist` does not.
`same shape` compares the short public name, such as `rm -rf`, so all three
match. A later session is a different conversation that started after the
rejection. A fork or a resume of the same conversation does not count, and
neither does a session that was already running. A later call counts whether
it ran, was rejected again or was blocked, because the number is about what
the agent tried.

With `--since`, Mora still looks at older records in the files it opens, to see
when a session began and which commands were already rejected. It does not open
a file last written before the cut, which has two effects. A rejection in such a
file is unseen, so its command can land in the baseline. And a session resumed
from such a file looks as if it began before the cut, because Mora cannot see
that its first calls are copies. Its new work then does not count as later, so
`--since` can show fewer repeats than a full run. Under `Sessions read`, the
session counts cover the files Mora opened, while the call counts cover the
window.

The baseline asks the same question about commands nobody rejected or
interrupted, once for `same command` and once for `same shape`. Compare each
rate with its own baseline. Most shapes come back anyway, so a high `same shape`
rate means little alone. A rate close to its baseline means the correction
changed nothing that can be seen. Under 10 commands with a later session, Mora
tells you to read the numbers as counts. With none, it prints no rate at all.

Read these numbers with care:

- A rejection does not always mean the command was wrong. The timing may have
  been off, or you may have wanted another step first.
- An interrupt can mean you ran out of patience with a slow command.
- The later run may be exactly what you asked for. Mora cannot see that.
- In auto or bypass mode you rarely see a prompt, so few commands can be
  rejected at all. A small count comes from the mode. It does not show good
  behavior.
- Common commands come back anyway. Always read the rate beside the baseline.
- `same command` merges different files that have the same name, and it misses
  the same action on a different target. The `same shape` number shows that
  second case.
- One big session can dominate. In the data this was built on, one session held
  1,113 of 1,587 calls.
- Recent commands have no later session yet, so `With a later session` trails
  `Commands rejected or interrupted`.
- One rejection of parallel calls marks every call in the group. `User actions
  behind these` shows how many separate agent messages were involved.
- A program that answers permission prompts through the SDK looks the same as
  a person.
- A Claude Code session started from inside an agent's shell may save no
  transcript, so Mora cannot see it.
- Mora reads this machine's files only, so a repeat on another machine is
  invisible. Claude Code also deletes old transcripts by default, after
  `cleanupPeriodDays`.
- Codex does not record a rejection in a form Mora can trust, so Codex prints
  `no rejection signal`, not a zero. Codex can only repeat a command you
  rejected in Claude Code.

## Companion

### Read verbs for desktop and scripts

`mora companion health --json`, `mora companion today --json` and
`mora companion context --mode <think|search|meeting_prep> --query <text> [--scope <scope>] --json`
emit the same `mora.companion.health`, `mora.companion.today` and `mora.companion.context`
documents the loopback listener serves. The planned Mac app will read them from its bundled binary.
`context` has no human rendering and requires `--json`.

## Daily use

### Brief

```bash
mora brief
mora brief --fresh
mora brief --entity "Sam" --since-days 7
```

The brief shows new or changed items, cited obligations, open local tasks, and
health warnings. `--fresh` rebuilds today's view from the local vault. It does
not sync the network sources. Use a scheduled pulse or run sync first when you
need new source data.

The daily scheduled job writes a dated brief under `briefs/` in the vault:

```bash
mora schedule install pulse-daily
```

If a meeting brief links evidence to the wrong attendee, correct the link:

```bash
mora brief correct --memory-id <id> --attendee <email-or-handle> --confirm
mora brief correct --memory-id <id> --attendee <email-or-handle> --unlink --yes
```

`--confirm` records a positive link. `--unlink` is destructive and needs
`--yes`. Add `--json` for the `mora.brief.correct` v1 receipt: the decision, the
memory id, the source and attendee atoms the ledger keys on, and the entry id.

### Write a memory

Save a note, fact, decision, or insight that you want agents to remember:

```bash
mora write --scope project:acme --type decision --title "OAuth" --text "Use PKCE."
```

Mora stores authored memories as readable Markdown in the vault. They can be
searched, corrected, backed up, and shared. Connector data stays read-only.

Run inside a bound project folder, `mora write` defaults to that project's
scope and prints a notice on stderr; `--scope` overrides it. Without `--mine`
the note is saved as unconfirmed and follows `mcp_write_policy` in any terminal.
`open` saves it at once, `propose` queues it, and `readonly` refuses it. Under the
default policy it runs the same hold checks as an MCP write; a held note goes to
the proposal queue. A note that passes carries
the `mora-tentative` tag, appears in `mora review`, and stays out of the
prompt-recall hook (a decision can still show in the project brief as an
unconfirmed note). One stderr line says so.

Add `--mine` to save the note as your own statement, owner-confirmed. It needs
your own terminal and a typed yes (see owner-confirmed under agent writes).
`mora write --json` emits the `mora.write` v1 receipt with the saved memory's
id, path, scope, type, and title, plus `owner_confirmed` (present only when it
is true), `trust` (`"tentative"` for a tentative save, absent otherwise)
and `index_updated`. A `false` `index_updated` means
the vault write succeeded but the derived search index needs a later rebuild;
the accompanying human warning stays on stderr.

### Search, read, and think

```bash
mora search "OAuth status" --scope project:acme
mora read <id>          # prints the note body; cut at a limit with a notice that points to --json
mora read <id> --json
mora list --scope project:acme --json
mora context --query "auth" --scope project:acme --budget 6000 --json
mora think "What did Sam decide about pricing?" --json
```

Every one of these emits a document with `schema` and `schema_version`:
`mora.read`, `mora.list`, `mora.search`, `mora.context`, and `mora.think`, all
v1. `mora delete <id> --yes --json` emits `mora.delete` v1.

**Shape change in this release.** `search --json` and `list --json` used to
print a bare JSON array. An array cannot carry the schema envelope, so the rows
now sit under a `memories` key:

```json
{ "schema": "mora.search", "schema_version": 1, "memories": [ … ] }
```

The same move applies to every command that printed a bare array. Old shape →
new shape:

| Command | Was | Now |
|---|---|---|
| `search --json`, `list --json` | `[ … ]` | `{ "memories": [ … ] }` |
| `tasks list --json` | `[ … ]` | `{ "tasks": [ … ] }` |
| `loop list --json` | `[ … ]` | `{ "loops": [ … ] }` |
| `merge list --json`, `teach identity list --json` | `[ … ]` | `{ "pending": [ … ] }` |
| `connectors list --json` | `[ … ]` | `{ "connectors": [ … ] }` |
| `teach examples --json` | `[ … ]` | `{ "examples": [ … ] }` |
| `teach history --json` | `[ … ]` | `{ "entries": [ … ] }` |

Adding a field to any payload is a minor change and never bumps
`schema_version`; removing or renaming one is breaking and does. Read the fields
you know and ignore the rest.

These rules are the same for every command, so they are stated once here rather
than repeated per verb. If you are writing a program against Mora, read
[the machine contract](architecture/22-cli-contracts.md): the envelope, the
stdout/stderr split, the exit codes, the full error-code table, which commands
have no `--json` document and why, and exactly what a pinned consumer may rely
on — with the test that enforces each claim named.

`mora think` makes no model call. It returns cited evidence, coverage gaps, and
a prompt that your agent can use. A result may include
`later_related_evidence`. This means a newer, strongly related record exists.
It does not mean the old record was closed or replaced.

Current-state and open-loop queries also use Mora's typed commitment inventory
when it is available. Owner, direction, due time, lifecycle, and closure fields
are part of the tested brief contract. They are still derived evidence. Read
the citation before you act.

### Meeting prep

```bash
mora brief --event-id calendar_event/abc
mora brief --event-id calendar_event/abc --at 2026-07-10T15:00:00Z
```

The event view shows cited prior context, open items, and source age. `--at`
makes the time-dependent view repeatable for a test or review. MCP clients may
request `meeting_prep` by person name. When no upcoming event matches but a
general next event exists, the response sets `name_fallback: true`; clients
must disclose the fallback instead of presenting it as the named meeting.

### Tasks

```bash
mora tasks add "Reply to Sam about the launch" --pri P0
mora tasks list
mora tasks done "Reply to Sam about the launch"
mora tasks sync --write
```

These tasks live in Mora. They do not change tasks in another service.

`add`, `done`, and `sync` each take `--json` and emit the matching
`mora.tasks.add`, `mora.tasks.done`, or `mora.tasks.sync` v1 receipt. The task
name is the first positional argument, so it can never start with `-`: `mora
tasks add --json` is a usage error, not a task named `--json`.

Two rules follow from that:

- Quote a name that contains spaces. An unquoted extra word is a usage error,
  not a silently shortened name — `mora tasks done alpha beta --json junk` fails
  rather than closing `alpha beta` and dropping `junk`.
- Pass a name that really does start with `-` after `--`: `mora tasks add --
  -urgent` and `mora tasks done --json -- -urgent`.

### Health

```bash
mora sync status
mora doctor
mora doctor --strict
mora doctor --json
mora doctor check imessage-access --json  # read-only first-run access check
mora doctor --pulse
mora doctor --repair --dry-run --json
mora doctor --repair --yes --json
```

For AI client registration, use `mora integrations list|connect|disconnect`; see
[First-run contracts](companion-contract.md#first-run-contracts-k8-k9) for arguments and receipts.

`doctor` checks paths, the vault, index, source age, token placement, storage,
backup state, and configured shares. On macOS it also tests protected reads.
`--strict` exits with an error when a critical check fails. `--pulse` checks
freshness and can show a native alert on macOS.

The JSON report separates raw `observed` probe results from typed `diagnosis`.
When Mora cannot prove a cause, it reports `cause_unverified`; it does not infer
a permission problem from connector error prose. `--repair --dry-run --json`
returns the exact safe mutation plan without changing state. Applying that plan
requires `--yes` and records before/after verification for every action. An index
rebuild is verified only when `index_db`, `index_fresh`, and
`index_matches_vault` pass afterward. If a check remains failed, repair exits
with an error and reports `verified: false` with a `detail` explaining the
unresolved condition and why another repair would be planned. For example, a
journal path outside the vault cannot be covered by rebuilding; its evidence
is preserved for investigation. Successful repairs are not planned again while
their checks remain healthy. `doctor --repair --yes` also exits 1 during a
legitimate in-flight ingest if pending operations or non-empty journals keep the
index dirty after repair. Doctor never applies unsafe or destructive repairs.

`mora doctor --json` emits the `mora.doctor.report` v1 receipt — the same report
it always printed, now with `schema` and `schema_version` beside its existing
fields. `mora doctor --pulse --json` emits `mora.doctor.pulse` v1. Neither
command's exit status changed: `--pulse` still exits 2 on an unhealthy report
and `--strict` still exits 1.

Every other machine surface carries the same envelope, including
`mora config --json`, `mora config <key> <value> --json`, the `forget`/`unforget`
receipts, the `teach` verbs, `mora share <verb> --json`, `mora connectors
enable|disable --json`, `mora mcp proposals … --json`, and `mora serve http
status --json`. `mora capabilities --json` lists every published schema name in
its `schemas` array, and its `mcp.schemas` section carries the MCP tool payload
versions — MCP tool results themselves stay unversioned so they do not grow
against the per-call token ceiling.

For agent-facing status checks, `mora version --json` (also `mora --version
--json` and `mora -v --json`) emits the `mora.version` v1 receipt with the
stamped version, commit, build time, Go version, OS, and architecture. `mora
pulse --json` emits the `mora.pulse` v1 receipt with a `sources` array of the
same per-source freshness facts used by Mora's health reporting. Both receipts
include top-level `schema` and `schema_version` fields.

`mora index --json` reports the current `mora.index` v1 status receipt; `mora
index rebuild --json` emits its own `mora.index.rebuild` v1 receipt with the
rebuild subcommand, indexed document count, duration, and resulting index state. `mora sync status --json` emits a
`mora.sync.status` v1 receipt with a deterministic `sources` array. Every
configured source instance appears, including disabled and never-synced
instances, and can be reconciled one-to-one with `mora sources list --json` by
`instance_id`/`name`. Each row keeps the stable instance name in `source` and
`instance_id`, identifies its logical `type` and non-secret account label, and
reports whether it is configured and enabled. It also carries state (`fresh`,
`stale`, `failed`, or `never`), success and attempt timestamps, item and error
counts, and the current typed `error_code` plus free-text `last_error`. Legacy
status files whose configured source was removed remain visible with
`configured: false` instead of being mistaken for current configuration.

Mora shows failed, never-run, or stale sources in briefs and read paths. It
does not turn missing current data into a clean empty answer.

## Corrections and removal

### Teach

Teach records a local human decision and rebuilds the derived view.

```bash
mora teach identity list
mora teach identity confirm --handle <phone> --email <address> --yes
mora teach identity reject --handle <phone> --email <address>
mora teach identity undo <ledger-id>

mora teach commitment not-a-commitment --memory-id <id> --yes
mora teach commitment wrong-person --memory-id <id> --person sam@example.com --yes
mora teach commitment wrong-direction --memory-id <id> --direction owed_by_self --yes
mora teach commitment already-closed --memory-id <id> --yes
mora teach commitment duplicate --memory-id <id> --duplicate-of <commitment-id> --yes

mora teach memory correct --id <id> --title "Corrected" --text "..." --yes
mora teach memory supersede --id <id> --title "Replacement" --text "..." --yes
mora teach memory retract --id <id> --yes
mora teach history --memory-id <id>
mora teach undo <ledger-id>
```

Identity matches are proposals until you confirm them. Connector source files
stay unchanged. Memory revision commands apply only to memories that you wrote.

Concurrent correction, supersession, and retraction commands for the same current
memory have one winner. Losing commands return a conflict before creating a
replacement. Re-read the current revision before deciding again. Undo checks for
active descendants under the same governance lease, so undo the newest revision
first. Rebuild runs after releasing that lease; if rebuilding fails, the committed
decision and replacement remain with dirty markers for recovery. A failed ledger
append removes its own replacement; cleanup failures explicitly name the leftover.
This does not make the memory file and ledger a single crash-atomic transaction,
and does not repair historical forks created by older versions.


`mora teach identity confirm --json` and `mora teach identity reject --json`
emit the `mora.teach.identity.confirm` and `mora.teach.identity.reject` v1
receipts with the decided pair, the ledger entry id, the corroborating evidence,
and the affected memory ids. The same command under `mora merge` emits
`mora.merge.confirm` and `mora.merge.reject`. Under `--json` the human review
block is not printed; its facts ride the receipt instead.

`mora teach history --json` emits the `mora.teach.history` v1 receipt. Its
decision log lives under `entries`, and is `[]` when there is no history.

### Delete or forget

`mora delete <id> --yes` removes one local memory. Inside an agent session it
needs `mcp_write_policy=open`. A connector can create the memory again on the
next sync. `forget --yes` is an [owner action](#owner-actions); list and
`--dry-run` stay read-only. Use `forget` for a lasting local block:

```bash
mora forget --chat imessage_chat/<guid> --dry-run
mora forget --chat imessage_chat/<guid> --yes
mora forget --handle +14155550123 --yes
mora forget --email sam@example.com --yes
mora forget list
mora forget list --json
mora unforget <entry-id> --yes
```

Run `--dry-run` first. Forget removes matching local memories and blocks their
return. It never deletes source data from Google, Apple, or GitHub.
`mora forget list --json` emits the `mora.forget.list` v1 receipt with active
entries under `entries`.

## Reviewed retention

Retention is a report-first workflow. The report is read-only and defaults to
memories older than 365 days with a 30-day encrypted local recovery window.
Every candidate needs an explicit decision before execution. A long iMessage chat
that has several records is never a candidate, because its records share one
identity; use `mora forget --chat` for it.

```bash
mora retention report --json
mora retention decide <report-id> <memory-id> --action keep
mora retention decide <report-id> <memory-id> --action change-class --class durable
mora retention decide <report-id> <memory-id> --action compact --summary "Durable conclusion"
mora retention decide <report-id> <memory-id> --action delete
mora retention execute <report-id> --yes --json
mora retention verify --json
mora retention recover <manifest-id> --yes --json
```

`retention verify` compares `vault_count` with the current, non-tombstoned Teach
projection in the index. Retained superseded, retracted, and undone replacement
files are counted separately in `historical_count`. All listed files are still
parsed; unreadable or invalid documents make verification unhealthy and appear
as vault-relative `invalid_memory_paths`. History excluded from ordinary search
is not an index omission. This checks retained files, not proof that historical
files deleted outside Mora still exist. Unhealthy checks retain the existing CLI
contract: exit 1 with diagnostics on stderr, including with `--json`; only healthy
checks emit a versioned JSON receipt on stdout.

Retention execution refuses a report that would leave no current, non-tombstoned
memory. This preflight happens before recovery-key, manifest, ledger, or vault
writes. Keep a current memory or compact a candidate into a current survivor;
historical files and tombstones do not count. The normal empty-index and vault
identity guards stay enabled. Run execution against an unchanged vault: preflight
is not a transaction against concurrent edits or Teach decisions, and other
mid-execution failures can still require recovery. Intentional emptying through
retention is not supported by this policy.


Execution refuses incomplete decisions, changed files, or a target set that no
longer matches the reviewed report. Before mutation it writes an AES-GCM
encrypted recovery manifest under Mora's state directory, then rebuilds and
checks the index and graph. Recovery refuses expired manifests and changed
targets. It restores only suppressions created by that retention report.

## Schedules and durable loops

Mora uses launchd on macOS and Task Scheduler on Windows. On Linux it prints a
cron line that you can install.

```bash
mora schedule install ingest-hourly
mora schedule install index-hourly
mora schedule install pulse-daily
mora schedule install doctor-pulse
mora schedule install backup-daily
mora schedule install git-daily
mora schedule install lint-weekly
mora schedule list
mora schedule list --json
```

Run or remove a job with:

```bash
mora schedule run pulse-daily
mora schedule uninstall pulse-daily
```

`mora schedule list --json` emits the `mora.schedule.list` v1 receipt with
schedule entries, cadence, next run, and installed state.

Only `pulse-daily` has a direct `schedule run` command. It uses a durable loop
so a second run for the same day does not advance the brief twice.

### Durable loop commands

A loop is a local lease and result record for automation. Register a loop,
begin one run, send heartbeats while it works, then finish it:

```bash
mora loop register daily-report --cadence daily --command "my-report-command"
mora loop begin daily-report --json
mora loop heartbeat daily-report --run <run-id> --json
mora loop done daily-report --run <run-id> --ok
mora loop done daily-report --run <run-id> --fail "short reason"
```

Inspect one loop or list all loops:

```bash
mora loop status daily-report --json
mora loop list --json
```

The CLI uses `done` for finish and `status` for inspect. A run ID prevents an
old worker from closing a newer run. A crash can leave an uncertain outside
effect. Review the status before you repeat that effect.

`mora loop register --json` emits the `mora.loop.register` v1 receipt with the
stored registration. The loop id is the first positional argument and can never
start with `-`: `mora loop begin --json` is a usage error, not a run of a loop
named `--json`.

## Update

Data refresh and app update are separate.

Refresh data:

```bash
mora sync status
mora sync google
mora sync github
mora sync filesystem
mora sync imessage
mora sync applecalendar
mora reingest --full
```

`reingest --full` rewrites current memories with the latest extraction logic
and rebuilds the graph. Use it after an update that changes extraction.

Choose the automatic-check policy and inspect its local receipt:

```bash
mora upgrade --policy auto    # saves policy; does not install the daily job
mora schedule install update-daily
mora upgrade --policy notify
mora upgrade --policy off     # scheduled checks make zero network or notification calls
mora upgrade --status
mora upgrade --status --json
```

The default is `auto` for a released binary whose resolved executable has the
`Mora.app/Contents/MacOS/mora` path shape, `notify` for another released binary,
and `off` for source/local builds. The status reason is `mora_app_path`: this
stage recognizes layout only and does not claim the app signature was verified.
The updater verifies the bundle identity before applying an update.
The policy and cached status are local. Check receipts live under Mora's state
directory and contain versions, timestamps, and typed outcome codes only—not
GitHub tokens, private paths, source content, or raw error text. A failed check
keeps the last known available version. On macOS, update notifications are
restrained to one per version every 72 hours, and a notification failure leaves
the cached warning visible.

`mora schedule install update-daily` installs the daily policy check on macOS
(including LaunchServices routing) and Windows; on Linux it only prints the
crontab line for you to add. It runs at 04:00, not at install or login.
`notify` checks and records a waiting update, posts a notice only on macOS, and
does not install the update. Update notices work only on macOS today. On Windows
or Linux, run `mora upgrade --status` after a check has run. It prints the saved
result of the last check and does not check again, so an `update available` line
can name a release that you installed after that check. On Linux, the daily
check runs only after you add the printed crontab line (or your own systemd user
timer). If no check has run, the command shows `last check: never`.
`off` returns before any network, notification, receipt, or lease write. `auto`
can apply only when the running executable resolves inside `Mora.app`, the
installed bundle passes its exact version/architecture/Developer ID/notarization
checks, strict product health passes, the app parent is writable, and those
identity and health observations still pass immediately before swap.

Automatic application downloads the canonical architecture-specific `_app.zip`
and `checksums-app.txt`, verifies the checksum and staged bundle through the
same trust chain as manual whole-app upgrade, and atomically swaps at the same
app path. Launch/version/signature, conditional index-schema rebuild, and strict
health must then pass. A failure rolls the app back; rollback and rebuild
outcomes remain visible in `upgrade --status`. An unwritable app is recorded as
`deferred [app_unwritable]`, falls back to the restrained notification, and is
not retried for the same version. Use the printed Homebrew/manual recovery
command instead. No receipt stores raw errors or recovery paths.

Check or manually update the installed release:

```bash
mora upgrade --check
mora upgrade
```

A direct signed-app install downloads the app ZIP and replaces the full checked
bundle. A standalone install uses the raw release archive. Update the signed
Homebrew Cask with `brew update` and
`brew upgrade --cask pyranthus-hq/tap/mora`. Source builds do not self-update.

After update, check:

```bash
mora version
mora doctor
mora sync imessage       # when you use iMessage
mora sync applecalendar  # when you use Apple Calendar
```

## Uninstall

### Signed macOS app

```bash
(
  set -e
  mora_uninstaller="$(mktemp -t mora-uninstall)"
  trap '/bin/rm -f "$mora_uninstaller"' EXIT
  curl -fsSLo "$mora_uninstaller" https://raw.githubusercontent.com/pyranthus-hq/mora/main/uninstall-app.sh
  sh "$mora_uninstaller"
)
```

The script checks that the target is the official signed Mora app. It removes
the app and only PATH links that point to that app. It keeps the vault, config,
state, and any `mora.standalone-backup`. Remove the Full Disk Access entry in
System Settings yourself.

Remove scheduled jobs before deleting the app. The app uninstaller does not
remove them. List every installed job, then uninstall each name shown:

```bash
mora schedule list
mora schedule uninstall <job-name>
mora hook uninstall
mora serve http uninstall
```

### macOS and Linux script (`uninstall.sh`)

The script first runs `mora hook uninstall`, `mora serve http uninstall`, and
`mora schedule uninstall` for each installed job. It then deletes your login
tokens, sharing keys, and `http.json`, and removes the binary. It keeps the
vault, config, data, and state; add `--purge` to delete those too.

### Windows

```powershell
iwr https://raw.githubusercontent.com/pyranthus-hq/mora/main/uninstall.ps1 -OutFile $env:TEMP\uninstall-mora.ps1; powershell -ExecutionPolicy Bypass -File $env:TEMP\uninstall-mora.ps1
```

The script removes the installed program, PATH entry, and Mora scheduled tasks.
It keeps the vault and config unless you pass `-Purge` and confirm.

## Backup and sharing

These commands solve different problems.

### Local backup

```bash
mora backup
mora backup --json
```

This creates a timestamped `.tar.gz` of the vault under
`<state_dir>/backups/`. Mora writes a temporary archive, checks that writing and
closing it succeeded, then publishes it and prints the path. It does not leave
the computer. The archive is plaintext and is not a full config backup. Copy it
to safe storage yourself if you need an off-device copy.
`mora backup --json` emits the `mora.backup` v1 receipt with the archive path,
byte size, and creation time.

Install a daily local archive job with:

```bash
mora schedule install backup-daily
```

### Plaintext git backup

`mora sync git` is a one-way push to a private git remote that you control.

```bash
mora sync git --init --remote git@github.com:you/mora-vault.git
mora sync git
mora schedule install git-daily
```

Or let the authenticated `gh` command create a private GitHub repository:

```bash
mora sync git --init --github
```

Mora does not force-push. It stops on a non-fast-forward error. It ignores the
index, database files, `.DS_Store`, and token directory. It also stops if git
already tracks a protected file.

This path does **not** encrypt the vault. A private repository uses the remote's
access control.

Restore into a new, empty path. Do not clone over your active vault:

```bash
git clone <remote> ~/vault/mora-restored
mora init --vault ~/vault/mora-restored
mora index rebuild
```

Run `mora init --vault` in an interactive terminal. If Mora already points to a
different vault, it shows both paths and asks you to confirm the change. Check
them before you approve it.

### Encrypted sharing

`mora share` sends only memories that you wrote in one scope. It never sends
Gmail, iMessage, calendar, filesystem, or GitHub connector records. Data is
encrypted with age before it goes to a private git remote or user-owned S3/R2
bucket.

The receiver first creates a key:

```bash
mora share keygen
```

The receiver sends the printed public key through a trusted channel. The secret
key stays under `<config_dir>/share/`.

Publish through private git:

```bash
mora share init acme --scope project:acme \
  --recipient age1... \
  --remote git@github.com:you/acme-share.git
mora share preview acme
mora share push acme
```

Subscribe and pull:

```bash
mora share subscribe neil --remote git@github.com:them/acme-share.git
mora share pull neil
mora share list
mora share remove neil --yes
```

Received data has its own index beside the vault. Search results name the
publisher. Received data does not join your person graph or local backup.

When the publisher has not pushed since your last pull, `mora share pull`
checks the copy you already have and prints `up to date`. It does not decrypt
or rebuild anything, and the share stays fresh in `mora doctor`. When something
changed, the pull rebuilds and prints how many memories are new or changed and
how many were removed.

### S3 or R2 bucket sharing

Bucket sharing uses the same encryption and scope rules. It adds signed
manifests, content hashes, and a version check. The bucket still sees object
sizes and update times. The bucket locator acts like a read credential, so keep
it private.

Set credentials in the environment. The default prefix is `MORA_SHARE`:

```bash
export MORA_SHARE_ACCESS_KEY_ID=...
export MORA_SHARE_SECRET_ACCESS_KEY=...
```

Standard `AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` are fallback names.
Use `--secret-ref TEAM` to read `TEAM_ACCESS_KEY_ID` and
`TEAM_SECRET_ACCESS_KEY` instead.

Publish:

```bash
mora share fingerprint
mora share init acme --scope project:acme --recipient age1... \
  --via r2 --bucket my-bucket --endpoint https://<account>.r2.cloudflarestorage.com \
  --prefix shares/acme
mora share preview acme
mora share push acme
```

Subscribe:

```bash
mora share subscribe neil --via r2 --bucket my-bucket \
  --endpoint https://<account>.r2.cloudflarestorage.com \
  --prefix shares/acme --confirm-pin <publisher-fingerprint>
mora share pull neil
```

Confirm the publisher fingerprint through another trusted channel. A signed
manifest proves who published it only after you confirm the first key. The
publisher gets the value from `mora share fingerprint`; do not copy it from the
bucket or the receiver's first response.

### Sharing storage and cleanup

Mora limits the whole product footprint to 15 GiB by default. A pull that would
cross the limit stops and prints the exact larger value you can choose.

```bash
mora share gc
mora share gc neil
mora share storage-limit 20GiB
```

Garbage collection removes old or incomplete local share generations. It does
not remove the published head. Raising the limit is an explicit local choice;
`mora doctor` still reports 15 GiB as its recommended ceiling.

Removing a subscriber stops future pulls and deletes its local received corpus.
It cannot erase a copy that another person already pulled. Git history may also
keep old encrypted files.

## Settings and environment variables

Show current paths and main settings:

```bash
mora config
```

The default paths are:

| Path | Contents |
| --- | --- |
| `~/vault/mora` | Plain Markdown memories. This is the source of truth. |
| `~/.local/share/mora` | Rebuildable SQLite index and received share data. |
| `~/.local/state/mora` | Sync state, usage log, receipts, and local backups. |
| `~/.config/mora` | Settings, OAuth tokens, HTTP token, and share keys. |

Useful config commands:

```bash
mora config context small
mora config context default
mora config context large
mora config embedder static
mora config embedder ollama
mora config mmr on
mora config mcp-write-policy propose
```

Context profiles set default tool budgets. `small` uses about 3,000 tokens,
`default` uses about 6,000, and `large` uses about 12,000. The large profile
allows an explicit per-call maximum of 50,000 tokens. The small and default
profiles keep a 20,000-token ceiling.

MMR is an optional duplicate-reducing rerank. It works only with the semantic
Ollama embedder.

### Main environment variables

| Variable | Use |
| --- | --- |
| `MORA_VAULT` | Select another absolute vault path for this process. It is not saved to `config.toml`. |
| `MORA_CONFIG_DIR` | Move the whole Mora setup root for an isolated run. Defaults for vault, data, and state move under it. |
| `MORA_GOOGLE_CREDENTIALS` | Path to your Google installed-app OAuth client JSON. |
| `MORA_GITHUB_TOKEN` | Read-only GitHub token. Mora does not save it. |
| `MORA_EMBEDDER` | `static` or `ollama`. A set value overrides config. |
| `MORA_OLLAMA_URL` | Ollama URL. Mora refuses a non-loopback address. |
| `MORA_OLLAMA_MODEL` | Ollama embedding model name. |
| `MORA_PORT` | Port for `mora serve http`. Default is `7777`. |
| `MORA_SHARE_ACCESS_KEY_ID` | Bucket share access key. A custom prefix is allowed. |
| `MORA_SHARE_SECRET_ACCESS_KEY` | Bucket share secret key. A custom prefix is allowed. |
| `DO_NOT_TRACK=1` | Disable local usage logging. |
| `MORA_LOG_QUERIES=1` | Keep raw search query text in the local usage log. Off by default. |
| `NO_COLOR` or `MORA_NO_COLOR` | Disable terminal color. |
| `MORA_NO_BANNER` | Hide the setup banner. |
| `MORA_NO_NOTIFY` | Disable macOS brief and health notifications. |

Installed schedules copy `MORA_GOOGLE_CREDENTIALS`, `MORA_CONFIG_DIR`, and
`MORA_VAULT` when needed because OS jobs do not load your shell profile. The
HTTP service copies `MORA_CONFIG_DIR`, `MORA_VAULT`, and `MORA_PORT`.

Tell Mora about your other email addresses in `config.toml`:

```toml
self_emails = "you@work.com, you@icloud.com"
```

Mora uses these addresses to assign meeting commitments. If it cannot identify
you safely, it does not guess.

### Local usage log

```bash
mora usage report
mora usage report --json
mora usage queries on
mora usage queries off
mora usage off
mora usage on
```

The log stays at `<state_dir>/usage/events.jsonl`. By default it keeps command
names, times, counts, sizes, and timing data. It does not keep query text,
memory text, IDs, excerpts, attachment paths, or vault paths. Query logging is
a separate opt-in. Mora does not send the usage log anywhere.
`mora usage report --json` emits the `mora.usage.report` v1 receipt, including
whether tracking is disabled.

`mora usage report` keeps its compact global headline (`total calls`,
`empty-result rate`, and `latency p50`) and then prints a tool-name-sorted
scorecard. Each row includes calls, an empty-result rate only for tools whose
result count represents a returned collection or found/not-found result,
latency p50/p95, and a deterministic output-size estimate (`ceil(output_bytes
/ 4)`). Output estimates include coverage such as `1/2 events`: older valid
events predate `output_bytes`, so Mora reports the missing coverage rather than
inventing an estimate. The report never prints logged query text, even if query
retention was explicitly enabled.

## How search works

The Markdown vault is the source of truth. `index.db` is a local cache that Mora
can rebuild:

```bash
mora index rebuild
```

Search has two routes.

### Default static route

The default static embedder uses:

1. stemmed full-text search (`porter unicode61`) over each parent memory, with
   BM25 weights boosting `title` (`5.0`) and `tags` (`3.0`) so title and tag hits
   rank ahead of body hits, and trailing `'s` stripped on query tokens. The
   query ORs its content terms (common words such as "the" are dropped; a query
   of only common words keeps them all), and bm25 ranks the best match first. An
   index built before stemming was added picks it up with
   `mora index rebuild --if-needed`;
2. bounded stemmed full-text search over message segments inside Gmail and
   iMessage, added as extra candidates when a message body matches.

The static route is the keyword surface. It does not run the person-graph
expansion (that step, `graphExpandIDs`, exists only in the semantic route
below), so a query that names a person finds notes by their words, not by the
people they mention. The static hash vectors are built for compatibility, but
the default route does not use them as semantic search.

### Semantic route

When a real semantic Ollama embedder is active, Mora combines four ranked
lists:

1. parent full-text search;
2. vector similarity;
3. one-hop person-graph expansion; and
4. Gmail/iMessage message-segment full-text search.

It joins these lists with Reciprocal Rank Fusion, or RRF. RRF scores the
position of a result in each list. This avoids comparing raw full-text and
vector scores as if they had the same scale.

Enable local semantic search with:

```bash
mora config embedder ollama
```

Mora uses `nomic-embed-text` by default. It accepts only a loopback Ollama URL.
If Ollama is not available, Mora warns and falls back to the static route.

A note longer than the model can read does not stop a rebuild. Mora halves the
text and retries until the model accepts it, so the vector covers the start of
the note only. Full-text search still covers the whole note.

### Written decisions rank above long files

After either route has ranked its matches, Mora moves a note that someone wrote
a few places up the list. A correction moves up at most 4 places, a decision at
most 3, and a fact or insight at most 1. A note you confirmed in `mora review`
gets the same bonus plus 2 more. A note nobody has reviewed yet (tentative)
does not move, and neither does a source file or connector record. A row never
moves up more than its own bonus. This stops a short decision from sitting
behind long files that only repeat its words. The reorder changes no score and
drops no row. A weak decision far down the list still stays behind a strong
match, and Mora does not claim this makes search more accurate.

Under the default `tentative` write policy an agent's note is tentative, so it
cannot raise itself by choosing a type. Under the `open` write policy an
agent's note is not tentative, so its type can raise it.

### Entity graph

Mora builds people from connector metadata such as sender, recipient,
organizer, attendee, and iMessage contact handle. It also indexes scopes, tags,
and wiki links.

```bash
mora entities
mora entities "Sam"
mora graph
mora graph "Sam"
mora entities --json
mora graph --json
```

`mora entities <name>` also accepts a first name: it says "matched by name
prefix" and lists the other candidates. The MCP `get_entity` tool does not do
this and needs the full name.

Mora uses strict rules for identity merges. Address Book evidence can create a
proposal, but only `mora teach identity confirm` applies it.
The JSON receipts are `mora.entities` v1 and `mora.graph` v1; their arrays now
live under the named `entities` key alongside `schema` and `schema_version`.

## Privacy boundary

The exact boundary is:

- Mora reads enabled sources. It does not write to Gmail, calendars, iMessage,
  WhatsApp, files, or GitHub Issues.
- Google uses read-only OAuth scopes. GitHub Issues uses read-only API calls.
- iMessage and WhatsApp use SQLite `mode=ro`. Apple Calendar uses `mode=ro` plus
  `query_only(1)` and reads the live write-ahead log.
- The vault, index, tokens, sync state, and local usage log stay on the computer
  by default.
- Source sync and release update need the network.
- `mora sync git` sends plaintext to the remote you choose.
- `mora share` sends age-encrypted authored notes to the private git or bucket
  target you choose. Cloud storage still sees sizes and timing.
- `mora serve http` is loopback-only, but its bearer token must still be kept
  private.
- Optional Ollama requests are loopback-only.
- A cloud MCP client may send retrieved text to its own model provider. Mora
  cannot control that client's data policy.
- The local vault is plaintext. Protect the disk and your operating-system
  account.

## Troubleshooting

### Results look old

```bash
mora sync status
mora doctor --strict
```

Fix the named source, then run its `mora sync <source>` command. Mora keeps old
indexed data when a sync fails, so a search can work while still being stale.

### iMessage or Apple Calendar is denied

Use the [Full Disk Access steps](#full-disk-access-on-macos). Make sure the
entry is `Mora.app`, not only Terminal or an old standalone file. Reinstall
scheduled jobs after an app migration.

### Search index is missing or dirty

```bash
mora index rebuild
mora doctor
```

The index is a cache. Rebuilding it does not rewrite the source Markdown.

An index that reads `refreshing` needs no action. Search is already current; Mora
is rebuilding the entity graph, vectors and commitments in the background after a
write, or a rebuild is running. Starting another rebuild then only competes with
it for the index lock. If the catch-up stops, the state turns `dirty`.

### Google setup uses the placeholder client

Set an installed-app client JSON before connect:

```bash
export MORA_GOOGLE_CREDENTIALS=/absolute/path/to/oauth_client.json
mora connect google
```

If a scheduled Google sync uses this setting, reinstall the schedule while the
variable is exported so the OS job records the path.

### HTTP service is installed but not listening

```bash
mora serve http status
mora doctor
```

Check `<state_dir>/serve-http.err.log`. Make sure `MORA_PORT` is free, then run
`mora serve http install` again.

### Learn more

- [README](../README.md) — short setup and product promise.
- [Architecture](architecture/00-overview.md) — current code contract.
- [Windows details](windows.md) — Windows paths and schedules.
- [Security policy](../SECURITY.md) — private vulnerability reporting.

## Source-event activity and participation

`mora list --source imessage --event-since-hours 168 --limit 50 --json`
returns events, not recently rewritten files. Gmail, iMessage, WhatsApp,
Calendar, and Apple Calendar are supported; account selectors such as
`gmail:work` remain available. Valid windows are integers 1–8784 hours.
Unknown and future event times are excluded. Eligibility and newest-event
ordering happen before the limit; equal events use memory ID order.

Conversations prefer the newest validated retained message timestamp, then
explicit `meta.occurred_at`. Calendar activity means event start, not an edit
feed. Each event row names the selected UTC instant in `event_at`; the receipt
echoes `source`, `event_since_hours`, and `order: "source-event"`. Default
listing without the window keeps its existing write-time ordering.

A windowed receipt also states the bounds it applied, as `window_from` and
`window_to`. Both come from the single clock read the selection used, so two
rows returned by one call are never measured against different bounds, and both
are present even when the window selected no rows — they describe the read, not
the rows. They are serialised with `time.RFC3339Nano`, at the same precision as
`event_at`; RFC3339Nano is variable width (trailing fractional zeros are removed,
and zero nanoseconds omit the fraction), so compare parsed instants rather than
strings.
The bounds describe the closed interval `[window_from, window_to]`:
inclusive at both edges, so a row whose `event_at` equals either bound exactly
is in the window. A consumer re-applying the window must cut with `>=` and `<=`
and use the stated `window_from` rather than recomputing it from `window_to`
minus `event_since_hours`. A call without `event_since_hours` applied no window
and carries neither key.

With validated iMessage/WhatsApp evidence, `participation` reports `own_share`,
`last_own_at`, `is_group`, `latest_sender`, and `message_evidence_count`. The
denominator is retained evidence, not lifetime or fetched conversation size.
No own message gives `last_own_at: null`; missing group facts give
`is_group: null`. Without an evidence basis, participation is absent.
`automated: null` explicitly means no basis; it is not `false`. Automation is
stamped only from the latest validated retained sender: a 5–6 digit shortcode,
a North American toll-free sender, a Gmail notification/no-reply sender pattern,
or retained Gmail `List-Unsubscribe` / bulk-list-junk `Precedence` header facts.
A named `(smsfp)` contact is not automation evidence. Older Gmail Markdown that
did not retain those header facts remains unknown; rebuild never fetches or
invents them. Connector stamps carry a version, event source, participation,
automation basis, and a content-free retained-evidence fingerprint. A malformed,
stale, or unbound stamp is ignored and the same retained evidence is derived.

MCP `list_memory` accepts `source` and `event_since_hours` with the same
semantics and bounded row output, and states the same `window_from` and
`window_to` bounds on a windowed read. Its `since_hours` argument is a list-only
alias and cannot be combined with `event_since_hours`. **Search**
`since_hours` continues to mean memory creation/write time. MCP truncation
receipts still report rows omitted for the response budget.

The optional `scripts/dogfood-smoke.sh --allow-vault-read --binary /absolute/candidate
--vault /absolute/vault` runs against a private temporary **copy** of the vault
with isolated config/state and tracking disabled. It refuses symlinks, never
passes the original vault to the candidate, and prints only row/projection/
participation/no-basis counts. It does not sync connectors. Candidate search
may rebuild its disposable snapshot index; this is not a live-index rebuild.

### Corrections and dispositions

Use `mora write --target <memory-id> --disposition not-context|keep|done|outdated --title ... --text ...`. These flags create a `correction` memory and require an existing visible local target in the same scope. MCP `write_memory` accepts the same `target` and `disposition` arguments. A correction is an annotation only: it never hides a record, closes a commitment, or asserts supersession. Pending MCP proposals have no read-side effect until approval. List and search decorate local target rows with the latest valid correction; shared rows are never decorated.


### Opt-in activity search and disposition exclusions

`mora search "offer status" --event-since-hours 168 --json` bounds source-event
 time, not the time Mora wrote the Markdown. MCP `search_memory` accepts the same
`event_since_hours` window (1–8784 integer hours). Existing MCP `since_hours`
continues to mean memory creation/write time; supplying both intersects them.
Unknown and future source-event times are excluded. Bounds are inclusive, with
subsecond precision. Calendar events use their start, and conversations use the
latest validated retained message timestamp, then explicit `occurred_at` if no
message timestamp is available. There is no write-time fallback.

`mora search "offer status" --dispositions exclude:not-context --json` explicitly
excludes locally applied `not-context` corrections. Repeat `--dispositions
exclude:<value>` for additional values (`keep`, `done`, `outdated`). MCP accepts
`exclude_dispositions: ["not-context"]`. No value is excluded by default, and
none of these dispositions closes commitments or asserts Teach supersession.
A local correction cannot exclude a subscribed owner's same-named memory.

All retrieval arms apply these predicates before their bounded candidate pools.
Filtered retrieval refills the page. Receipts echo the applied filters; explicit
exclusions also return `excluded_by_disposition` and
`exclusion_count_basis: "unexcluded-ranked-page"`. That count is the number of
unique owner/scope/memory identities excluded from the otherwise identical,
unexcluded ranked page at the same query, source/time filters, and limit, before
byte truncation. It is **not** a corpus-wide count. No exclusion receipt appears
when exclusions are off. Existing default eligibility and ordering are unchanged.
