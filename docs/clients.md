# Set up a client

[Claude Code](#claude-code) · [Codex](#codex) · [Pi](#pi) · [Other clients](#other-clients)

Add Weir as an MCP server and disable the client’s built-in shell so the agent
uses Weir for commands.

Weir runs a command in the directory the client starts it in unless the call
gives `cwd`. Pass any [flags](configuration.md#flags) after `weir` in the commands below.

## Claude Code

Add the server. `--scope user` makes it available in every project; leave it out
to add weir to the current project only.

```
claude mcp add --scope user weir -- weir
```

Then deny the tools that run shell commands. `Monitor` runs one too, so deny it
along with `Bash`. Put this in `~/.claude/settings.json` for every project, or in
`.claude/settings.json` for one:

```json
{
  "permissions": {
    "deny": ["Bash", "Monitor"]
  }
}
```

To try weir for a single session without changing settings, run
`claude --disallowedTools "Bash Monitor"`. `claude mcp list` shows whether weir
is connected.

## Codex

Add the server:

```
codex mcp add weir -- weir
```

Then turn off Codex's shell tool in `~/.codex/config.toml`. This removes
`exec_command` and `write_stdin` from what the model can call:

```toml
[features]
shell_tool = false
```

To try it for a single session, run `codex --disable shell_tool`.
`codex mcp list` shows the server.

## Pi

Add Weir as a user-level MCP server and expose its tools directly. Pi's default
MCP exposure is `codemode`, which keeps tools out of the model's direct tool
list, so use `--exposure direct` for the same behavior as Claude Code and Codex:

```
pi mcp add weir --exposure direct -- weir
pi mcp list
```

Pi enables `read`, `bash`, `edit`, and `write` by default. Remove its shell and
keep the file tools plus every Weir tool for one session with:

```
pi --tools read,edit,write,'mcp__weir__*'
```

To make that selection persistent, put this in `~/.pi/agent/settings.json`:

```json
{
  "defaultTools": ["read", "edit", "write", "mcp__weir__*"]
}
```

Use `.pi/mcp.json` and `.pi/settings.json` instead when the setup belongs to one
trusted project. `pi mcp list` validates the connection, and `/mcp` lets you
inspect or reconnect it in an interactive session. Pi sends standard MCP
`initialize` metadata, so Weir records `client` and `client_version` for Pi in
metrics just as it does for Claude Code and Codex. Pi transcripts live under
`~/.pi/agent/sessions`; the `report` tool reads them when they are present.

## Other clients

Most other MCP clients take a JSON entry like this one. Check where your client
keeps it, and how it turns off its built-in terminal or shell tool:

```json
{
  "mcpServers": {
    "weir": {
      "command": "weir",
      "args": []
    }
  }
}
```


When weir starts it writes one line to stderr saying which mode it is in, for
example `[weir] ready (any command except shells, ...)`. Most clients put that
line in their MCP server log.
