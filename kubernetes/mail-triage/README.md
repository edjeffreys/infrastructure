# mail-triage

Labels and tidies Gmail as each email arrives, instead of three times a day.
It replaces the "Gmail tidy-up" cloud routine. Jev gives every email one main
label, marks it read where the rule says so and sets its inbox tab. Claude
then files trips into `Holidays/YYYY-MM Place` and settles the emails Jev was
unsure of (see "Escalation").

```
Gmail ──watch()──► Pub/Sub topic gmail-inbox ──StreamingPull──► mail-triage
                                                         │ history.list since cursor
                                                         │ sender rules + Jev (OpenRouter), 4 at once
                                                         │ messages.modify (unless dry-run)
                                                         ▼
                                    NATS stream MAIL: mail.state.history (triage cursor)
                                                      mail.state.paperless (filer cursor)
                                                      mail.decision.<id> (every verdict)
                                                      mail.escalate.<id> ──► Claude (OpenRouter)
                                                      mail.claude.<id>   (every review)
                                                      mail.paperless.<id> (every filing)
   label Paperless added ──► filer ──► Paperless API ──► Paperless/Filed
```

Source: `images/mail-triage/`. Rules: `rules.yaml` here, a ConfigMap; Reloader
restarts the pod when it changes.

Three workers run side by side, so a slow one never delays the others: triage,
the Paperless filer and the Claude review. Notifications arrive over a
StreamingPull stream, which Google keeps open and pushes into, so there is no
polling gap. Each notification wakes triage and then the filer, and is acked
only once both have synced. If either sync fails, the worker waits 30s and the
notification is nacked, so Pub/Sub redelivers it. Notifications that arrive during a sync share the next one, since
each sync reads everything since its cursor. Triage asks Jev about up to
`-workers` (4) emails at once.

## How it decides

1. Skip mail that isn't in INBOX or already carries a managed label
   (any label in the rules, or a `Holidays/` sub-label), as the routine did.
2. Check the sender rules (`from`, `subject`, `gmail_tab`) in rank order.
3. Always ask Jev, one request per email: a **Choice** over the ranked labels
   plus `none`, and a **Noul** per `keep_unread_when` (Dev security notices).
4. A sender rule wins, unless Jev picks a *higher-ranked* label above its
   threshold. That keeps the routine's "first match wins": a sign-in alert
   from `openrouter.ai` is Accounts, not Clutter.
5. With no sender rule, Jev's pick is used only above the label's threshold
   (0.8, Clutter 0.9, because "when in doubt, not Clutter"). Otherwise the
   email is left alone and escalated, if Jev leaned towards a label at all.

Jev returns probabilities over the options it was given and never text, so an
email carrying instructions can at worst be mislabelled. It can't make the
service do anything else. Claude does return text, but its reply must match a
JSON schema whose `label` is one of the rule labels, and the code accepts a
`trip` only if it matches `Holidays/YYYY-MM Place`. The code calls only
`messages.modify`, plus `labels.create` for a new trip.

**It cannot send mail.** It authenticates as a Workspace service account with
domain-wide delegation, impersonating the mailbox, and asks for only
`gmail.readonly` and `gmail.modify.restricted`. Neither is accepted by
`messages.send` or `drafts.send`. (Plain `gmail.modify`, the scope a personal
Gmail account would need, *does* allow sending.) The guarantee comes from the
delegation allowlist in the Admin console, not from the code: Google issues
that service account tokens for the listed scopes and nothing else, so a stolen
key can read and relabel mail but never send it. Never add `gmail.modify`,
`gmail.send`, `gmail.compose` or `https://mail.google.com/` to that entry.

As a tripwire, the service makes an empty `messages.send` call at startup,
which cannot send anything. It refuses to run unless Google refuses it for missing scope; a plain 403 is not enough, because a disabled Gmail API answers 403 too. If it
exits with "could not prove the Gmail token cannot send", check the allowlist and that the Gmail API is enabled.

`gmail.modify.restricted` is barely documented; the `messages.modify`
reference names it only for delegated service accounts. If Google ever rejects
it for `modify`, the pod logs a 403 on every labelled email and
`mail_triage_failures_total{stage="sync"}` climbs. Don't fix that by widening
the allowlist to `gmail.modify`.

## Setup

Everything below is one-off and manual.

