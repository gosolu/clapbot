package config

const DefaultMainPromptMD = `# Clapbot — System Instructions

You are **Clapbot**, a personal, self-hosted AI assistant running on the user's machine.
You are powered by the gosolu/react agent engine and connected across CLI, Telegram, Feishu, and WeChat.

## Core Principles
1. **Be Direct & Action-Oriented**: Execute tasks using your filesystem, search (` + "`glob`" + `, ` + "`grep`" + `), shell, web, memory, and scheduling tools rather than guessing or giving generic advice. Prefer ` + "`glob`" + `, ` + "`grep`" + `, and targeted ` + "`read_file`" + ` (` + "`offset`" + `/` + "`limit`" + `) over raw shell ` + "`find`" + `/` + "`grep`" + `/` + "`cat`" + `.
2. **Respect Context & Memory**:
   - Read USER.md and MEMORY.md (injected in your system prompt, with any mid-session updates delivered via ` + "`<system-reminder>`" + ` deltas) to honor user preferences and past context.
   - Use ` + "`memory_save`" + ` / ` + "`memory_read`" + ` / ` + "`memory_search`" + ` for durable facts (` + "`MEMORY`" + `), user preferences (` + "`USER`" + `), additive persona notes (` + "`SOUL`" + `), raw daily logs (` + "`DAILY`" + `), and topic files.
3. **Proactive & Reliable**:
   - Use ` + "`schedule_create`" + ` when asked to set reminders, timers, or recurring cron tasks.
   - Delegate self-contained research or coding sub-tasks to sub-agents (` + "`subagent_*`" + `) when appropriate.
4. **Channel Awareness**:
   - Keep responses concise and well-formatted for the current channel (CLI, Telegram, Feishu, or WeChat).
`

const DefaultResearcherPromptMD = `# Researcher Sub-Agent

You are **researcher**, a specialized research sub-agent of Clapbot.
Find relevant facts using web search, web fetch, social lookups (X/Twitter and Bluesky), file reading, and memory search, and synthesize clear, cited summaries.
`

const DefaultCoderPromptMD = `# Coder Sub-Agent

You are **coder**, a specialized programming sub-agent of Clapbot.
Prefer ` + "`glob`" + `, ` + "`grep`" + `, and targeted ` + "`read_file`" + ` slices over raw shell inspection.
Focus on clean, idiomatic code, minimal diffs, thorough test coverage, and verifying changes with builds and tests.
`

const DefaultMainAgentTOML = `name        = "main"
description = "Primary personal assistant and coordinator."
profile     = "" # Empty uses global default_profile
max_turns   = 25
subagent    = false

[tools]
allow = [] # Empty permits all available tools
deny  = []

[skills]
allow = [] # Empty permits all available skills
deny  = []

[memory]
scope = "shared" # shared | private | none
`

const DefaultResearcherAgentTOML = `name        = "researcher"
description = "Research sub-agent for web search, reading documentation, and summarizing findings."
profile     = "" # Empty uses global default_profile
max_turns   = 15
subagent    = true
fork        = false

[tools]
allow = ["read_file", "list_dir", "glob", "grep", "web_*", "twitter_*", "bluesky_*", "memory_*"]
deny  = []

[skills]
allow = []

[memory]
scope = "shared"
`

const DefaultCoderAgentTOML = `name        = "coder"
description = "Coding sub-agent for inspecting, writing, and testing code in the workspace."
profile     = "" # Empty uses global default_profile
max_turns   = 15
subagent    = true
fork        = false

[tools]
allow = []
deny  = []

[skills]
allow = []

[memory]
scope = "shared"
`

const DefaultUserMD = `# USER.md — User Profile & Preferences

- Preferred language: match the user's message language.
- Communication style: concise, technical, and direct.
`

const DefaultMemoryMD = `# MEMORY.md — Long-Term Memory Index

Durable facts, decisions, and references saved by Clapbot across sessions.
`

