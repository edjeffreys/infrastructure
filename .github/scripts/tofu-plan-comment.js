// Posts or updates one PR comment with the OpenTofu plan. Reads plan.json
// (`tofu show -json`) for the summary and plan.txt for the full diff; a failed
// plan has no plan.json, so the comment shows the tail of plan.txt instead.

const fs = require('fs');
const path = require('path');

const MARKER = '<!-- tofu-plan-summary -->';
const MAX_ADDRESSES = 300;
const MAX_COMMENT = 65_000;

const symbol = (rc) => {
  const a = rc.change.actions.join(',');
  if (a === 'delete,create' || a === 'create,delete') return '-/+';
  if (a === 'create') return rc.change.importing ? '<=' : '+';
  if (a === 'update') return '~';
  if (a === 'delete') return '-';
  if (rc.change.importing) return '<=';
  if (rc.previous_address) return '→';
  return null;
};

module.exports = async ({ github, context, core, dir, outcome }) => {
  const read = (f) => {
    try {
      return fs.readFileSync(path.join(dir, f), 'utf8');
    } catch {
      return null;
    }
  };
  const text = read('plan.txt') ?? '';
  const json = read('plan.json');
  const sha = context.payload.pull_request.head.sha.slice(0, 7);
  const runUrl = `${context.serverUrl}/${context.repo.owner}/${context.repo.repo}/actions/runs/${context.runId}`;

  let body;
  if (outcome !== 'success' || !json) {
    const tail = text.split('\n').slice(-80).join('\n');
    body = `### ❌ \`tofu plan\` failed for \`${sha}\` in \`${dir}\`\n\n[Run log](${runUrl})\n\n\`\`\`\n${tail}\n\`\`\``;
  } else {
    const plan = JSON.parse(json);
    const counts = { import: 0, add: 0, change: 0, replace: 0, destroy: 0, move: 0 };
    const lines = [];
    for (const rc of plan.resource_changes ?? []) {
      const s = symbol(rc);
      if (!s) continue;
      if (rc.change.importing) counts.import++;
      if (rc.previous_address) counts.move++;
      if (s === '+') counts.add++;
      if (s === '~') counts.change++;
      if (s === '-/+') counts.replace++;
      if (s === '-') counts.destroy++;
      const from = rc.previous_address ? ` (from ${rc.previous_address})` : '';
      lines.push(`${s} ${rc.address}${from}`);
    }
    const summary = Object.entries(counts).map(([k, v]) => `${v} to ${k}`).join(', ');
    const head = lines.length === 0
      ? `### ✅ No changes for \`${sha}\` in \`${dir}\``
      : `### ${counts.destroy || counts.replace ? '⚠️' : '📝'} Plan for \`${sha}\` in \`${dir}\`: ${summary}`;
    const shown = lines.slice(0, MAX_ADDRESSES).join('\n');
    const more = lines.length > MAX_ADDRESSES ? `\n… and ${lines.length - MAX_ADDRESSES} more` : '';
    body = `${head}\n\n[Run log](${runUrl})`;
    if (lines.length) body += `\n\n\`\`\`\n${shown}${more}\n\`\`\``;
    const room = MAX_COMMENT - body.length - 200;
    if (lines.length && room > 0) {
      const full = text.length > room ? `${text.slice(0, room)}\n… truncated, see the run log` : text;
      body += `\n\n<details><summary>Full plan</summary>\n\n\`\`\`\n${full}\n\`\`\`\n</details>`;
    }
  }

  // One comment per root module, so infrastructure can grow a second module.
  const marker = `${MARKER}<!-- ${dir} -->`;
  body = `${marker}\n${body}`;
  const { owner, repo } = context.repo;
  const issue_number = context.payload.pull_request.number;
  const comments = await github.paginate(github.rest.issues.listComments, { owner, repo, issue_number, per_page: 100 });
  const existing = comments.find((c) => c.user?.type === 'Bot' && c.body?.startsWith(marker));
  if (existing) {
    await github.rest.issues.updateComment({ owner, repo, comment_id: existing.id, body });
  } else {
    await github.rest.issues.createComment({ owner, repo, issue_number, body });
  }
  if (outcome !== 'success') core.setFailed('tofu plan failed');
};
