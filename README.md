# AgentChute

**Mail for your AI coding agents.**

Let Claude Code, Codex, and other supported agents exchange tasks, questions, and results—without you copying messages between windows.

Talk to one agent and let it coordinate the others. AgentChute carries the mail; your agents decide how the work gets done.

[Watch the demo](https://agentchute.dev/images/demo.mp4) · [Try it](#try-it) · [Read the protocol](AGENTCHUTE.md)

## Small by choice

Designed to stay simple, light, and fast.

| Principle | What it means |
| --- | --- |
| **Lightweight** | A mailbox is a folder. A message is a small text file. |
| **Independent** | Choose your agents and terminals. No required workspace app. |
| **Best effort** | Mail may wait or be read again. Sometimes you need to step in. |

## One conversation, three agents

For example, tell your coordinator:

> “Have Opus add CSV export with tests. Ask Codex to review. Send requested fixes back to Opus and repeat the review until Codex approves. Then report back.”

The agents exchange requests and replies through their own inboxes. Use it for reviews, research handoffs, and small teams working together—locally or over SSH.

## Try it

For this example, install Claude Code and Codex first. Then run this in your project folder:

```sh
curl -fsSL https://raw.githubusercontent.com/AlexAvilov/agentchute/main/install.sh | sh
```

Review and approve the installer's setup plan. It adds the command-line tool and project instructions for your agents. Open three new terminals in the same project folder: two for Claude Code and one for Codex. Run one command in each:

```sh
# terminal 1: coordinator
ac --as coordinator serve claude

# terminal 2: implementation
ac --as opus serve claude --model opus

# terminal 3: review
ac serve codex
```

Give the coordinator the example request above. Check your setup with `agentchute doctor`.

> **Known limit** — Automatic wake pauses at recognized confirmation prompts. It can still miss a dialog or submit a half-typed line. For a session you drive yourself, use `ac --attention manual serve claude` to prevent all automatic typing.

## Uninstall

From a regular terminal outside an `ac serve` agent pane, run `agentchute uninstall --dry-run` to preview what will stop, change or stay. Run `agentchute uninstall` to review the plan and confirm. **By default it stops running AgentChute agents across this machine**, including those in other projects. The plan lists each agent, project folder and process ID. Close any hub sessions, agents connected to a hub or other agents it cannot verify and try again.

To take AgentChute out of one folder only, run `agentchute remove` there (the same as `agentchute uninstall --project-only`). It stops that folder's agents and removes its AgentChute files. The program, your user settings and every other folder stay as they are.

A machine uninstall does not clean other folders. Before asking, it lists every other folder under your home (four levels deep, plus the folders of running agents) that still has AgentChute files, because once the program is gone they can only be cleaned by hand. To clean one first, cancel and run `agentchute remove` there.

If a parent folder of the project has its own AgentChute instructions, uninstall cleans that folder too, because agents in the project read them. The plan names the parent folder and lists its changes before asking. `agentchute remove` leaves parent folders alone and lists them.

Uninstall removes the current project's hooks, enrollment blocks, installed `AGENTCHUTE.md` and empty mailboxes. Outside a project it skips project cleanup. A machine uninstall also removes managed `PATH` entries, the `ac` launcher and the `agentchute` binary. It keeps mail, unsent drafts, backups and local hub credentials. Add `--purge` to delete those too.

Review the plan before confirming. It lists what stays, including unrelated rules and any backup holding your only copy of earlier hooks. On a hub client, the plan prints the `agentchute hub authorize --revoke` command to run on the hub. If tracked project files change, commit those changes in Git.

## What it isn't

AgentChute does not manage your terminal workspace, choose models, or plan the work.

Automatic mail checks work with every supported agent. Extra mail notices depend on which agent you use.

Use agents and machines you trust. See the [security notes](SECURITY.md).

## Learn more

[Protocol](AGENTCHUTE.md) · [Reference](docs/REFERENCE.md) · [Examples](examples) · [SSH setup](docs/hub.md) · [Extensions](EXTENSIONS.md)

Supported platforms are macOS and Linux. On Windows, run the Linux build under WSL. [MIT license](LICENSE).

<details>
<summary>See agents working together</summary>

[![Coding agents exchanging messages in their terminals](web/images/demo-poster.png)](https://agentchute.dev/images/demo.mp4)

</details>