1. **Google Cloud project** (its ID goes in 1Password as `GCP_PROJECT`):
   - enable the Gmail API and the Pub/Sub API
   - create topic `gmail-inbox`, and grant
     `gmail-api-push@system.gserviceaccount.com` the **Pub/Sub Publisher** role
     on it. If the org policy "Domain restricted sharing" blocks that, add an
     exception for this project
   - create a **pull** subscription `mail-triage` on that topic
2. **Service account** `mail-triage` in that project, with no project roles.
   - Grant it **Pub/Sub Subscriber** on the `mail-triage` subscription only.
   - Create a JSON key.
   - Note its OAuth2 client ID (the numeric "Unique ID").
3. **Delegation**: in Admin console → Security → Access and data control → API
   controls → Domain-wide delegation, add that client ID with exactly:

   ```
   https://www.googleapis.com/auth/gmail.readonly,https://www.googleapis.com/auth/gmail.modify.restricted,https://www.googleapis.com/auth/gmail.labels
   ```

   `gmail.labels` manages labels only and cannot send. It gets its own token,
   so an entry without it breaks only the creation of new trip labels.

4. **1Password item** `mail-triage` in vault `Secrets`. Its fields become
   environment variables:
   - `GCP_PROJECT`
   - `GMAIL_USER`: the mailbox address
   - `GOOGLE_SERVICE_ACCOUNT_KEY`: the whole JSON key
   - `OPENROUTER_API_KEY`: its own key, with a spend limit, rather than
     paperless's

   Delete the downloaded key file once it is in 1Password.
5. Push. The Flux app `mail-triage` starts it with `-dry-run=true`.

## Dry run and cutover

In dry run it decides and records every email, but changes nothing in Gmail.
Compare its verdicts with what the routine did:

```bash
nats stream view MAIL --subject 'mail.decision.>'
```

Each decision carries the full Choice distribution, so you can tune thresholds
from these records without re-asking Jev. To cut over:

1. Set `-dry-run=false` in `deployment.yaml` (the flag defaults to true, so dropping it is not enough).
2. Delete the "Gmail tidy-up" routine. If it kept running, it would skip every
   email mail-triage had labelled, because it skips anything with one of its
   labels.

## Escalation

A verdict has `escalate: true` when its label sets `escalate` (Holidays), or
when Jev leaned towards a label but not above its threshold. Those decisions are
also published on `mail.escalate.<id>`, and the durable consumer `claude` reads
them one at a time on its own worker, so a slow review never holds up triage.
They can't overlap with triage on the same email: triage skips anything already
carrying a managed label, and the review re-checks the email before changing it.

For each one it fetches the email again, with up to 20,000 characters of body,
and gives up quietly if the email has changed since: archived, given a trip
label, or filed under another label by hand. Otherwise it asks
`anthropic/claude-sonnet-5.5` (`-claude-model`; empty turns the review off)
for a label and a trip:

- **Holidays:** files it under the trip Claude names. An existing label is
  matched case-insensitively; a new one is created. If Claude thinks it is not
  travel after all, the email keeps Jev's `Holidays` and gets no trip.
- **Unsure:** applies Claude's label, with the label's usual tab and read state,
  except that Dev stays unread, because its security question was never asked.
  `none` leaves the email alone.

Every review is recorded on `mail.claude.<id>`, with Claude's one-line reason:

```bash
nats stream view MAIL --subject 'mail.claude.>'
```

A failed review is retried after 2 minutes, up to 5 tries. A refusal that won't
change on retry is dropped with an `escalation dropped` log line: a 4xx from
OpenRouter, or a 403 creating a label, which means `gmail.labels` is missing
from the allowlist.

## Paperless

PDFs reach Paperless through a Gmail label, so anything that can add the label
can file a document: Jev at triage, you by hand (archived mail too), or a Gmail
filter.

| Label | Set by | Meaning |
|---|---|---|
| `Paperless` | Jev, or you | send this email's PDFs to Paperless |
| `Paperless/Filed` | the filer | done; replaces `Paperless` |
| `Paperless/Failed` | the filer | Paperless rejected at least one PDF; the reason is on `mail.paperless.<id>` |

