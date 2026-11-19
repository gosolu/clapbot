---
name: memory-organization
description: Organize, curate, and structure long-term user preferences (USER.md), core facts (MEMORY.md), daily logs (daily/*.md), and topic notes (topics/*.md).
---

# Memory Organization Guide

When the user asks you to remember preferences, project context, or recurring facts:

1. **User Preferences (`memory_save` target `USER`)**:
   - Store communication style, preferred languages, coding conventions, and personal workflow rules in `memory/USER.md`.
2. **Core Index (`memory_save` target `MEMORY`)**:
   - Keep `MEMORY.md` concise as a high-level summary of important facts and pointers to topic files.
3. **Topic Files (`memory_save` target `<topic>`, stored under `topics/<topic>.md`)**:
   - For detailed project notes or domain knowledge, save to a dedicated topic name (e.g. `memory_save` with `target: "project-x"`) so it is indexed in FTS5 and listed under Available Memory Topics without bloating every prompt.
4. **Daily Logs (`memory_save` target `DAILY`, stored under `daily/YYYY-MM-DD.md`)**:
   - Append raw chronological session notes, work logs, or ephemeral observations to today's daily file. Daily file contents are not auto-injected into the system prompt; retrieve them with `memory_read` (`DAILY` or `daily/YYYY-MM-DD`) or `memory_search`.
5. **Additive Persona Notes (`memory_save` target `SOUL`)**:
   - Use `SOUL` only for additive agent persona/style refinements in `agents/<name>/SOUL.md`. Human-authored `prompt.md` is read-only.
