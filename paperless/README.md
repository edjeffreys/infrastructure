# Paperless config

Paperless's tags, document types, correspondents and workflows, managed from git.
The deployment itself is `kubernetes/paperless/`; this directory is the data
inside the app, which no manifest can express. Like `homeassistant/`, Flux never
sees it.

```
config.yaml   desired tags, document types, correspondents, workflows
apply.py      makes Paperless match config.yaml, over the REST API
```

## Running

```bash
export PAPERLESS_TOKEN=$(op read "op://Secrets/Paperless API token/credential")
paperless/apply.py            # dry run: prints what would change
paperless/apply.py --apply    # writes it
```

The token belongs to the Paperless admin user (profile menu → API token). It is
kept in its own 1Password item, **not** on the `paperless` item. Every field on
that item is injected into the pod as an environment variable.

## Ownership

`apply.py` matches by **name** and only compares the fields `config.yaml` sets.
It never deletes: anything not in `config.yaml` is reported as `unmanaged` and
left alone. Correspondents are mostly created by the AI workflow, so they stay
unmanaged unless one needs fixed matching.

Renaming something in `config.yaml` creates a new object; rename it in the UI first.

## The AI workflow

`AI metadata on new documents` runs on **Document Added** (AI suggestions need
the OCR'd text, so Consumption Started is refused). It has two
`apply_ai_suggestions` actions, because `ai_create_missing` is per action:

| Action | Fields | Creates missing? | Overwrites? |
|---|---|---|---|
| 1 | title, correspondent, created | yes | yes |
| 2 | tags, document type | no | no |

- **Overwrite is needed for the title:** Paperless always sets it to the filename
  at consumption, so "fill only if empty" would never apply it.
- **Tags and types are a closed list.** Left to create them, the model invents a
  new tag per document ("Mazda CX-5", "Commission"). It may only choose from
  `config.yaml`. Scan-folder tags are added on top by the consumer.
- **Two actions mean two LLM calls per document**, a few pence each on
  `anthropic/claude-opus-5.5` via OpenRouter.

New documents also get `inbox` (an inbox tag), so whatever the AI decided can be
reviewed and corrected. Corrections train the built-in classifier, which is
what `matching_algorithm: auto` uses.
