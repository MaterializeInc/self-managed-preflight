---
name: materialize-preflight
description: Check whether an environment is ready for a self-managed Materialize install, and explain or fix what the preflight report finds. Use when someone wants to run the preflight or readiness checker, collect its inputs, or understand its report.
---

# Materialize preflight

First read the guide. It has the rules, the steps and the report format, and it
is the only source for them:

- `AGENTS.md` at the root of this repository, or
- `docker run --rm IMAGE guide`, if you only have the checker's image.

If you can get neither, say so and stop. Do not work from memory.

Then take the person through these steps, using the guide for each one:

1. **Collect** the inputs and answers with them. Leave blank what they don't know.
2. **Prepare** the credentials. They create the files or the Secret, not you.
3. **Check** the configuration file with `check-config`.
4. **Ask** for approval, then **run**.
5. **Explain** the verdict from `report.json`: the blockers, grouped by cause,
   with measured values, limits and fixes.
6. **Fix** one cause at a time, with approval for each change, and run again.

Always, whatever you are asked:

- Never loosen a limit, turn off a check or accept a warning to get a pass.
- Never ask for credentials in chat, read them or repeat them.
- Never change the cluster or start load tests without a clear yes.
- Never call an environment ready unless the report says `READY`.
