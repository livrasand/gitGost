<!-- BEGIN GITGOST SECURITY.MD V0.0.2 BLOCK -->

# gitGost Security

gitGost takes security seriously, particularly given its focus on privacy and anonymity. We welcome responsible vulnerability reports to maintain trust with our users.

## How to Report Vulnerabilities

We accept vulnerability reports responsibly. To protect your anonymity, we provide multiple channels:

To report a security issue, please [open a security advisory](https://github.com/livrasand/gitGost/security/advisories/new) on GitHub with a detailed description of the issue, the steps you took to create the issue, affected versions, and, if known, mitigations for the issue.

## What to Include in the Report
- Clear description of the vulnerability.
- Steps to reproduce it.
- Potential impact.
- Suggested mitigations (optional).

## Anonymous moderation identity (issue 294)

gitGost is adding a server-managed anonymous identity for abuse control.

- The identity token is random (32 bytes) and must be treated like a password/API key.
- The server stores only a SHA-256 hash of the token. The original token is not stored.
- The public hash shown to users is different per repository.
- Blocking is applied to the internal identity, not by IP and not by a token the client can invent.
- The token must never appear in URLs, query params, logs, or error messages.
- For `git push` (Git Smart HTTP), the identity token needs a safe header flow and must be checked before expensive work starts.
- Identity checks are separate from action permissions and rate limits: an active identity can still be denied by repo rules or limits.

## Response Timeline
- Acknowledgment of receipt within 7 business days.
- Status updates every 7-14 days.
- Resolution of critical vulnerabilities within 30 days.

## What NOT to Report via Public Issues
- Do not create public issues for unconfirmed vulnerabilities.
- Avoid discussing exploit details in public.
- Do not use issues for general security inquiries.

## Policies
- No legal action will be taken against good-faith reports.
- Anonymous reports may receive credit if requested (optional).
- We adhere to standards such as [Responsible Disclosure](https://en.wikipedia.org/wiki/Responsible_disclosure).

If you have questions, contact us anonymously.

## Preferred Languages

We prefer all communications to be in Spanish.

Thank you for helping keep gitGost secure.

<!-- END GITGOST SECURITY.MD BLOCK -->
