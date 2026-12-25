# This is an unofficial, personal project, not affiliated with or endorsed by Proton. 

# lumo-code-for-all

This tool allows you to use lumo-code or other coding agents with Proton Lumo without having the "Ultra" plan.
Automatically starts the tool when you enter your coding agent in terminal.
This also allows you to use your usage limits instead of your API balance

This also created a OpenAI-compatible gateway for Proton Lumo

DISCLAIMER: You still need a paid subscription plan to use this tool.

## Advantages
The advantages over the other lumo API wrappers is that
1. This uses the official proton sign in page.
2. Uses your usage limit instead of API credits.
3. Works on any harness.
4. Is fully encrypted (on any harness).
5. Can automatically start when you start your harness through terminal.

## Install

Linux (most distros):

Make sure you have the needed dependencies: **git**, **go**

Then run:
```
curl -fsSL https://github.com/nik0olas/lumo-code-for-all/raw/main/install.sh | sh
```

## Sign in

```sh
./lumo-code-for-all login                 # opens your browser, waits for you, saves the session
./lumo-code-for-all login --no-browser    # just prints the URL (good for SSH/headless)
```

Session gets saved to `~/.config/lumo-code-for-all/credentials.json`
(change it with `--credentials` or `LUMO_OPENAI_CREDENTIALS`). Tokens
refresh on their own, so you only need to `login` again when the refresh
token dies.

```sh
export LUMO_TOKEN='<cookie value>'
export LUMO_UID='<part after AUTH- in the cookie name>'
```

## Serve

```sh
./lumo-code-for-all serve
# Point any OpenAI client at http://127.0.0.1:11434/v1
# Any API key works, or lock it down:
./lumo-code-for-all serve --api-key my-local-secret
```

Flags:

| Flag | Default | What it does |
|---|---|---|
| `--listen` | `127.0.0.1:11434` | bind address |
| `--base-url` | `https://lumo.proton.me/api/ai/v1` | Lumo chat endpoint root |
| `--api-url` | derived | Proton auth API root (base URL minus `/ai/v1`) |
| `--client-type` | `lumo_desktop` | `lumo.client_type` sent upstream |
| `--api-key` | *(none)* | make local clients send this Bearer |
| `--credentials` | platform config dir | where the session file lives |

`login` also takes `--client-id` (default `linux-lumo`),
`--app-version` (default `0.5.12`, matches lumo-code), `--api-url` and
`--timeout`.

## What works

- Streaming (`stream: true`) and regular non-streaming responses.
- Tool calls: OpenAI `tool_calls` deltas pass through both ways.
- Reasoning: Lumo's `reasoning_content` / `target:"reasoning"` deltas come
  through as OpenAI-style `reasoning_content`. Reasoning effort gets mapped:
  `low|medium→medium`, `high→high`, `xhigh|max→max`, `none|off|minimal→none`.
- `GET /v1/models` proxies Lumo's list, falls back to a hardcoded one
  (`lumo-lite`, `lumo-max`, `apertus-15`) if upstream is unreachable.
- Tokens refresh automatically on 401
- Errors come back as normal

## Encryption (U2L)

Everything going in and out is end-to-end encrypted, same as lumo-code.
You can read about how U2L works here: https://proton.me/blog/lumo-security-model#user-to-lumo
