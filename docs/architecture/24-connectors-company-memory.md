# 24 — Company memory connector

Some companies run a shared, governed memory service for their AI agents.
People and agents propose facts to it, and the service decides which facts it
admits. Mora can connect to such a service when the service offers an agent
MCP API. The connector is optional and off until you configure it.

The connector does two separate things:

- **Pull.** A normal connector sync copies admitted facts into your vault as
  read-only evidence records. Each record keeps its citation and its version
  history. When the service replaces a fact, Mora marks the old version as
  replaced and keeps it.
- **Push.** An explicit owner action, off by default. It sends the authored
  memories from one scope to the service as proposed updates, with a link back
  to each memory. You see a preview and confirm each run. The service decides
  whether to admit each update, send it for review, or hold it.

## What stays in your control

- Mora ships no default endpoint, account, or region. You supply every value.
- The client secret comes from an environment variable when a sync or push
  starts. Mora never writes it to disk or prints it in an error.
- Pull and push reach only the endpoint and token URL that you configured,
  over HTTPS. Push sends authored memory text to a service that your company
  operates, so turn it on only when your company's policy allows it.
- Agents cannot push. Mora's MCP tools have no push tool; push runs only from
  your terminal.
- A partial pull or a partial push exits with an error and says what happened.
  Mora does not report a partial result as a fresh snapshot.

## Implementation reference

The exact package, command, setting, and record names, the pull and push
flows, the error mapping, and the tests are in the
[implementation reference](./reference/company-memory-connector.md).
