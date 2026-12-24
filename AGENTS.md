# AGENTS.md — Clapbot Developer & Agent Guide

`clapbot` is a self-hosted, single-binary personal AI assistant and multi-channel agent gateway written in Go (`CGO_ENABLED=0`), built on top of [`github.com/gosolu/react`](https://github.com/gosolu/react).

---

## 1. Build, Test & Run Commands

```bash
# Build pure-Go binary (must always compile with CGO_ENABLED=0)
CGO_ENABLED=0 go build -o clapbot ./cmd/clapbot

# Run all unit and integration tests
CGO_ENABLED=0 go test -v ./...

# Run tests for a specific package
CGO_ENABLED=0 go test -v ./internal/runtime/...

# Run interactive onboarding wizard
./clapbot onboard

# Start interactive CLI REPL (attaches to local Gateway if running, or runs in-process)
./clapbot chat

# Run a single prompt non-interactively
./clapbot run -m "Hello!"

# Start the local Gateway (HTTP/WS) + Scheduler + Telegram & Feishu channels
./clapbot serve

# Alternatively via Makefile:
make build          # Build pure-Go binary with CGO_ENABLED=0
make test           # Run all unit and integration tests
make test-cover     # Run tests with coverage summary
make verify         # Run fmt-check, vet, and tests
```

---

## 2. Core Architectural Rules & Constraints

1. **Pure Go (`CGO_ENABLED=0`)**:
   - Every dependency and feature MUST compile and pass tests with `CGO_ENABLED=0`.
   - SQLite uses `modernc.org/sqlite` (pure Go). Never introduce CGO-based SQLite (`mattn/go-sqlite3`) or C bindings.
2. **Strict Boundary with `github.com/gosolu/react`**:
   - `gosolu/react` is the zero-dependency ReAct core (`Agent`, `Provider`, `Tool`, `Skill`, `Store`, `Hooks`, `Plugin`, `ContextSummarizer`, `PermissionPolicy`).
   - Do not duplicate the ReAct loop, tool executor, or skill parser inside `clapbot`. Instead, extend the agent through `react`'s exported interfaces:
     - Session persistence via `react.Store` (`internal/store/sqlite.go`)
     - Multi-profile model routing via `react.Provider` (`internal/provider/router.go`)
     - External tool ecosystems (MCP) via `react.Plugin` and `react.NewRawTool` (`internal/mcp/plugin.go`)
     - Dynamic system prompt composition (`agents/<name>/prompt.md`, `agents/<name>/SOUL.md`, `memory/USER.md`, `memory/MEMORY.md`, `<workspace>/CLAPBOT.md` or `AGENTS.md`) via `react.Hooks.BeforeModel` (`internal/runtime/engine.go`)
     - Per-session filesystem/shell workspace scoping via `react.WithRunTools(...)` (`internal/runtime/engine.go`)
3. **RunContext Propagation**:
   - Channel-aware tools (`schedule_create`, `channel_send_message`, `channel_send_file`) read the active session's metadata from `react.RunContextFrom(ctx)` using keys defined in `internal/tools/cron`:
     - `cron.ContextKeyWorkspace` (`"clapbot.workspace"`)
     - `cron.ContextKeyChannel` (`"clapbot.channel"`)
     - `cron.ContextKeyChatID` (`"clapbot.chat_id"`)
   - Worker tools in super-agent mode (`worker_report`, `worker_reply`, `worker_handback`, `worker_subscribe_context`) read ticket context securely from `react.RunContextFrom(ctx)` using:
     - `executor.ContextKeyTicketID` (`"superagent.ticket_id"`)
     - `executor.ContextKeyAssignmentID` (`"superagent.assignment_id"`)

---

## Home Layout (`~/.clapbot` / `$CLAPBOT_HOME`)

```text
~/.clapbot/
├── config.toml                     # global: default_agent, default_profile, [paths], [profiles], [permissions], [logging], [channels], [web], [codemode], [mcp_servers], [superagent]
├── agents/
│   └── <name>/
│       ├── agent.toml              # profile, subagent flag, max_turns, [tools]/[skills] allow/deny, [permissions], [memory] scope
│       ├── prompt.md               # human-authored system prompt (read-only to tools)
│       ├── SOUL.md                 # optional additive persona layer (editable via memory_save target=SOUL)
│       └── memory/                 # used when [memory] scope = "private"
├── skills/                         # user-installed SKILL.md skills
├── plugins/                        # reserved directory (not loaded yet)
├── memory/                         # shared memory (USER.md, MEMORY.md, topics/*.md, daily/YYYY-MM-DD.md)
├── state/
│   └── clapbot.db                  # SQLite: sessions, channel_bindings, schedules, superagent state, FTS5 index
├── workspace/                      # default agent workspace (overridable via [paths].workspace)
├── work/                           # superagent per-ticket worktrees (overridable via [paths].work)
├── uploads/                        # inbound channel attachments (overridable via [paths].uploads)
└── logs/
    └── clapbot.log
```

---

## 3. Repository Structure

```text
clapbot/
├── cmd/clapbot/main.go               # CLI entrypoint & subcommands (chat, run, serve, onboard, status, service)
├── internal/
│   ├── codemode/
│   │   ├── catalog.go                # Deterministic tool catalog, field-weighted BM25 search, TypeScript signature generator
│   │   ├── sandbox.go                # Pure-Go dop251/goja sandbox (async/await, Promise.all, stash, step/run, llm helper)
│   │   ├── runtime.go                # Execution audit log, snippet promotion, session stash coordinator
│   │   ├── tool.go                   # code_execute react.Tool with KV-cache-stable namespace summary
│   │   └── store.go                  # Store interface & in-memory fallback
│   ├── config/
│   │   ├── config.go                 # ~/.clapbot/config.toml schema, loader, saver & ${ENV} expansion
│   │   ├── layout.go                 # Layout path resolver and legacy v1 layout detector
│   │   └── defaults.go               # Default agent specs, prompts, memory files, and config.toml templates
│   ├── agents/
│   │   └── spec.go                   # Folder-based agent spec loader & validator (agents/<name>/agent.toml + prompt.md)
│   ├── provider/
│   │   └── router.go                 # Multi-profile react.Provider wrapper (openai, anthropic, deepseek, gemini, opencode, openrouter, mock) & native KV cache controls
│   ├── store/
│   │   ├── sqlite.go                 # SQLite react.Store + sessions, channel_bindings, and schedules tables
│   │   └── fts.go                    # SQLite FTS5 & fallback search across memory entries and session history
│   ├── memory/
│   │   ├── manager.go                # Scoped memory manager (prompt.md, SOUL.md, USER.md, MEMORY.md, topics/, daily/) & FTS5 sync
│   │   └── tools.go                  # react.Tool: memory_read, memory_save, memory_search
│   ├── runtime/
│   │   ├── engine.go                 # Central Engine wrapping react.Agent, sub-agents (AsTool / opt-in AsForkTool), hooks & resilience
│   │   ├── compaction.go             # Two-tier calibrated context manager (react.ToolResultPruner + prefix-reusing CacheAwareContextManager)
│   │   ├── resilience.go             # gosolu/react v0.2.3 resilience options (overflow recovery, loop detector, length continuation, budgets)
│   │   ├── modes.go                  # Deterministic Plan Mode policy/helpers and forked sub-agent prefix propagation
│   │   ├── hooks.go                  # Deterministic user shell command hooks ([hooks]: before_prompt, pre_tool, post_tool, on_run_end)
│   │   ├── commands.go               # Unified slash commands (/new, /reset, /sessions, /plan, /policy, /tickets, /attention, etc.)
│   │   └── bus.go                    # Channel registry, proactive message/file sender, and live TurnEvent pub/sub
│   ├── superagent/                   # Pure-domain proactive super-agent core (dsh-superagent-prototype)
│   │   ├── model.go                  # Trigger, Thread, Eval, Decision, Mandate, Ticket, Assignment, Report, Effect
│   │   ├── policy.go                 # Admission gating matrix, bots, rules, version hash, accept mode (off|observe|auto)
│   │   ├── ports.go                  # Repositories, Tx, SourceScope, Assessor, Executor, Outbox interfaces
│   │   ├── engine.go                 # Role interfaces (EngineForSources, ForMainSession, ForExecutor, ForPeople)
│   │   ├── intake.go                 # Trigger ingestion, deduplication, subscription fan-out, eval queueing
│   │   ├── evals.go                  # Candidate assessment, deadlines, timeouts, policy invalidation
│   │   ├── tickets.go                # Ticket creation, stopping, revalidation, mandate checks, resume
│   │   ├── assignments.go            # Worker session binding, input delivery, turn tracking, structured reports
│   │   ├── stage.go                  # Precedence stage computation (person/*, working/*, idle) & attention views
│   │   ├── outbox.go                 # Transactional Outbox with lane-ordered delivery
│   │   ├── effects.go                # Stored-effect runner with exponential backoff & retry
│   │   ├── passes.go                 # 2s background tick loop for due effects and eval timeouts
│   │   ├── executor/                 # Worker session runner, concurrency slots (+1 priority), worker tools
│   │   └── orchestrator/             # Main routing session (Assessor), candidate cards, routing tools
│   ├── tools/
│   │   ├── builtin/builtin.go        # Filesystem (read_file with ranges/spill access, write_file, edit_file with replace_all, list_dir) & hardened shell
│   │   ├── builtin/search.go         # Pure-Go ReadOnly workspace search tools (glob with **, grep with regex/literal/context)
│   │   ├── web/web.go                # web_fetch (HTML-to-Markdown, DeepSeek) & web_search (DuckDuckGo, Brave, Tavily, DeepSeek)
│   │   ├── fxembed/                  # FxEmbed API v2 ReadOnly tools (twitter_* and bluesky_* search, status, profile, timeline, trends)
│   │   ├── cron/scheduler.go         # Persistent cron & one-shot timer scheduler + schedule_* tools
│   │   └── channel/channel.go        # channel_send_message & channel_send_file tools
│   ├── mcp/
│   │   ├── client.go                 # JSON-RPC 2.0 MCP client (stdio & HTTP transports)
│   │   └── plugin.go                 # Bridges MCP servers into react.Agent as a react.Plugin
│   ├── channels/
│   │   ├── channel.go                # Shared channel turn executor, 1.1s rate-limited live message editor, text chunker
│   │   ├── telegram/telegram.go      # Telegram Bot adapter (HTTP long-polling, allowlist, superagent triggers)
│   │   ├── feishu/feishu.go          # Feishu/Lark adapter (WebSocket long-connection, pure-Go pbbp2 protobuf codec)
│   │   └── github/github.go          # GitHub watcher adapter (pure-Go REST/httpr polling, issue/PR comment & close events)
│   ├── gateway/
│   │   ├── server.go                 # Local HTTP + WebSocket server (/health, /api/sessions, /api/profiles, /ws)
│   │   └── client.go                 # Gateway client used by `clapbot chat` to attach to a running daemon
│   ├── cli/
│   │   ├── repl.go                   # Native-scrollback terminal REPL with live streaming & Gateway attach
│   │   ├── onboard.go                # Interactive `charmbracelet/huh` setup wizard (`clapbot onboard`)
│   │   └── picker.go                 # Interactive `huh` pickers for `/sessions` and `/model`
│   └── service/
│       └── service.go                # macOS launchd plist & Linux systemd user unit installer/controller
└── skills/builtin/                   # Embedded default SKILL.md skills (skill-creator, memory-organization)
```

---

## 4. Extension Guidelines

- **Adding a Built-in Tool**:
  - Define typed input structs with `json` and `desc` tags and construct the tool with `react.NewTool(name, description, handler, opts...)`.
  - Mark read-only tools with `react.ReadOnly()`.
  - Register the tool in `runtime.NewEngine` (`internal/runtime/engine.go`).
- **Adding a Chat Channel**:
  - Implement `runtime.ChannelAdapter` (`Name`, `Start`, `Stop`, `SendText`, `SendFile`) and `channels.MessageTransport` (`SendInitial`, `EditMessage`, `SendChunk`, `SendTyping`).
  - Use `channels.IsAllowedUser` to enforce sender allowlists and `channels.ExecuteChannelTurn` to get slash commands, rate-limited live message editing, and message chunking automatically.
  - Register the channel in `runServe` (`cmd/clapbot/main.go`).
- **Adding a Bundled Skill**:
  - Create `skills/builtin/<skill-name>/SKILL.md` with valid `name` (matching the directory name) and `description` YAML frontmatter. It is embedded automatically via `//go:embed *` in `skills/builtin/skills.go`.
- **Adding an Agent**:
  - Create `~/.clapbot/agents/<name>/agent.toml` (`name` matching the directory name, `subagent = true` to expose as `subagent_<name>`, optional `fork = true` to inherit the parent's warm KV prefix via `AsForkTool`, `[tools]` / `[skills]` filters, `[memory] scope`) and `prompt.md`. Set `default_agent = "<name>"` in `config.toml` to switch the primary assistant.
