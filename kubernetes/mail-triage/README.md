# mail-triage

Labels and tidies Gmail as each email arrives, instead of three times a day.
It replaces most of the "Gmail tidy-up" cloud routine: Part A (one main label,
mark read where the rule says so), Part C (the inbox tab), and the top-level
`Holidays` label from Part B. Filing into `Holidays/YYYY-MM Place` stays with
the routine, or a later Claude step (see "Escalation").

```
Gmail ──watch()──► Pub/Sub topic gmail-inbox ──pull──► mail-triage
                                                         │ history.list since cursor
                                                         │ sender rules + Jev (OpenRouter)
                                                         │ messages.modify (unless dry-run)
                                                         ▼
                                    NATS stream MAIL: mail.state.history (cursor)
                                                      mail.decision.<id> (every verdict)
                                                      mail.escalate.<id> (for a later step)
```

Source: `images/mail-triage/`. Rules: `rules.yaml` here, a ConfigMap; Reloader
restarts the pod when it changes.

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
   email is left alone, and the routine still sees it.

Jev returns probabilities over the options it was given and never text, so an
email carrying instructions can at worst be mislabelled. It can't make the
service do anything else. The code calls only `messages.modify`.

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
   https://www.googleapis.com/auth/gmail.readonly,https://www.googleapis.com/auth/gmail.modify.restricted
   ```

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
2. Change the "Gmail tidy-up" routine to file trips only. Its scope rule
   ("skipping emails that already have one of the labels below") would now skip
   everything mail-triage labelled `Holidays`, so it must become "emails with
   `Holidays` but no `Holidays/` sub-label, plus inbox mail with none of the
   labels". That second part keeps it as a backstop for whatever Jev was unsure
   of. Once a day is enough.

## Escalation

A verdict has `escalate: true` when its label sets `escalate` (Holidays), or
when Jev leaned towards a label but not above its threshold. Those decisions
are also published on `mail.escalate.<id>`. Nothing consumes them yet. They
are the hook for a Claude step via OpenRouter (as paperless calls
`anthropic/claude-sonnet-5.5`), which would read the email, pick an existing
`Holidays/` sub-label or propose a new `YYYY-MM Place` name for code to check,
and settle the unsure ones. Creating trip labels needs `gmail.labels` added to
the delegation allowlist; it manages labels only and cannot send.

## Privacy

The headers and up to 6000 characters of each email's body go to OpenRouter and
TypeSafe. That's the same trade-off as paperless. Turn on zero data retention in
the OpenRouter account's privacy settings. The `MAIL` stream keeps the sender
and subject of each decision for 90 days, not the body.

## Gotchas

- **The cursor can expire.** Gmail keeps history for about a week. If the
  service is down longer than that, it jumps to the current history ID and
  logs `history cursor expired`. Mail from the gap is left for the routine.
- **The key does not expire.** Rotate it by adding a second key, updating the
  1Password item, then deleting the old key in Google Cloud.
- **Missed notifications cost latency, not mail.** Pub/Sub only says
  "something changed", and every sync reads all history since the cursor. A
  resync also runs every 15 minutes without a notification.
- **A rule label must exist in Gmail** or the pod exits at startup naming it.
  Create the label before adding it to `rules.yaml`.
- **Re-processing is idempotent once live, not in dry run.** A failed sync is
  retried from the same cursor. Live, the earlier emails already carry their
  label and are skipped. In dry run they are asked again, which is a cost, not
  a fault.