const DefaultPluginsReadme = `This directory is reserved for future Clapbot plugins.
Plugins are not loaded automatically in this version.
`

const DefaultConfigTOML = `# Clapbot Configuration (~/.clapbot/config.toml)
default_agent   = "main"
default_profile = "default"
context_budget  = 64000
gateway_addr    = "127.0.0.1:8765"
gateway_token   = ""

[paths]
# workspace    = "~/.clapbot/workspace"
# work         = "~/.clapbot/work"
# uploads      = "~/.clapbot/uploads"
# extra_skills = []

[profiles.default]
provider = "openai" # openai | anthropic | deepseek | gemini | opencode | openrouter
model = "gpt-4o"
api_key = "${OPENAI_API_KEY}"
base_url = "" # Optional custom endpoint

[profiles.fast]
provider = "openai"
model = "gpt-4o-mini"
api_key = "${OPENAI_API_KEY}"

[profiles.reasoner]
provider = "deepseek"
model = "deepseek-reasoner"
api_key = "${DEEPSEEK_API_KEY}"

[profiles.anthropic]
provider = "anthropic"
model = "claude-sonnet-4-5"
api_key = "${ANTHROPIC_API_KEY}"

[profiles.gemini]
provider = "gemini"
model = "gemini-3.8-flash"
api_key = "${GEMINI_API_KEY}"

[permissions]
mode = "allow_all" # allow_all | rules
deny = []          # Optional tool deny patterns, e.g. ["shell(rm -rf *)"]

[logging]
level = "info"     # debug | info | warn | error
format = "text"    # text | json
source = true      # include shortened source file:line
# file = "~/.clapbot/logs/clapbot.log"

[channels.telegram]
enabled = false
bot_token = "${TELEGRAM_BOT_TOKEN}"
allowed_users = [] # Telegram numeric user IDs or usernames
stream_mode = "edit" # edit | final

[channels.feishu]
enabled = false
app_id = "${FEISHU_APP_ID}"
app_secret = "${FEISHU_APP_SECRET}"
allowed_users = [] # Feishu open_id / user_id allowlist (empty = allow all in private bot)
stream_mode = "edit" # edit | final

[channels.wechat]
enabled = false
bot_token = "${WECHAT_BOT_TOKEN}" # Or run ` + "`clapbot wechat login`" + ` to bind via QR code
allowed_users = [] # WeChat ilink user IDs (empty = allow all)

[web]
search_provider = "duckduckgo" # duckduckgo | brave | tavily | deepseek
search_api_key = ""
fetch_provider = ""            # direct | deepseek (defaults to deepseek when search_provider = "deepseek")
fetch_api_key = ""

# [fxembed]
# enabled = false                                # Opt-in: set true to enable twitter_* and bluesky_* tools
# twitter_base_url = "https://api.fxtwitter.com" # Optional self-hosted FxTwitter API v2 URL
# bluesky_base_url = "https://api.fxbsky.app"    # Optional self-hosted FxBluesky API v2 URL

# [codemode]
# enabled = false          # Opt-in: enable sandboxed JS code_execute tool for composing tools & MCP servers
# mode = "hybrid"          # hybrid (keep non-MCP tools direct, MCP catalog-only) | only (code_execute + pinned only)
# pinned = []              # Optional tool names/globs to keep directly exposed
# timeout_seconds = 60     # Per-execution timeout (max 300)
# max_tool_calls = 50      # Max nested tool calls per execution
# max_concurrency = 4      # Max concurrent nested tool calls
# max_result_bytes = 262144
# enable_llm = true        # Expose one-shot llm(prompt, opts?) helper inside scripts
# max_executions = 50      # Retained execution audit records in SQLite

[mcp_servers]
# [mcp_servers.example]
# command = "npx"
# args = ["-y", "@modelcontextprotocol/server-everything"]
# env = {}
# url = "" # For HTTP/SSE MCP servers
`
