# Memory

Koder keeps notes the model carries between chats as markdown files.

## Where memories live

- **Global memory** — `memory/` beside the config file (usually
  `~/.config/koder/memory/`): the user themselves, their machine and setup,
  and how they want the model to work, in every project. It appears in every
  chat, so the memory tool steers the model to project memory for anything
  else: customers, people, purchases, products, research topics and tasks.
- **Project memory** — `memory/projects/<project>-<hash>/` in the state
  directory: one project's private notes. It is kept outside the project so it
  is never committed; team-wide conventions belong in `AGENTS.md` instead.

Each memory is one file, `<name>.md`, with the description in front matter:

```markdown
---
description: User wants terse answers without closing summaries
---
They read the diff themselves. Applies to every reply.
```

Files can be edited by hand. A file without front matter is read as content,
with its first line as the description.

## How the model uses memory

Every chat's instructions include the memory index: each memory's name and
description, per scope. How full each scope is stays out of it, so a memory
added elsewhere changes only its own line; the tool's `list` shows the
counts. The index is read once per
chat, and again after each compaction, and kept in between, so the chat's
instructions do not change and the provider's prompt cache stays valid. It is
kept in the state store, so a restart does not change it either; what
changed while Koder was down reaches the chat as a memory notification.

When memory changes while a chat runs, because another chat used the memory
tool or someone edited a file by hand, the chat is told before its next model
step. A memory notification at the end of the conversation lists the added,
deleted and updated memories (description changes, or "updated the content"
when only the text changed). It is told once, and a chat is not told about
changes it made itself. The server watches the memory folders, so this costs
nothing until something changes; without the watch, memory is re-read before
each model step.

The `memory` tool reads and changes memories:

| action | does |
|---|---|
| `list` | shows the current index, with how full each scope is |
| `get` | reads a memory in full |
| `create` | adds a memory (scope, name, description, content) |
| `update` | replaces a memory's description, content or both |
| `delete` | removes a memory |

`get`, `update` and `delete` find a name in either scope when none is given.

## Limits

Global memory holds at most 40 memories and a project's memory at most 100;
creating more fails until memories are updated or deleted. When global
memory is full, the model is told to save project memory instead and not to
delete global memories to make room unless the user asks. Descriptions are one line under 200 characters, content
under 8 KB. Writes that look like credentials (private keys, tokens,
`password: …`) are refused.

Settings → Memory lists, edits, creates and deletes memories for the current
session's project and globally.
