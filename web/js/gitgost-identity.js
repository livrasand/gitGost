// gitGost repository credential helpers.
//
// The credential is 32 random bytes, hex-encoded. The client keeps the
// credential; the server receives only its SHA-256 and stores that hash. Every
// later request presents the credential in the X-GitGost-Identity header, and
// the server hashes it to find the identity.
//
// Losing the credential means losing access to the repositories it manages:
// there is no recovery. Keep the downloaded file private.
//
// Local storage keeps the credential in the browser profile. Any script running
// on the page can read it, so prefer the downloaded file on shared computers.

const CREDENTIAL_RE = /^[0-9a-f]{64}$/;
const STORAGE_KEY = "gitgost.credential";
const FILE_NAME = "gitgost-credential.txt";

export function generateCredential() {
  const bytes = new Uint8Array(32);
  crypto.getRandomValues(bytes);
  return Array.from(bytes, (b) => b.toString(16).padStart(2, "0")).join("");
}

export async function sha256Hex(text) {
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(text));
  return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, "0")).join("");
}

// createCredential generates a credential, registers its hash with the server and
// returns the credential. The caller must save it (file, localStorage or both).
export async function createCredential(apiBase) {
  const credential = generateCredential();
  const tokenHash = await sha256Hex(credential);
  const res = await fetch(`${apiBase}/v1/identity/register`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ token_hash: tokenHash }),
  });
  if (!res.ok) {
    throw new Error(`registration failed: ${res.status}`);
  }
  return credential;
}

export function credentialFileContents(credential) {
  return [
    "gitGost repository credential",
    "Keep this file private. Anyone with it can manage your repositories.",
    "Import it in gitGost before changing or deleting a repository.",
    "",
    `credential: ${credential}`,
    "",
  ].join("\n");
}

// downloadCredential saves the credential as a text file.
export function downloadCredential(credential) {
  const blob = new Blob([credentialFileContents(credential)], { type: "text/plain" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = FILE_NAME;
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

// parseCredential extracts a credential from file text. It accepts the file
// written by downloadCredential, or a bare 64-character hex string.
export function parseCredential(text) {
  const match = text.match(/credential:\s*([0-9a-fA-F]{64})\b/) || text.trim().match(/^([0-9a-fA-F]{64})$/);
  if (!match) {
    return null;
  }
  const credential = match[1].toLowerCase();
  return CREDENTIAL_RE.test(credential) ? credential : null;
}

// importCredentialFile reads a credential file chosen by the user.
export async function importCredentialFile(file) {
  const credential = parseCredential(await file.text());
  if (!credential) {
    throw new Error("file does not contain a gitGost credential");
  }
  return credential;
}

export function saveCredentialLocal(credential) {
  localStorage.setItem(STORAGE_KEY, credential);
}

export function loadCredentialLocal() {
  const value = localStorage.getItem(STORAGE_KEY);
  return value && CREDENTIAL_RE.test(value) ? value : null;
}

export function clearCredentialLocal() {
  localStorage.removeItem(STORAGE_KEY);
}

function authHeaders(credential) {
  return { "Content-Type": "application/json", "X-GitGost-Identity": credential };
}

async function request(apiBase, credential, method, path, body) {
  const res = await fetch(`${apiBase}${path}`, {
    method,
    headers: authHeaders(credential),
    body: body === undefined ? undefined : JSON.stringify(body),
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    const err = new Error(data.error || `request failed: ${res.status}`);
    err.status = res.status;
    throw err;
  }
  return data;
}

export const repoApi = {
  forges: (apiBase) => fetch(`${apiBase}/v1/forges`).then((r) => r.json()),
  list: (apiBase, credential) => request(apiBase, credential, "GET", "/v1/repos").then((d) => d.repositories),
  get: (apiBase, credential, id) => request(apiBase, credential, "GET", `/v1/repos/${encodeURIComponent(id)}`),
  create: (apiBase, credential, spec) => request(apiBase, credential, "POST", "/v1/repos", spec),
  update: (apiBase, credential, id, patch) => request(apiBase, credential, "PATCH", `/v1/repos/${encodeURIComponent(id)}`, patch),
  remove: (apiBase, credential, id, confirm) => request(apiBase, credential, "DELETE", `/v1/repos/${encodeURIComponent(id)}`, { confirm }),
};

// repoAdminApi manages issues and pull requests of the caller's repository.
// Every call needs the repository id returned by repoApi.list.
const adminPath = (id) => `/v1/repos/${encodeURIComponent(id)}`;

export const repoAdminApi = {
  listIssues: (apiBase, cred, id, state) =>
    request(apiBase, cred, "GET", `${adminPath(id)}/issues?state=${encodeURIComponent(state)}`).then((d) => d.issues),
  getIssue: (apiBase, cred, id, n) => request(apiBase, cred, "GET", `${adminPath(id)}/issues/${n}`).then((d) => d.issue),
  listIssueComments: (apiBase, cred, id, n) =>
    request(apiBase, cred, "GET", `${adminPath(id)}/issues/${n}/comments`).then((d) => d.comments),
  commentIssue: (apiBase, cred, id, n, body) =>
    request(apiBase, cred, "POST", `${adminPath(id)}/issues/${n}/comments`, { body }),
  setIssueState: (apiBase, cred, id, n, state) =>
    request(apiBase, cred, "PATCH", `${adminPath(id)}/issues/${n}`, { state }),

  listPulls: (apiBase, cred, id, state) =>
    request(apiBase, cred, "GET", `${adminPath(id)}/pulls?state=${encodeURIComponent(state)}`).then((d) => d.pulls),
  getPull: (apiBase, cred, id, n) => request(apiBase, cred, "GET", `${adminPath(id)}/pulls/${n}`).then((d) => d.pull),
  listPullComments: (apiBase, cred, id, n) =>
    request(apiBase, cred, "GET", `${adminPath(id)}/pulls/${n}/comments`).then((d) => d.comments),
  commentPull: (apiBase, cred, id, n, body) =>
    request(apiBase, cred, "POST", `${adminPath(id)}/issues/${n}/comments`, { body }),
  mergePull: (apiBase, cred, id, n) => request(apiBase, cred, "POST", `${adminPath(id)}/pulls/${n}/merge`),
  setPullState: (apiBase, cred, id, n, state) =>
    request(apiBase, cred, "PATCH", `${adminPath(id)}/pulls/${n}`, { state }),
};
