# Privacy Guarantees

A short summary for paranoid folks: what we keep, what we don’t, and what happens in adverse scenarios.

## What is NOT stored
- Commits, blobs, or refs you send (they only stream through to GitHub).
- GitHub tokens or access keys.
- Your IP or logs containing it (logs only aggregated/rotated without IP).
- Emails, names, usernames, or SSH fingerprints.
- Request histories or session metadata.

## What IS stored (and why)
- Minimal aggregate metrics (e.g., PR count) for anti-abuse and service health.
- Ephemeral logs without IP or personal identifiers to debug operational failures.
- Optional Supabase config (if you enable it) for anonymous persistent statistics.
- If anonymous moderation is enabled: a server-side anonymous identity state for abuse control. The server stores a SHA-256 hash of the identity token (not the token), a per-repository public hash, and block status/reason/timestamps. No real name, email, account, or permanent IP is stored for this.

## Retention
- Aggregate metrics: short windows and automatic rotation.
- Ephemeral logs: aggressive rotation; no personal identifiers.
- Without Supabase: nothing persistent from traffic hits disk.

## If the server is compromised
- No stored tokens or user data to exfiltrate.
- Logs do not contain IPs or emails, so the attacker gains no identity.
- Deployment keys are rotated; traffic is cut and reinstalled from clean code.

## If there is a legal order
- We have no identity data to hand over (no IP, no accounts, no user tokens).
- We can only provide already-anonymized aggregate metrics.
- If future retention is required, it will be announced in changelog/policy before enabling.

## If the database is lost
- The service keeps running: it works in-memory streaming.
- Only optional aggregate metrics would be affected; no personal data to restore.

## What gitGost cannot know even if it wanted to
- It cannot know who you are (no accounts or user tokens).
- It cannot know your IP (it is not recorded).
- It cannot link commits to your real identity (author stripping + neutral PR service account).
- It cannot reconstruct your full personal usage history: there are no accounts and no personal profile.

## Anonymous moderation identity

This part is for stopping abuse (spam, harassment, mass bad contributions).

- The server can create a random identity token (32 bytes). The client keeps it.
- The server stores only a hash of that token (SHA-256), not the token itself.
- The code shown in comments/issues is a public hash for that repository. The same identity gets a different public hash in each repository.
- The server can block the internal identity when there is abuse. This can stop abuse across repositories.
- The token is treated like a password: only over HTTPS, never in URLs, never in logs, never in error messages.
- If the token is lost, it cannot be recovered safely without adding personal data.

This gives better moderation, but it is a privacy tradeoff: inside the same repository the same public hash can show repeated actions by the same anonymous identity.

**Credibility > features:** less data, less risk.