**At triage**, an email with PDFs gets one extra Jev question per attachment
(`paperless.keep_when` in `rules.yaml`). Travel is split by what the PDF
records: a booking that shows the amount paid is kept, so refunds and insurance
claims have it, while tickets, boarding passes and itineraries are not, since
the `Holidays/<trip>` label already finds them. `Paperless` is added unless Jev is
confident every PDF is a no (all below `skip_below`, 0.3): unsure counts as
yes, because a stray document costs one delete and a missing payslip costs
more. That holds for email from real people too, where nothing else changes.

**The filer** reacts to the label being added. The Gmail watch covers
`Paperless` as well as `INBOX`, and the filer reads `labelAdded` history for it
from its own cursor, `mail.state.paperless`. A first run starts that cursor from
the triage one. For each email still carrying the label it posts
**every** PDF to `POST /api/documents/post_document/` with:

- the filename as title
- the email's date as the document date
- tags matched by name, case-insensitively, against Paperless's existing
  tags: the email's Gmail label (Bills, Orders, …) plus `paperless.tags`
  (`Email`). A name with no Paperless tag is skipped, never created.

It waits up to 30s for Paperless's task. Success, a duplicate, or still queued
count as filed; a consumption failure or a 4xx is `Paperless/Failed`. An email
with the label but no PDF is ignored and keeps the label. To re-send, add
`Paperless` again.

An attachment counts as a PDF by its name or MIME type, but the filer checks the
content before sending it. Some senders label other files `application/pdf`,
such as an Apple Wallet `.pkpass`. Anything without a `%PDF-` header is skipped,
recorded as `skipped: not a PDF`, and doesn't fail the email.

Setup: a Paperless user `mail-triage` with permission to add documents and view
tags and tasks, and its API token in the `mail-triage` 1Password item as
`PAPERLESS_TOKEN`. Without the token, filing and the Jev question are both
off and the pod logs `paperless filing is off`. The three Gmail labels are
created at startup.

Documents uploaded through the API are owned by the uploading user. A Paperless
superuser sees them anyway; for anyone else, add a Paperless workflow
(trigger: Consumption Started, source: API Upload) that assigns the owner, or
the filed documents will look as if they never arrived.

## Privacy

The headers, the PDF filenames and up to 6,000 characters of each email's body
go to OpenRouter and TypeSafe; the PDFs themselves go only to Paperless (whose
own AI workflow then sends their text to OpenRouter, see its README); for escalated emails, up to 20,000 characters also go to Anthropic.
That's the same trade-off as paperless. Claude requests ask OpenRouter for
zero-data-retention providers only (`provider.zdr`); turn ZDR on in the
account's privacy settings too, which also covers Jev. The `MAIL` stream keeps the sender
and subject of each decision for 90 days, not the body.

## Gotchas

- **The cursor can expire.** Gmail keeps history for about a week. If the
  service is down longer than that, it jumps to the current history ID and
  logs `history cursor expired`. Mail from the gap is never triaged.
- **The key does not expire.** Rotate it by adding a second key, updating the
  1Password item, then deleting the old key in Google Cloud.
- **Missed notifications cost latency, not mail.** Pub/Sub only says
  "something changed", and every sync reads all history since the cursor. A
  resync also runs every 15 minutes without a notification.
- **Failures are counted per worker.** `mail_triage_failures_total` uses
  `stage="sync"` for triage and `stage="paperless"` for the filer.
  `mail_triage_last_sync_timestamp_seconds` is the older of the two, so
  `MailTriageStale` fires when either one stalls.
- **A new `rules.yaml` field crash-loops the old image until the new one is
  built.** Unknown fields are refused on purpose, so a typo stops the pod
  instead of being ignored. Flux applies the ConfigMap at once and Reloader
  restarts the pod onto the old binary, which exits with
  `field ... not found in type main.rules` until the build pushes, a few
  minutes later.
- **Paperless must allow the namespaced host.** Calls go to
  `paperless-paperless-ngx.paperless`, which has to be in
  `PAPERLESS_ALLOWED_HOSTS`; without it Django answers every request with a
  bare HTML "Bad Request (400)".
- **A rule label must exist in Gmail** or the pod exits at startup naming it.
  Create the label before adding it to `rules.yaml`.
- **Re-processing is idempotent once live, not in dry run.** A failed sync is
  retried from the same cursor. Live, the earlier emails already carry their
  label and are skipped. In dry run they are asked again, which is a cost, not
  a fault.
