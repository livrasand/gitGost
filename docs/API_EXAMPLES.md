# gitGost API examples (HTTPie)

Practical `http` (HTTPie) commands for each anonymous action. Replace the
placeholders before running:

```bash
export BASE=https://gitgost.livrasand.com
export OWNER=torvalds          # repository owner
export REPO=linux              # repository name
export NUMBER=123              # issue or PR number
```

Paths are `/v1/gh/...` for GitHub, `/v1/gl/...` for GitLab (see the notes at
the end for which actions each provider supports).

## HTTPie syntax used here

| Syntax | Meaning |
|---|---|
| `key=value` | String field |
| `key:=value` | Raw JSON value (arrays, numbers, booleans) |
| `key=@file.md` | String field whose value is the contents of `file.md` |
| `Header:value` | HTTP header, e.g. `X-GitGost-Identity:$IDENTITY` |

## Identity, user tokens and ownership

Most write actions take two tokens in the JSON body:

- **`identity_token`**: your anonymous identity. Reusing it keeps you the same
  contributor across requests. You can also send it as the
  `X-GitGost-Identity` header.
- **`user_token`**: a secret (at least 12 printable characters) that proves you
  authored a given thread. Edit, delete and close actions require it. You get
  one back when you create an issue or comment.

Create the issue first and save the tokens it returns:

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/anonymous \
  title="Crash on startup" \
  body=@body.md \
  labels:='["bug"]'
```

The response includes `number`, `issue_url`, `user_token`, `appeal_token`
and, when an identity was created, `identity_token`. Store the last two
values (and `user_token`) and reuse them for later actions.

Responses from creating an issue or comment (issue, pull request and
discussion comments), and from editing, closing or deleting, include
`identity_token`. If you send a write request without an `identity_token`, a
new identity is created and returned, so save it and reuse it.

Reaction responses are passed through unchanged from GitHub, GitLab, Codeberg
or Gitea, so they do not include `identity_token`. Send the identity you already
have with reactions; if you send none, a new identity is created and not
returned.

## Issues

### Create an issue

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/anonymous \
  title="Crash on startup" \
  body=@body.md \
  labels:='["bug"]' \
  identity_token=$IDENTITY
```

`title` and `body` are required. `labels` is optional. `body=@body.md` reads
the body from a file.

### Edit an issue

```bash
http PUT $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER \
  body=@updated.md \
  title="Crash on startup (updated)" \
  user_token=$USER_TOKEN \
  identity_token=$IDENTITY
```

`body` is required. `title` is optional and is left unchanged when omitted.
Only the thread author can edit (`403` otherwise).

### Close an issue

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/close \
  reason=not_planned \
  user_token=$USER_TOKEN \
  identity_token=$IDENTITY
```

`reason` is `not_planned`, `duplicate` or `completed`. For `duplicate`, also
send `duplicate_of:=42`.

### Delete an issue

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/delete \
  user_token=$USER_TOKEN \
  identity_token=$IDENTITY
```

## Comments

### Add a comment

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/comments/anonymous \
  body=@comment.md \
  identity_token=$IDENTITY \
  user_token=$USER_TOKEN
```

Comment on another issue as the same contributor by reusing `$IDENTITY`. Each
thread has its own `user_token`, so use the token returned for that thread.

### Edit a comment

```bash
http PUT $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/comments/$COMMENT_ID \
  body="Status: **done**" \
  user_token=$USER_TOKEN \
  identity_token=$IDENTITY
```

`COMMENT_ID` is the numeric ID at the end of the comment URL, for example
`123456` from `...#issuecomment-123456` on GitHub or `...#note_123456` on
GitLab. The comment must have been posted with the same `user_token`.

### Delete a comment

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/comments/delete \
  comment_url="https://github.com/$OWNER/$REPO/issues/$NUMBER#issuecomment-$COMMENT_ID" \
  user_token=$USER_TOKEN \
  identity_token=$IDENTITY
```

`comment_url` can be the full URL or the comment ID URL shown above.

## Reactions

### React to an issue

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/reactions \
  content="+1" \
  identity_token=$IDENTITY
```

