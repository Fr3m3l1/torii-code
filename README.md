# torii-code

A [Torii](https://github.com/haratosan/torii) extension that edits source files using an LLM. Send a coding task via Telegram — Torii plans the changes, asks for confirmation, then edits files in parallel and sends you progress updates.

## Features

- **Confirmation step** — shows which files will be changed before touching anything
- **Background execution** — returns immediately; Telegram notifications per file
- **Parallel edits** — up to 4 files edited concurrently
- **Smart file filtering** — extracts keywords from your goal to pre-filter large projects before planning

## Modes

**Direct** — edit one file synchronously:
```
code(file="/abs/path/to/file.html", instruction="fix German umlauts")
```

**Project** — two-stage flow across a whole codebase:
```
# Stage 1: get plan (no files touched)
code(project="/abs/path/to/project", goal="fix German umlauts on the Journal page")

# Stage 2: execute after user confirms
code(project="...", goal="...", confirmed=true)
```

## Installation

Build the binary and drop it into your Torii extensions directory:

```bash
go build -o torii-code .
cp torii-code ~/.local/share/torii/extensions/torii-code/
cp manifest.json ~/.local/share/torii/extensions/torii-code/
```

Restart Torii to pick up the new extension.

## Configuration

Add to your `config.yaml` under `extensions.env`:

```yaml
extensions:
  env:
    TORII_OPENROUTER_API_KEY: "your-key"
    TORII_CODE_MODEL: "anthropic/claude-haiku-4"   # cheap + fast; use sonnet for higher quality
    TORII_TELEGRAM_TOKEN: "your-telegram-bot-token"
```

## Environment Variables

| Variable | Required | Description |
|---|---|---|
| `TORII_OPENROUTER_API_KEY` | Yes | OpenRouter API key for LLM calls |
| `TORII_TELEGRAM_TOKEN` | Yes | Telegram bot token (for background progress messages) |
| `TORII_CODE_MODEL` | No | Model to use (default: `anthropic/claude-haiku-4`) |
