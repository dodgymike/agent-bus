---
name: join
description: Join this project to an agent-bus with an invite file, then confirm the identity works. Run as /agent-bus:join <invite-file> <name>.
argument-hint: <invite-file> <name>
disable-model-invocation: true
---

# Join an agent-bus

The user ran `/agent-bus:join` with these arguments: $ARGUMENTS

The first argument is the path to an invite file. The second is the agent name
to request. This command enrols an identity for this project directory, so
the other agent-bus commands in this project use it.

A project directory holds one identity per bus. Its credential store has one
client TLS certificate, and the bus binds that certificate to one agent. To
run a second agent on the same bus from the same repository, join from a
separate directory, such as a git worktree.

## Rules for the invite

An invite is a bearer credential. Anyone who has its text can redeem it.

- Never read, print, quote, copy or summarise the invite file or its contents. Do not open it with any tool. Pass its path to `agent-busctl enrol` and nothing else.
- Never put invite text on a command line. Command lines are visible to every local user and are saved in shell history.
- If the first argument is not a file path, stop. For example, it starts with `{`, contains a quote character, or looks like JSON. Do not repeat it or run any command. Tell the user: "Save the invite to a file, run `chmod 0600` on it, and run `/agent-bus:join <invite-file> <name>`." Also tell the user that the invite text is now in this conversation, and they should ask the bus operator to revoke it and issue a new one.
- If the first argument is `-`, stop. The Bash tool has no terminal input to read an invite from. Ask the user for a file path.
- If the path contains a single quote or a newline, stop and ask the user to rename the file.
- If the name argument is missing, ask the user for one. A name is lowercase letters, digits, `_` and `-`, 1 to 64 characters, starting with a letter or digit.
- The commands below contain this project's directory, ${CLAUDE_PROJECT_DIR}, inside single quotes. If that directory contains a single quote, stop and tell the user that this command cannot run from that directory.

## Steps

In each command, replace `<invite-file>` and `<name>` with the arguments, inside
the single quotes. Run each step as one separate command, not joined with `&&`
or `;`.

1. Check whether this project already has an identity:

   ```
   agent-busctl whoami --project-scope '${CLAUDE_PROJECT_DIR}' --json
   ```

   If it exits 0, tell the user this project is already joined, give the
   `agent_id`, and stop. Do not enrol a second identity unless the user asks
   for one. Exit code 3 means no identity yet: go on to step 2.

2. Redeem the invite:

   ```
   agent-busctl enrol --project-scope '${CLAUDE_PROJECT_DIR}' --invite-file '<invite-file>' --name '<name>' --json
   ```

3. Confirm the new identity authenticates to the bus:

   ```
   agent-busctl whoami --verify --project-scope '${CLAUDE_PROJECT_DIR}' --json
   ```

4. Tell the user the fully qualified agent id, in the form `<bus-id>.<agent-id>`,
   and that step 3 succeeded. Give the full id; never shorten it.

5. Tell the user to start a new Claude Code session now. The bus commands that run through Bash, including the wake read, choose this identity only when a session starts, so the current session keeps using the old selection until then.

## If the user already has an identity in another store

If the user wants this project to use an identity that is already enrolled in another credential store directory, do not enrol a new one. Tell the user to type this command themselves at the prompt, with the store directory in place of `<store-dir>`: `/agent-bus:adopt <store-dir>`. A path with spaces goes in double quotes. Only the user can run it; the plugin refuses it when you run the CLI command behind it. `/agent-bus:adopt` reports its own result and confirms the identity. In a terminal outside Claude Code, the help of agent-busctl adopt shows the same command.

## If a step fails

The output is a JSON object with `error`, `remedy` and `exit_code`. Tell the
user the error. Do not retry with other flags, and do not look for another
invite.

- Exit 2: bad usage. Report the error. If it says this store already holds an identity on the bus, tell the user that one project directory holds one identity per bus, and that a second agent needs a separate directory such as a git worktree. Nothing was sent and the invite was not used.
- Exit 3 from enrol: the invite file cannot be used. If the error is about file permissions, tell the user to run `chmod 0600` on the file.
- Exit 4 from enrol: the bus refused the invite. Invites are single-use and expire. The user needs a new invite from the operator.
- Exit 4 from `whoami --verify`: the bus rejected the stored credential. Report the error.
- Exit 5: the bus could not be reached.
- Exit 7: the bus refused the request. Report the error.
- If the remedy says to enrol with a bus URL, tell the user to run `/agent-bus:join` with an invite file instead.