### React to a comment

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/comments/$COMMENT_ID/reactions \
  content="heart" \
  identity_token=$IDENTITY
```

Common values are `+1`, `-1`, `laugh`, `confused`, `heart`, `hooray`,
`rocket` and `eyes`.

## Pull requests

### Comment on a pull request

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/pulls/$NUMBER/comments/anonymous \
  body=@comment.md \
  identity_token=$IDENTITY \
  user_token=$USER_TOKEN
```

## Templates (GitHub)

Download templates as Markdown, so you can start from the repository's own
template:

```bash
# Issue template by file name (see the JSON list below)
http --download GET $BASE/v1/gh/$OWNER/$REPO/issues/templates/bug_report.md

# All issue templates as JSON
http GET $BASE/v1/gh/$OWNER/$REPO/issues/templates

# Pull request template
http --download GET $BASE/v1/gh/$OWNER/$REPO/pulls/template
```

Form templates (`.yml`) are converted to a Markdown skeleton with one heading
per field. Pull request templates in a directory
(`.github/PULL_REQUEST_TEMPLATE/`) are not supported.

## Attachments

To attach a local image or video, upload it first and put the returned URL or
Markdown in the `body` of an issue, comment or edit.

On GitHub (`gh`) and GitLab (`gl`), upload before creating the issue or comment:

```bash
http -f POST $BASE/v1/gh/$OWNER/$REPO/attachments file=@shot.png
# → {"url": "https://github.com/user-attachments/assets/...", "markdown": "![](...)"}

http -f POST $BASE/v1/gl/$OWNER/$REPO/attachments file=@shot.png
# → {"url": "https://gitlab.com/uploads/.../shot.png", "markdown": "![](...)"}
```

On Gitea (`gt`) and Codeberg (`cb`), the issue must already exist:

```bash
http -f POST $BASE/v1/cb/$OWNER/$REPO/issues/$NUMBER/attachments file=@shot.png
# → {"url": "https://codeberg.org/attachments/...", "markdown": "![](...)"}
```

Use `file=@repro.mp4` for video. Allowed types: PNG, JPEG, GIF, WebP, SVG,
MP4, MOV and WebM. Maximum size: 50 MB. Uploads are rate-limited like other
write endpoints.

The gitGost server uploads the file with its own credentials, so your IP and
identity are not sent to the forge. The token needs write access to the
repository (or to the issue on Gitea and Codeberg). On GitHub you can pass
`github_token=$GITGOST_SERVICE_TOKEN` to use a dedicated service account token.

Then include the returned Markdown in the body:

```bash
http POST $BASE/v1/gh/$OWNER/$REPO/issues/$NUMBER/comments/anonymous \
  body="Screenshot: ![](https://github.com/user-attachments/assets/<uuid>)" \
  identity_token=$IDENTITY \
  user_token=$USER_TOKEN
```

For video, `markdown` is the bare asset URL, which the forge displays inline.

## Error responses

Errors return JSON with an `error` field:

| Status | Meaning |
|---|---|
| `400` | Missing or invalid field, unsupported attachment type, or the provider rejected the request (for example, deleting a comment that doesn't carry your `user_token`) |
| `403` | You are not the author: editing an issue, closing or deleting an issue, or editing a comment that doesn't match your `user_token` |
| `404` | Template not found |
| `413` | Attachment too large |
| `501` | This action is not supported on the provider |
| `503` | The service is temporarily suspended |

Write endpoints are rate-limited to 10 requests per minute per IP address.

## Provider support

| Action | GitHub (`gh`) | GitLab (`gl`) |
|---|---|---|
| Create issue / comment | yes | yes |
| Edit issue / comment | yes | yes |
| Close / delete issue, delete comment | yes | yes |
| Reactions, PR comments | yes | yes |
| Templates | yes | no |
| Upload local images / videos | yes | yes |

Codeberg and Gitea (`/v1/cb`, `/v1/gt`) accept attachments only on an existing
issue via `/issues/:number/attachments`, and only when the server token has
write access to that issue. Edit requests return `501` on those providers.
