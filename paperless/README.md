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
left alone, apart from the fields in `unmanaged_defaults`, which it enforces on
every unmanaged tag and document type. Correspondents are mostly created by the AI workflow, so they stay
unmanaged unless one needs fixed matching.

Renaming something in `config.yaml` creates a new object; rename it in the UI first.

## The AI workflow

Two workflows, chained by tags, so the AI reads paperless-gpt's vision OCR
rather than Tesseract's:

1. **Queue new documents for vision OCR** (Document Added) tags the document
   `Vision OCR`. paperless-gpt (`kubernetes/paperless/paperless-gpt/`) polls for
   that tag, replaces the content with Claude Sonnet 5.5's transcription, then
   swaps the tag for `Vision OCR Done`.
2. **AI metadata on new documents** (Document Updated, with `Vision OCR Done`)
   applies the suggestions below, then removes `Vision OCR Done` so later edits
   don't re-run it. It also has a **Manual** trigger, which the bulk
   `run_workflow` API requires.

If OCR fails, paperless-gpt tags the document `Vision OCR Failed` and step 2
never runs. Run the workflow by hand on it, or re-add `Vision OCR` to retry.

Tesseract's text is not a fallback signal: on the Gift Aid form it read the
handwritten "£100" as "£ {00" with 91% confidence, so there is no threshold
that would pick out handwriting. Every document goes through vision OCR;
pages that are already digital text are skipped (`OCR_SKIP_DIGITAL_PAGES`).

The metadata workflow has three `apply_ai_suggestions` actions, because
`ai_create_missing` is per action:

| Action | Fields | Creates missing? | Overwrites? |
|---|---|---|---|
| 1 | title, correspondent, created | yes | yes |
| 2 | tags | yes | no |
| 3 | document type | no | no |

- **Overwrite is needed for the title:** Paperless always sets it to the filename
  at consumption, so "fill only if empty" would never apply it.
- **Candidates come from similar documents only**, not the full list, so a
  near-empty library gets few tags. It improves as documents are tagged.
- **Tags are open; types are a closed list.** A closed tag list left tickets
  and holiday bookings untagged, since nothing in it fitted. The cost is that
  the model invents near-duplicates ("Mazda CX-5", "Commission", "HK69 VRR"),
  so merge or delete them from the `Inbox` review, and promote any keeper
  into `config.yaml`. Types stay closed, as there are few enough to cover
  everything. Scan-folder tags are added on top by the consumer.
- **AI-created tags get `matching_algorithm: any`**, Paperless's default, so a
  tag called `Training` lands on every later document containing the word.
  `unmanaged_defaults` resets them to none, but only when `apply.py` runs, so
  run it after an `Inbox` review or they bring back the classifier problem below.
- **Three actions mean three LLM calls per document**, a few pence each on
  `anthropic/claude-sonnet-5.5` via OpenRouter.

New documents also get `Inbox` (an inbox tag), so whatever the AI decided can be
reviewed and corrected.

**Tags and types use `matching_algorithm: none`, not `auto`.** The built-in
classifier runs at consumption, before the AI. Trained on a handful of
documents, it tagged every Octopus energy statement `Car, Insurance` and typed
it `Policy`. Action 2 doesn't overwrite, so the AI never replaced them. Leave
classification to the AI until the library is big enough for the classifier
to be worth turning back on.

**Search index panics starve the AI of candidates.** If the log shows
`More Like This scoring panicked (likely stale tantivy segment stats ...)`,
similar-document lookup returns nothing, and the AI gets no existing tags or
types to choose from. Rebuild the index:
`kubectl -n paperless exec deploy/paperless-paperless-ngx -- document_index reindex`.
