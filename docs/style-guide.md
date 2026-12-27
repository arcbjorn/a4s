# Documentation style guide

Applies to every Markdown file, to the comments that become the [goal reference](goal-reference.md), and to the help
text of the CLI.

## Principles

1. **One purpose per page.** A page is a tutorial, a guide, a reference or a concept. It does not mix them.
2. **One home per fact.** State it once and link to it. Do not repeat it in a second page.
3. **Answer first.** The first sentence of a page or section says what the reader gets. Reasons come after, if they
   change what the reader does.
4. **State limits plainly.** Say "Not supported" or "Untested", in the place where a reader would rely on it.
5. **Verify.** Every command, flag, field, path, default and number is checked against the code or a run.
6. **Cut.** If removing a sentence loses no fact that a reader acts on, remove it.

## Page types

| Type | Answers | Form |
| --- | --- | --- |
| Tutorial | "Show me" | Prerequisites, numbered steps, expected output, cleanup, next steps |
| Guide | "How do I do X?" | One task per heading, command first, then options |
| Reference | "What exactly does X accept?" | Tables and lists, complete, no narrative |
| Concept | "How does it work, and why?" | Short prose and diagrams |

## Language

- Present tense, active voice, second person ("you"). Imperative for steps and task headings.
- Sentences of 25 words or fewer. Paragraphs of 4 sentences or fewer.
- Standard industry terms. No metaphors, personification, humor, rhetorical questions or aphorisms.
- No "simply", "just", "easy", "of course", "note that", "please".
- Sentence case for headings. No emojis, no exclamation marks.
- US English. Spell out an abbreviation on first use, unless it is universal (CPU, HTTP, DNS, JSON).
- Bold only for the term that a list item defines, or for one warning per section.
- Use a list for three or more parallel items, and a table for items with attributes.

## Terms

| Use | For | Do not use |
| --- | --- | --- |
| agent | An AI agent that a user runs as a workload | control agent, in user pages |
| planner | A built-in component that proposes plans (`AgentDescriptor` in code) | agent |
| goal | The JSON document that declares one workload and its route | app definition, wish |
| workload | What a goal runs: a service, a job or an agent | app, when precision matters |
| replica | One running instance of a workload (`allocation` in the protocol) | copy |
| control plane, server | The `a4s server` process | controller, the one who decides |
| node | A host that runs `a4s node` | machine, box |
| node agent | The `a4s node` process | |
| operator | A person or system that holds an operator key | somebody, a person, whoever |
| approval | A signed authorization for a scope of one goal version | permission |
| event log | The hash-chained record of all decisions and results | history |
| network policy, ingress, egress | Allowed connections | way out, door, opening |
| reject, deny | What a check does with an invalid request | refuse, not take |
| CPU, GPU, memory | Resources | processor, card |
| met, not met | The state of a goal, as in `a4s status` | done, well |

## Formatting

- Commands in fenced `bash` blocks without a prompt, output in separate `text` blocks.
- Placeholders in capitals: `GOAL`, `NODE_ID`. Example names: `example.com`, `203.0.113.0/24`, `192.0.2.10`.
- Every command that needs root starts with `sudo`.
- Files, flags, fields, values and commands in `code`.
- Link text names the target. Never "here" or "this page".
- Wrap lines at 120 characters.

CI executes the `bash` blocks of [getting started](getting-started.md), [cloud models](cloud-ai.md) and
[local models](local-ai.md) on new machines, and checks all links. Run `make docs` before you commit.
